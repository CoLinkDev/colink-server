# Tunnel deployment and configuration

The main server coordinates tunnels; `cmd/tunnel-node` forwards opaque bytes in a separate process. The feature is disabled by default.

## Local development

```sh
COLINK_TUNNEL_ENABLED=true docker compose -f docker-compose.dev.yml --profile tunnel up -d --build
```

This starts one plain-WebSocket node whose configured base URL is `ws://localhost:8090`; the coordinator returns `ws://localhost:8090/tunnel/v1` to clients. The development signing key and shared node token are test values only.

## Main server

Durations use Go duration syntax; byte limits are integer bytes. An enabled server requires a current signing key and a non-empty shared node token.

| Variable | Default | Meaning |
|---|---|---|
| `COLINK_TUNNEL_ENABLED` | `false` | Enable allocations and availability |
| `COLINK_TUNNEL_SIGNING_KEYS` | `{}` | JSON map of `kid` to base64 Ed25519 seed (32 bytes) or private key (64 bytes) |
| `COLINK_TUNNEL_SIGNING_KID` | empty | Current signing key ID |
| `COLINK_NODE_TOKEN` | empty | Shared Bearer token for the server and every node; required when tunnels are enabled |
| `COLINK_INTERNAL_API_ADDR` | `:8082` | Separate internal HTTP listener reachable only by nodes |
| `COLINK_TUNNEL_GEOIP_DB` | empty | Optional mounted MaxMind GeoLite2-City `.mmdb` path |
| `COLINK_TUNNEL_EXCHANGE_WINDOW` | `120s` | Allocation-to-exchange deadline |
| `COLINK_TUNNEL_TICKET_TTL` | `30s` | Ticket lifetime |
| `COLINK_TUNNEL_MAX_DURATION` | `6h` | Maximum paired lifetime |
| `COLINK_TUNNEL_IDLE_TIMEOUT` | `120s` | No forwarded data in either direction |
| `COLINK_TUNNEL_MAX_BYTES` | `0` | Combined bytes; zero means unlimited |
| `COLINK_TUNNEL_PAIRING_TIMEOUT` | `30s` | Minimum pairing wait |
| `COLINK_TUNNEL_STALL_TIMEOUT` | `60s` | Blocked-write timeout |
| `COLINK_TUNNEL_ACCOUNT_CONCURRENT_LIMIT` | `10` | Outstanding allocation limit |
| `COLINK_TUNNEL_ACCOUNT_DAILY_BYTES` | `0` | Daily byte quota checked on allocation; zero means unlimited |
| `COLINK_TUNNEL_ALLOCATION_RATE_LIMIT` | `30` | Allocation requests per device per rolling minute |
| `COLINK_TUNNEL_TICKET_DEVICE_RATE_LIMIT` | `60` | Ticket requests per device per rolling minute |
| `COLINK_TUNNEL_TICKET_TUNNEL_RATE_LIMIT` | `60` | Ticket requests per tunnel per rolling minute |

Production `docker-compose.yml` forwards `COLINK_TUNNEL_ENABLED`, `COLINK_TUNNEL_SIGNING_KEYS`, `COLINK_TUNNEL_SIGNING_KID`, `COLINK_NODE_TOKEN`, and `COLINK_TUNNEL_GEOIP_DB` from `.env`. The remaining tunnel tuning variables use the code defaults unless they are added to the `server` service `environment` in Compose.

The exchange window should be significantly longer than the typical delivery time of business control messages, including retransmissions.

Clock skew (30 seconds) and the conservative retention margin (2 seconds) are code constants shared by the server and node. They are not deployment settings.

### GeoLite2 City

The database is optional and is never bundled. Download GeoLite2 City under MaxMind's license, mount the `.mmdb` read-only, and set `COLINK_TUNNEL_GEOIP_DB` to its container path. No address is sent to an external lookup service.

```yaml
services:
  server:
    environment:
      COLINK_TUNNEL_GEOIP_DB: /run/geoip/GeoLite2-City.mmdb
    volumes:
      - ./secrets/GeoLite2-City.mmdb:/run/geoip/GeoLite2-City.mmdb:ro
```

Without a database, selection is load-only. With one, the requester location comes from its HTTP client IP, the peer location from its online Cloud WebSocket connection IP, and a node location from its reported override or from GeoIP after resolving the public base URL's hostname.

## Node process

Release tags publish `ghcr.io/colinkdev/colink-server-tunnel-node`. For a standalone production node, copy [`.env.tunnel-node.example`](../../.env.tunnel-node.example), set its required values, and run:

```sh
docker compose --env-file .env.tunnel-node -f docker-compose.tunnel-node.yml up -d
```

The production Compose binds the plain node listener to `127.0.0.1:8090` by default, sets a 610-second stop grace, and raises the file-descriptor limit. Override `COLINK_NODE_BIND_ADDR` only when the listener is protected by a private network or firewall.

Build locally with `make build-tunnel-node` or `docker build -f Dockerfile.tunnel-node .`. The Makefile injects `git describe` as the heartbeat build version. For Docker, pass a build version explicitly when needed:

```sh
docker build -f Dockerfile.tunnel-node \
  --build-arg TUNNEL_NODE_VERSION=v1.2.0 .
```

The node configuration is intentionally small:

| Variable | Default | Meaning |
|---|---|---|
| `COLINK_NODE_PUBLIC_URL` | required | Public base URL, such as `wss://tunnel.example.com/colink-node`; no `/tunnel/v1` suffix |
| `COLINK_NODE_COORDINATOR_URL` | required | Internal API base URL |
| `COLINK_NODE_TOKEN` | required | The same shared token configured on the server |
| `COLINK_NODE_LISTEN_ADDR` | `:8090` | Plain HTTP/WebSocket listener |
| `COLINK_NODE_DRAIN_GRACE` | `10m` | Grace before remaining tunnels close with `4006` |
| `COLINK_NODE_MAX_TUNNELS` | `1000` | Capacity reported in heartbeats |
| `COLINK_NODE_LOCATION` | empty | Optional `latitude,longitude`, for example `35.68,139.77` |

The process generates a fresh UUID v4 node ID at every start. Its kind is hardcoded by the binary. It begins with no ticket-verification keys and rejects tickets until a heartbeat response installs the first key set.

The heartbeat interval (10 seconds), heartbeat/usage request timeout (5 seconds), usage interval (5 minutes), ticket clock skew (30 seconds), and retention margin (2 seconds) are constants.

## Public WebSocket proxy

The node always listens with plain HTTP/WebSocket, even when `COLINK_NODE_PUBLIC_URL` uses `wss://`. Terminate TLS at a reverse proxy or use L4 TCP pass-through. The proxy must:

- preserve WebSocket Upgrade/Connection headers;
- disable response/request buffering for the WebSocket stream (`proxy_buffering off` for nginx);
- use a read timeout well above 45 seconds; the node sends Ping every 15 seconds and declares a connection dead after 45 seconds without a frame;
- allow WebSocket messages of at least 1 MiB;
- stream without CDN-style buffering, transformation, rate shaping, or connection migration.

Do **not** place tunnel nodes behind a CDN. An L4 load balancer or TCP pass-through proxy is also acceptable.

A ready-to-adapt version is provided at [`deploy/nginx/tunnel-node.conf.example`](../../deploy/nginx/tunnel-node.conf.example). Example nginx configuration for a base URL of `wss://tunnel.example.com/colink-node`:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    server_name tunnel.example.com;

    ssl_certificate     /etc/nginx/tls/fullchain.pem;
    ssl_certificate_key /etc/nginx/tls/privkey.pem;

    location /colink-node/tunnel/ {
        proxy_pass http://127.0.0.1:8090/tunnel/;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_set_header Host $host;

        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 5m;
        proxy_send_timeout 5m;
        client_max_body_size 2m;
    }
}
```

The path mapping is significant: `<base URL>/tunnel/v1` must reach the node's `/tunnel/v1` handler.

## Internal network and secrets

- Never publish `COLINK_INTERNAL_API_ADDR` through the public nginx, a public host mapping, or a public firewall.
- On an untrusted network, `COLINK_NODE_COORDINATOR_URL` must use HTTPS with normal certificate verification. The node still serves clients through its separate plain listener behind the public proxy.
- Generate `COLINK_NODE_TOKEN` manually, for example with `openssl rand -base64 32`, and store it in the deployment secret store. It is not generated by the application. Never log it.
- Raise the node's file-descriptor limit, keep TCP buffer autotuning enabled, set the orchestrator stop grace longer than `COLINK_NODE_DRAIN_GRACE`, and synchronize clocks.

## Signing keys and rotation

Generate a separate Ed25519 key for each `kid`; never reuse a `kid` with different key material. The server stores private keys. Nodes receive public keys only through heartbeat responses; there is no initial public-key environment variable.

```sh
openssl genpkey -algorithm ED25519 -out tunnel-signing.pem
openssl pkey -in tunnel-signing.pem -outform DER | tail -c 32 | openssl base64 -A
```

Add a new key alongside the old key, wait until all healthy nodes report a revision containing it, switch `COLINK_TUNNEL_SIGNING_KID`, wait at least 90 seconds with the default timing, then remove the old key.

## Verification

Run:

```sh
go vet ./...
go build ./...
go test ./...
```

Database tests use `COLINK_TEST_DATABASE_DSN` and reset that database's public schema. For a full development smoke test, enable tunnels with the Compose command above, confirm the node appears healthy and key-confirmed, then tear the stack down with `docker compose -f docker-compose.dev.yml --profile tunnel down`.
