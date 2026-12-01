# signaling-server

WebSocket signaling + REST API server for skulls. Handles account
registration/login, room and invite management, and relays WebRTC signaling
(offer/answer/ICE) between connected peers over `/ws`. State is persisted to
a local SQLite database via GORM.

## Layout

- `signaling_server.go` — entrypoint, WebSocket handler, message relay
- `http_api.go` — REST endpoints (register, login, rooms, invites, account)
- `middleware.go` — per-IP rate limiting on auth endpoints
- `rooms.go` — in-memory room/peer state
- `roll.go` — dice-roll notation parsing
- `synthetic.go` — synthetic ("bot") peer support
- `store.go` — SQLite-backed persistent store
- `types_definitions.go` — shared request/response types
- `Dockerfile`, `docker-compose.yml`, `Caddyfile` — deployment

## Running locally

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o signaling-server .
# use GOARCH=arm64 instead if server is ARM
go run .
```

Listens on `:8080` and creates `skulls.db` (WAL mode) in the current
directory on first run.

## Running with Docker Compose

Brings up the signaling server and the web client
([`rtc-client-web/`](../rtc-client-web/)) behind Caddy, which terminates TLS
automatically via Let's Encrypt. Two subdomains, both pointing at this host:

- `signal.example.com` -> `signaling-server:8080` only. Use this as the TUI
  client's `SIGNALING_SERVER_URL`.
- `app.example.com` -> the web client. Its `/api/*` and `/ws` are also routed
  to `signaling-server:8080`, so the browser stays on one origin and the Go
  server needs no CORS. Everything else goes to `rtc-client-web:3000`.

1. Edit `Caddyfile` and replace `signal.example.com` and `app.example.com`
   with your real subdomains (DNS records for both must already point at the
   host). For local testing without a domain/TLS, use the commented `:80`
   block instead.
2. `docker compose up -d --build`

Services:

- `signaling-server`: the Go binary, internal network only, not published to the host
- `rtc-client-web`: the Next.js web client (standalone build), internal network only
- `caddy`: reverse proxy, listens on `80`/`443`, routes by path as above

Caddy waits for `signaling-server` and `rtc-client-web` to report healthy
(their Docker `HEALTHCHECK`s probe `8080` and `3000`) before it starts
routing traffic.

## Data persistence

The signaling container stores its SQLite database under
`/signaling-server/data`, backed by the `signaling_data` named volume, so
data survives container restarts and rebuilds.
