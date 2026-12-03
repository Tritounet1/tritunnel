# Tritunnel

Self-hosted alternative to ngrok, written in Go. A gateway runs on your server;
an agent next to your web service opens one outbound connection to it, and the
service becomes reachable at `https://<name>.tunnel.example.com`.

- HTTP, streaming responses and WebSockets (dev-server hot reload works).
- Stable, chosen subdomains; random ones by default.
- Token authentication; automatic reconnection that keeps the same URLs.
- An MCP server (`tritunnel mcp`) so AI agents can publish the sites they build.

## How it works

```text
Visitor ─HTTPS─▶ Traefik ─▶ tritunnel-server ══ WebSocket (yamux) ══ tritunnel ─▶ localhost:PORT
```

The agent connects to `/api/v1/connect` over WebSocket and multiplexes it with
[yamux](https://github.com/hashicorp/yamux). The first stream carries JSON
control messages (`register`, `create_tunnel`, `close_tunnel`). For each visitor
connection the gateway opens a new stream, sends a one-line header naming the
tunnel, then relays raw HTTP bytes, which the agent pipes to the local service.

The gateway routes by `Host`: `<name>.<domain>` goes to a tunnel, any other host
reaches the gateway's own endpoints (`/health`, `/api/v1/connect`). The local
service receives `Host: localhost:PORT` (dev servers such as Vite reject unknown
hosts) and the public name in `X-Forwarded-Host`.

## Run locally

Go 1.25 or later. Browsers and curl resolve `*.localhost` to your machine, so no
DNS is needed:

```bash
# Terminal 1: gateway
go run ./cmd/tritunnel-server

# Terminal 2: expose a service listening on port 3000
go run ./cmd/tritunnel http --subdomain demo 3000

# Terminal 3
curl http://demo.tunnel.localhost:8080/
```

## Gateway

| Flag | Environment | Default |
| --- | --- | --- |
| `-addr` | `TRITUNNEL_ADDR` | `localhost:8080` |
| `-public-url` | `TRITUNNEL_PUBLIC_URL` | `http://tunnel.localhost:8080` |
| `-tokens` | `TRITUNNEL_TOKENS` (comma-separated) | none |
| `-trust-proxy` | `TRITUNNEL_TRUST_PROXY` | `false` |
| `-insecure-no-auth` | `TRITUNNEL_INSECURE_NO_AUTH` | `false` |

Tunnels get `<name>.<host of the public URL>`. Without tokens the gateway only
starts on a loopback address, unless `-insecure-no-auth` is set. Set
`-trust-proxy` when a reverse proxy in front sets `X-Forwarded-For/Proto`.

## Client

```bash
tritunnel [--server URL] [--token TOKEN] [--config FILE] http [--subdomain NAME] PORT|HOST:PORT
tritunnel [--server URL] [--token TOKEN] mcp [--listen ADDR] [--mcp-token TOKEN]
```

`--server` and `--token` also read `TRITUNNEL_SERVER` and `TRITUNNEL_TOKEN`, then
a JSON file (`--config`, else `./config.json`, else
`<user config dir>/tritunnel/config.json`). Flags win over the environment, which
wins over the file. See `config.example.json`.

### MCP server

`tritunnel mcp` keeps one connection to the gateway and offers three tools:

| Tool | Does |
| --- | --- |
| `expose_port(port, subdomain?, host?)` | Publishes a local web server and returns its URL |
| `list_tunnels()` | Lists open tunnels and whether they are online |
| `close_tunnel(subdomain)` | Closes a tunnel |

It speaks MCP over stdio by default. With `--listen 127.0.0.1:8765` it serves
streamable HTTP at `/mcp`, protected by `--mcp-token` if given. Example stdio
configuration:

```json
{
  "mcpServers": {
    "tritunnel": {
      "command": "tritunnel",
      "args": ["mcp"],
      "env": { "TRITUNNEL_SERVER": "https://tunnel.example.com", "TRITUNNEL_TOKEN": "…" }
    }
  }
}
```

## Deploy

`Dockerfile` builds the gateway (default target) and the client
(`--target client`). `docker-compose.yml` runs the gateway behind Traefik with a
wildcard certificate. [docs/DEPLOY.md](docs/DEPLOY.md) walks through a Dokploy +
OVH setup.

## Project structure

- `cmd/`: entry points for the two executables.
- `internal/protocol/`: JSON control messages and the stream header.
- `internal/transport/`: WebSocket as `net.Conn`, shared yamux settings.
- `internal/server/`: gateway: agent sessions, tunnel registry, reverse proxy.
- `internal/client/`: session, reconnecting supervisor, CLI, MCP server.

## Validation

```bash
go test -race ./...
go vet ./...
go build ./...
```
