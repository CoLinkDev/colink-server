# Tunnel Service: Server Design

This document is the private design of the official server's tunnel implementation. It binds only this server and can change without a protocol change. The client-visible contract is defined in CoLinkProtocol: [`CoLinkServerRESTAPI/tunnel/`](https://github.com/CoLinkDev/CoLinkProtocol/tree/master/CoLinkServerRESTAPI/tunnel). If this document conflicts with the protocol, the protocol takes precedence.

Generic node infrastructure is described in the [node design](../node/README.md), and deployment configuration is described in [`configuration.md`](configuration.md).

## Architecture

The tunnel service is the first node kind. The main server handles availability, allocations, tickets, quotas, registry health, and usage. `cmd/tunnel-node` verifies tickets, pairs two WebSocket connections, and forwards opaque bytes.

A tunnel node always serves plain WebSocket locally. A reverse proxy may expose that listener as `wss://`. Payload security is supplied end to end by the devices' ordinary TLS 1.3 connection, not by trust in the relay.

### Code Layout

| Location | Contents |
|----------|----------|
| `cmd/tunnel-node/` | Tunnel-node process |
| `internal/middleware/device_signature.go` | Reusable device-request signature verification and replay protection |
| `internal/tunnel/token/` | Ticket issuing and verification |
| `internal/tunnel/coordinator/` | Allocation, selection, quotas, GeoIP |
| `internal/tunnel/relay/` | Pairing, forwarding, limits |
| `internal/node/` | Heartbeats, key updates, usage delivery |
| `migrations/` | Nodes, allocations, usage, key revisions |

### Tunnel Heartbeat Fields

- `protocols`: currently `["v1"]`; the coordinator appends `/tunnel/v1` to the reported base URL for client responses.
- `maxTunnels`: the node's own allocation capacity.
- `load.activeTunnels`: current paired tunnel count.
- `load.egressBps`: recent relay throughput for observability.
- `location`: optional explicit latitude/longitude.

A node is eligible only after it confirms a key revision containing the exact current signing key.

## Instance Identity

Each node process generates one UUID v4 at startup. That UUID identifies the node process instance.

- Allocation records store the UUID selected at allocation.
- Tickets carry the same UUID in the `node` claim.
- A node accepts only tickets whose `node` equals its process UUID.
- A restart reports the same public base URL with a new UUID. The coordinator immediately releases unfinished allocations for the previous UUID and stops issuing tickets for it.
- An old instance's late usage reports still match its historical allocation and count bytes, but cannot restore an allocation after that node row has been replaced.

This implements the protocol's [Node Instances](https://github.com/CoLinkDev/CoLinkProtocol/blob/master/CoLinkServerRESTAPI/tunnel/node.md#node-instances) without exposing the server-private identity representation.

## Signed Tunnel Requests

All four public tunnel endpoints require an authenticated account token plus the five `CoLink-Device-*` request-signature headers defined by CoLinkProtocol. The shared middleware verifies, in protocol order, header formats, device ownership, the ±300-second timestamp window, the registered Ed25519 key fingerprint, the signature over the raw request bytes, and nonce uniqueness.

The signature target is taken from `RequestURI` starting at `/api/`. It is never rebuilt from `URL.Path` or query values, so percent encoding, case, ordering, and repeated query parameters remain exactly as received. The account ID is canonicalized as a lowercase UUID. The caller device ID comes only from the verified `CoLink-Device-Id` header: allocation bodies contain only `peerDeviceId` and `requestId`, and ticket/cancel requests have no body or `deviceId` query.

Successfully verified nonces are inserted into `device_request_nonces`, whose `(device_id, nonce)` primary key provides atomic replay rejection across server instances. Records expire after at least 600 seconds and are removed by tunnel maintenance. Timestamp failures return `2022` with `data.serverTimeMs`; key-fingerprint mismatches return `2021`; malformed headers, signature failures, and replays return `2020`.

Signing is performed over the uncompressed request body. Proxies must not add or transform `Content-Encoding` on these API requests.

## Credentials

Tickets are opaque to clients and use JWS Compact with EdDSA/Ed25519.

**Header:** `{"alg":"EdDSA","kid":"<kid>","typ":"colink-tunnel-ticket+jwt"}`

### Ticket Claims

| Claim | Description |
|-------|-------------|
| `iss` | `colink-coordinator` |
| `jti` | Random UUID v4 |
| `iat` / `exp` | Issued time and expiry; default lifetime 30 seconds |
| `sub` | Account ID |
| `tid` | Tunnel ID |
| `node` | Random UUID v4 of the selected node process |
| `dev` / `side` | Holder device ID and `requester` or `peer` side |
| `acc` | Shared acceptance deadline: `exchangeUntil + ticket TTL + 30s skew` |
| `lim` | Maximum duration, idle timeout, byte limit, pairing timeout, and stall timeout |

### Verification

- Require `alg=EdDSA`, the exact ticket `typ`, and a known `kid`.
- Verify the signature, issuer, UUID fields, node ID, side and limits.
- Apply the shared 30-second clock-skew constant to `iat` and `exp`.
- Check paired/ended state before time/replay checks so a known completed tunnel returns `409` as required by the protocol.
- Accept a new connection only before `acc`; do not add skew to `acc` again.
- Keep each used `jti` through `exp + 30s + 2s`.
- A node starts with no keys. Until its first valid heartbeat response, every signed ticket is rejected.

### Timing Constants

Let E be `exchangeUntil`.

| Quantity | Default bound |
|----------|---------------|
| Last ticket issue | before E |
| Ticket expiry | at most E+30s |
| Acceptance deadline | E+60s |
| Replay retention | through expiry + 30s + 2s |
| Tombstone retention | through acceptance + 2s |
| Latest waiting deadline | at most E+90s |
| Release of never-paired allocation | after E+92s |

Clock skew (30 seconds) and retention margin (2 seconds) are shared code constants, not environment variables.

## Allocation

### `POST /api/v1/tunnels`

1. Authenticate the account and verify both devices belong to it.
2. Reject invalid UUIDs and identical devices.
3. Apply the per-device allocation rate limit.
4. Resolve idempotency by `(account_id, request_id)` and the canonical request hash.
5. Check feature availability and account quotas.
6. Select an eligible node speaking v1.
7. Create a UUID v4 tunnel ID and exchange deadline.
8. Snapshot the selected node UUID and the constructed v1 URL (`baseUrl + /tunnel/v1`) in the allocation.
9. Issue a requester ticket.
10. Return `ticketExpiresInMs` and `exchangeExpiresInMs`, computed from the response-generation time, floored to whole milliseconds, and clamped to zero.

A retry with different request fields returns `7008`. A valid retry returns a fresh ticket for the same tunnel while E is open and the stored node UUID remains eligible. A released/replaced node returns `7006`.

### `POST /api/v1/tunnels/{tunnelId}/tickets`

The coordinator derives the caller side from the allocation, rate limits the request, requires E to remain open, and then requires the stored node UUID to be healthy, active, v1-capable, and key-confirmed. Node capacity does not block tickets for an existing allocation.

The same relative deadline fields are returned for ticket requests. They intentionally decrease as a shared deadline approaches and must not be interpreted as server wall-clock timestamps.

### `DELETE /api/v1/tunnels/{tunnelId}`

Cancellation marks an unpaired allocation immediately, so ticket requests and idempotent allocation retries return `7005`. The coordinator includes pending cancellations in heartbeat responses. The node creates a tombstone, closes every open connection with `4009`, rejects later connections with `409`, and acknowledges the cancellation in its next heartbeat. Only that acknowledgement sets `released_at`; if the node is unreachable, ordinary acceptance-deadline maintenance releases the allocation. A stored `started_at` makes cancellation fail with `7009`.

## Node Selection

Candidates must satisfy all existing eligibility rules:

- `kind=tunnel`;
- latest heartbeat within 30 seconds;
- `state=active`;
- advertises protocol `v1`;
- `activeTunnels < maxTunnels` reported by that node;
- reported key revision contains the exact current signing public key.

Location inputs are server-private:

- requester: HTTP client IP;
- peer: IP of its current Cloud WebSocket connection, if online;
- node: reported `COLINK_NODE_LOCATION`, otherwise the GeoIP location of an address resolved from the public base URL hostname.

When `COLINK_TUNNEL_GEOIP_DB` points to a MaxMind GeoLite2-City database, selection computes great-circle distance with the haversine formula. For each candidate with a known location, it takes the larger distance to the known requester/peer endpoints and minimizes that worst leg. Unknown endpoint locations are ignored. Equal distance is broken by fewer active tunnels, then node UUID for deterministic results. If there is no usable location information, selection is purely by active-tunnel load. Without an `.mmdb`, it is always load-only.

No external GeoIP lookup service is used.

## Quotas and Metering

| Level | Limit | Enforced by |
|-------|-------|-------------|
| Tunnel | Lifetime, idle, bytes, pairing, stalled writes | Node from ticket `lim` |
| Node | Concurrent active tunnels | Coordinator from `maxTunnels` heartbeat field |
| Account | Concurrent allocations and daily bytes | Main server |
| Device | Allocation rate | Main server |

Usage events carry `nodeId`, `tid`, `sub`, cumulative bytes, timestamps, and close code.

- `started` is sent when pairing completes.
- `usage` is sent every 5 minutes for long-running tunnels.
- `ended` is sent at termination and supersedes pending earlier events.
- Delivery is retried with bounded exponential backoff while the node process remains alive.
- Counts are cumulative. The coordinator stores maxima and adds only positive deltas to daily usage.
- End is terminal. Later events cannot reopen an ended allocation.
- Release is an inference. A valid report from the allocation's still-current node UUID can restore a released record; a report from a replaced or expired node UUID cannot.
- Never-paired records are released after the maximum waiting bound. Paired records are released on end, unhealthy/replaced node, or maximum-duration fallback.

## Relay Behavior

- Pairing state is keyed by tunnel ID and distinguishes requester and peer sides.
- The node enters paired state before sending `{"type":"paired"}` and never lets forwarded bytes overtake that notification.
- Before pairing, data frames close with `1008`. After pairing, text frames close with `1003`.
- Messages are streamed with fixed-size buffers; one message is limited to 1 MiB.
- A replacement connection for the same side is allowed only before pairing and closes the older connection with `4008` after the new upgrade succeeds.
- Ping is sent every 15 seconds. No received frame for 45 seconds closes the dead side and its peer. Liveness timers pause correctly while a relay write is blocked so the stall timeout remains authoritative.
- Idle, maximum duration, combined bytes, and stalled writes close with the protocol-defined `4003`–`4007` codes.
- The first terminal cause atomically determines both close codes.
- Tombstones last through `acc + 2s`; replay entries last through `exp + 30s + 2s`.
- Memory per active tunnel remains bounded independently of bytes transferred.

## Draining

On shutdown the node reports `draining`, rejects new tickets with `503`, allows existing tunnels to continue for the configured grace (default 10 minutes), then closes remaining tunnels with `4006`.

## Deployment

Release tags publish the node image as `ghcr.io/colinkdev/colink-server-tunnel-node`. Deploy it with [`docker-compose.tunnel-node.yml`](../../docker-compose.tunnel-node.yml), using [`.env.tunnel-node.example`](../../.env.tunnel-node.example) as the environment template.

The node listener is plain WebSocket. Terminate public TLS at a reverse proxy, or use L4 TCP pass-through. The proxy must preserve WebSocket upgrades, disable buffering, allow 1 MiB messages, and use timeouts comfortably above the 45-second liveness window. Do not place tunnel traffic behind a CDN. See [`configuration.md`](configuration.md) and [`deploy/nginx/tunnel-node.conf.example`](../../deploy/nginx/tunnel-node.conf.example) for the nginx example.

Raise file-descriptor limits, keep socket-buffer autotuning enabled, protect the internal coordinator listener, use HTTPS for the coordinator outside trusted private networks, and never log node tokens or ticket values.

## Observability

Use the public base URL as the stable node label. Useful tunnel metrics include active tunnels versus reported capacity, pairing outcomes and latency, close codes, throughput, verification failures by reason, usage-report backlog, and allocation errors. Random node IDs may be included as instance labels but should not replace the public URL as the deployment identity.
