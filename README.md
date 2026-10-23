# Tritunnel

Self-hosted reverse tunneling platform written in Go.

## Current status: phase 4

The client registers with the server over WebSocket, requests an HTTP tunnel,
and receives its ID and hostname. Active agents and tunnels are stored in memory
and removed when the client disconnects. Multiple clients can connect at once.

**HTTP request forwarding is not implemented yet** (phases 6 and 7).
The assigned hostname does not provide access to the local service yet.

## Run locally

With Go 1.24.1 or later, run these commands from the repository root:

```bash
# Terminal 1: server
go run ./cmd/tritunnel-server

# Terminal 2: client
go run ./cmd/tritunnel http 3000
```

`go run . http 3000` runs the same client. Press `Ctrl+C` to close the connection
and remove the tunnel from the server. You do not need a running local service
to test tunnel creation at this stage.

The server listens on `localhost:8080`. `GET /health` returns `{"status":"ok"}`.
To choose the listen address and the base domain for assigned hostnames:

```bash
go run ./cmd/tritunnel-server -addr localhost:9090 -domain tunnel.example.com
go run ./cmd/tritunnel --server http://localhost:9090 http 3000
```

The client accepts `http`, `https`, `ws`, and `wss` URLs and connects to
`/api/v1/connect`. `--addr` is an alias for `--server`.
Setting the domain does not configure DNS or TLS certificates.
`config.json` and authentication are not wired up yet.

For future configuration, copy the tracked template and fill in your own values:

```bash
cp config.example.json config.json
```

`config.json` is ignored by Git to keep local settings and tokens out of commits.
Until configuration loading is implemented, use `--server` to select the gateway.

## Project structure

- `cmd/`: entry points for the two executables.
- `internal/client/`: CLI commands and the client WebSocket session.
- `internal/server/`: HTTP/WebSocket endpoints and active agent/tunnel management.
- `internal/protocol/`: shared JSON message envelope and payload types.

Each connection uses a single loop to read and write application messages.
The manager protects its maps with a mutex. Server instances do not share
global state.

## Validation

```bash
go test -race ./...
go vet ./...
go build ./...
```
