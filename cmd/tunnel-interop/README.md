# Tunnel interoperability node

This opt-in tool implements the cross-client tunnel fixture. It starts the real relay with the real ticket issuer and verifier on `127.0.0.1` using a random port, signing key, node instance ID, tunnel ID, and 32-byte session secret. It needs no database. Production Docker images do not build or copy this command.

From the server repository, run it in a terminal and keep stdin open:

```sh
go run ./cmd/tunnel-interop -fixture /tmp/colink-tunnel-interop.json
```

To make the requester the TLS server instead:

```sh
go run ./cmd/tunnel-interop -fixture /tmp/colink-tunnel-interop.json -requester-tls-role server
```

Use an existing directory and a native path on Windows, for example `-fixture C:/Temp/colink-tunnel-interop.json`. The tool writes the fixture atomically through a temporary file in the same directory followed by a replacing rename. Wait for `INTEROP NODE ready` before launching clients. A fixture contains single-use tickets and is good for exactly one run; generate a fresh fixture for every client combination. Tickets expire after ten minutes.

The fixture contains `sessionSecret` as unpadded base64url for 32 random bytes. Each device entry contains its tunnel side, TLS role, and single-use tunnel ticket. `-requester-tls-role server` swaps the requester and peer TLS roles without changing their device IDs.

Launch each client repository's opt-in interop test with the same fixture path and a different device ID:

```sh
export COLINK_TUNNEL_INTEROP_FIXTURE=/tmp/colink-tunnel-interop.json
export COLINK_TUNNEL_INTEROP_DEVICE=660e8400-e29b-41d4-a716-446655440001
# Run the desktop or Android client interop test.
```

For the other process use `COLINK_TUNNEL_INTEROP_DEVICE=770e8400-e29b-41d4-a716-446655440002`. The fixture determines each process's TLS role. Clients use their production tunnel connector and TLS-over-stream helper:

- The `server` role generates a self-signed certificate, atomically writes its lowercase SHA-256 DER fingerprint to `<fixture>.fingerprint`, and serves HTTP/1.1 over ordinary TLS 1.3 directly on the tunnel stream.
- The `client` role pins that fingerprint, sends `POST /interop` with `Authorization: Bearer <sessionSecret>` and the specified 4 MiB body, verifies the 4 MiB response and hash header, then closes the WebSocket with `1000`.
- For the negative run, set `COLINK_TUNNEL_INTEROP_EXPECT=fingerprint-mismatch`; the client flips one fingerprint bit and passes only when the TLS handshake fails with a typed pin error before any HTTP request is sent.

Each client prints one result line:

```text
INTEROP OK side=<side> tlsRole=<tlsRole> sent=<bytes> received=<bytes>
INTEROP FAIL side=<side> tlsRole=<tlsRole> error=<typed error>
```

The node exits after the tunnel closes, Ctrl+C/SIGINT, SIGTERM, or stdin EOF. On tunnel termination it prints both close codes and cumulative forwarded byte counts:

```text
INTEROP NODE ended tunnelId=<uuid> requesterCloseCode=<code> peerCloseCode=<code> bytesRequesterToPeer=<bytes> bytesPeerToRequester=<bytes>
```

It does not print tickets, the session secret, or signing keys. The opt-in Go check builds the actual command, verifies the exact fixture fields and atomic replacement, and runs ordinary TLS 1.3 plus HTTP/1.1 in both role assignments and with a bad fingerprint:

```sh
COLINK_TUNNEL_INTEROP_GO_TEST=1 go test ./internal/integration -run '^TestInteropGoClients$' -count=1 -v -timeout=90s
```

In PowerShell:

```powershell
$env:COLINK_TUNNEL_INTEROP_GO_TEST = '1'
go test ./internal/integration -run '^TestInteropGoClients$' -count=1 -v -timeout=90s
Remove-Item Env:COLINK_TUNNEL_INTEROP_GO_TEST
```

Normal `go test ./...` skips this process-level check. Cross-repository interoperability is checked by running the desktop and Android production clients against this tool in both role assignments, desktop-to-desktop, Android-to-Android, and the fingerprint-mismatch case.
