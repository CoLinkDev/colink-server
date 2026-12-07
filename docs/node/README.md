# Nodes: Server Design

This document is the private design of the official server's node infrastructure. It binds only this server and can change without a protocol change.

A **node** is a separate process that carries traffic the main server should not carry itself. Only the `tunnel` kind exists today. The binary fixes its kind; `cmd/tunnel-node` always reports `kind=tunnel`.

## Node Model

- The main server is the coordinator: it maintains the registry, distributes verification keys, selects nodes, and receives usage reports.
- A node has no database. It keeps its verification keys and active work in memory.
- Every process start creates a new UUID v4 node ID that identifies exactly one process instance.
- The public base URL is the stable human/deployment identity used for metrics and logs. It is also how the coordinator recognizes a restarted deployment.

### Code Layout

| Location | Contents |
|----------|----------|
| `internal/node/` | Heartbeat client, key-set updates, usage delivery |
| `internal/node/registry/` | Coordinator-side registry, health, key distribution |
| `internal/handler/` | Internal node API handlers |
| `migrations/` | Node and key-set revision tables |
| `cmd/<kind>-node/` | One process entry point per kind |

## Configuration

The tunnel-node process has only these node variables:

| Variable | Required | Description |
|----------|----------|-------------|
| `COLINK_NODE_PUBLIC_URL` | yes | Public **base URL**: `ws://` or `wss://`, host and optional port/path prefix; no credentials, query, or fragment |
| `COLINK_NODE_COORDINATOR_URL` | yes | Internal API base URL of the main server |
| `COLINK_NODE_TOKEN` | yes | Shared Bearer token used by the server and all nodes |
| `COLINK_NODE_LISTEN_ADDR` | no | Plain-HTTP listener, default `:8090` |
| `COLINK_NODE_DRAIN_GRACE` | no | Drain grace, default `10m` |
| `COLINK_NODE_MAX_TUNNELS` | no | Reported capacity, default `1000` |
| `COLINK_NODE_LOCATION` | no | Explicit `latitude,longitude`, overriding GeoIP for this node |

The process ID is generated at startup, the kind is fixed by the binary, and the build version is injected with `-ldflags`. Heartbeat, request-timeout, and usage-report intervals are code constants: 10 seconds, 5 seconds, and 5 minutes.

## Heartbeat

Every 10 seconds a node calls `POST /internal/nodes/v1/heartbeat`:

```json
{
  "nodeId": "67ca9d85-5a74-4bad-9795-c4150af73b68",
  "kind": "tunnel",
  "baseUrl": "wss://example.com/colink-node",
  "protocols": ["v1"],
  "state": "active",
  "buildVersion": "v1.2.0-3-g0123456",
  "keysRevision": "a20e6823-29ee-4f47-a0d1-79be0058e5ce",
  "maxTunnels": 1000,
  "location": {"latitude": 35.68, "longitude": 139.77},
  "load": {"activeTunnels": 37, "egressBps": 123456789},
  "cancelledTunnelIds": ["a1c2d3e4-f5a6-4b7c-8d9e-0f1a2b3c4d5e"]
}
```

`location` is omitted when `COLINK_NODE_LOCATION` is unset. `keysRevision` is empty until the node has applied its first heartbeat response.

The request may acknowledge cancellations completed after the previous response. The response carries the current key set and pending tunnel cancellations:

```json
{
  "keys": {"tun-2026-11": "<base64 Ed25519 public key>"},
  "keysRevision": "a20e6823-29ee-4f47-a0d1-79be0058e5ce",
  "cancellations": [{"tunnelId":"a1c2d3e4-f5a6-4b7c-8d9e-0f1a2b3c4d5e","retainUntil":"2026-11-03T10:03:02Z"}]
}
```

- `state` is `active` or `draining`.
- A node without a heartbeat for 30 seconds is unhealthy.
- Old unhealthy node rows are deleted after 24 hours; their allocation records remain as historical records.
- While the coordinator is unreachable, a node keeps its last valid key set. A newly started node begins with an empty set and rejects all tickets until it receives one.

## Instance Identity

The process UUID is both the node ID and the instance ID.

- Tickets and allocation records carry only this node ID. A node rejects a ticket whose `node` claim differs from its process UUID.
- A restart generates a new ID and loses all in-memory state, so tickets issued to the previous ID cannot be replayed against the new process.
- The coordinator treats “same normalized public base URL, different node ID” as an immediate restart. In the heartbeat transaction it releases every unfinished allocation of the old ID, removes the old registry row, and registers the new ID.
- An unhealthy instance is also ended: its unfinished allocations are released. If the same still-running instance later recovers, its old allocations stay released unless a valid usage report from that same node ID proves work was running.
- Between a restart and the first heartbeat from the new process, the coordinator may issue a ticket to the old ID. The new node rejects it with `401`; after the heartbeat, ticket requests for old allocations return node-unavailable.

## Public URL and Protocol Versions

`COLINK_NODE_PUBLIC_URL` is not a protocol endpoint. It may include a reverse-proxy path prefix, for example `wss://example.com/colink-node`. The heartbeat separately advertises protocol versions. For v1 the coordinator appends `/tunnel/v1` and returns `wss://example.com/colink-node/tunnel/v1` to clients.

This keeps deployment configuration unchanged when a future `/tunnel/v2` is added. A node is eligible for a client protocol only if its latest heartbeat advertises that version.

## Keys

Nodes verify Ed25519-signed credentials. The main server holds private keys; nodes receive public keys only through heartbeat responses.

- The node atomically replaces its complete local key set after a valid, timely heartbeat response.
- Heartbeats are serial. A response arriving after the request timeout is discarded.
- The server records immutable key-set revisions. A node becomes eligible only after a later heartbeat reports a revision containing the exact public key for the current signing `kid`.
- Removing a retired key does not make a node ineligible if its reported revision still proves that it has the exact current key.
- The coordinator connection must use HTTPS with normal certificate verification or a trusted private network. The shared token authenticates node requests but does not protect a tampered heartbeat response.

### Rotation

1. Add the new key to the server key map.
2. Wait until every healthy node reports a revision containing the exact new public key.
3. Switch the signing `kid`.
4. Wait until old tickets can no longer be accepted.
5. Remove the retired key.

## Draining

On SIGTERM or SIGINT a node reports `draining`, stops accepting new work, waits up to `COLINK_NODE_DRAIN_GRACE`, closes remaining work as defined by its kind, and exits. Draining nodes are never selected for new allocations.

## Internal API and Authentication

The internal API is served on `COLINK_INTERNAL_API_ADDR` and must not be exposed by the public router.

| Endpoint | Purpose |
|----------|---------|
| `POST /internal/nodes/v1/heartbeat` | Registration, health, capacity, location, protocol versions, and key distribution |
| `POST /internal/nodes/v1/usage` | Kind-specific usage events |

All nodes and the server share one operator-provided `COLINK_NODE_TOKEN`. Requests use `Authorization: Bearer <token>`. The server compares it in constant time. Never log the token or Authorization header.

## Observability

- Use the normalized public base URL as the stable node label. The random node ID is an instance label only.
- Useful metrics include health, heartbeat latency/failures, reported capacity/load, key revision, process build version, and kind-specific traffic metrics.
- Never log tokens or ticket values.
