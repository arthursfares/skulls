# signaling-server

WebSocket signaling + REST API server for skulls. Handles account
registration/login, room and invite management, room chat (stored,
encrypted at rest), and relays WebRTC signaling (offer/answer/ICE) between
connected peers over `/ws`. State is persisted to a local SQLite database via
GORM.

It serves both the TUI client ([`rtc-client/`](../rtc-client/)) and the web
client ([`rtc-client-web/`](../rtc-client-web/)). If you only use the TUI,
[`signaling-server-lite/`](../signaling-server-lite/) is the original, smaller
server without the web-oriented features (stored chat, direct messages,
avatars, CORS) or the encryption key setup. Both use the same service and
volume names, so run one or the other, not both.

## Layout

- `signaling_server.go` — entrypoint, WebSocket handler, message relay
- `http_api.go` — REST endpoints (register, login, rooms, invites, account)
- `messages_api.go` — room chat endpoints (history, send, images)
- `messages.go` — chat message storage
- `chatcrypto.go` — AES-256-GCM encryption of stored messages
- `events.go` — per-room server-sent event streams (presence, chat)
- `directs.go`, `directs_api.go` — direct messages (two-person rooms)
- `middleware.go` — per-IP rate limiting on auth endpoints
- `rooms.go` — in-memory room/peer state
- `roll.go` — dice rolls (shared by `/ws` and the chat API)
- `synthetic.go` — synthetic ("bot") peer support
- `store.go` — SQLite-backed persistent store
- `types_definitions.go` — shared request/response types
- `Dockerfile`, `docker-compose.yml`, `Caddyfile` — deployment

## Running locally

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o signaling-server .
# use GOARCH=arm64 instead if server is ARM
export CHAT_ENCRYPTION_KEY=$(openssl rand -base64 32)   # keep this somewhere safe
go run .
```

Listens on `:8080` and creates `skulls.db` (WAL mode) in the current
directory on first run.

## Configuration

- `CHAT_ENCRYPTION_KEY` (required): 32 random bytes, base64
  (`openssl rand -base64 32`). Encrypts stored chat messages (text, roll
  results, images) with AES-256-GCM. The server won't start without it.
  Messages are unreadable without this key, so back it up separately from
  the database: it protects the database file and its backups, not a
  compromised server. Authors, recipients and timestamps are not encrypted.

- `CHAT_ENCRYPTION_OLD_KEYS`: comma-separated previous keys. To rotate, move
  the current key here and set a new `CHAT_ENCRYPTION_KEY`; new messages use
  the new key, old ones stay readable. A message whose key is missing comes
  back as kind `undecryptable`.

- `DB_PATH`: SQLite database file. Defaults to `skulls.db`; a relative path
  resolves against the working directory. SQLite keeps its `-wal` and `-shm`
  files next to it under the same name.

- `ALLOWED_ORIGINS`: comma-separated browser origins allowed to call `/api/*` cross-origin.
  Needed when the web client ([`rtc-client-web/`](../rtc-client-web/)) is
  hosted on another origin. Unset means no CORS headers: only
  same-origin browsers and non-browser clients (the TUI) can use the API.
  `/ws` isn't affected; the WebSocket upgrader accepts any origin.

```
ALLOWED_ORIGINS=https://your-app.another-host-service.app ./signaling-server
```

## Running with Docker Compose

Brings up the signaling server behind Caddy, which terminates TLS
automatically via Let's Encrypt. `signal.example.com` -> `signaling-server:8080`.
Use it as the TUI client's `SIGNALING_SERVER_URL` and the web client's
`NEXT_PUBLIC_SIGNALING_URL`.

1. Edit `Caddyfile` and replace `signal.example.com` with your real domain
   (its DNS record must already point at the host). For local testing without
   a domain/TLS, use the commented `:80` block instead.
2. `ALLOWED_ORIGINS=https://your-app.another-host-service.app docker compose up -d --build`
   (or put `ALLOWED_ORIGINS` in a `.env` file next to `docker-compose.yml`)

Services:

- `signaling-server`: the Go binary, internal network only, not published to the host
- `caddy`: reverse proxy, listens on `80`/`443`

Caddy waits for `signaling-server` to report healthy (its Docker
`HEALTHCHECK` probes `8080`) before it starts routing traffic.

### Self-hosting the web client (optional)

`docker-compose.yml` and`Caddyfile` keep a commented-out setup 
for self-hosting the web client: an `rtc-client-web` service 
(built from `../rtc-client-web`, so that folder must
be on the host) and an `app.example.com` block that routes `/api/*` and `/ws`
to `signaling-server:8080` and everything else to `rtc-client-web:3000`. The
browser then stays on one origin, so `ALLOWED_ORIGINS` isn't needed.
Uncomment the service, its `depends_on` entry under `caddy`, and the Caddy
block.

## Room chat

Chat is stored on the server, so members can read and write it without
joining the call. The web client uses it; the TUI client keeps its
peer-to-peer data-channel chat, and the two don't see each other's messages.
Dice rolls are shared: a roll from either client is saved to chat history and
broadcast to the call as `roll-result` over `/ws`.

- `GET /api/rooms/{id}/messages?before=<id>&limit=<n>`: history page, oldest
  first, plus `hasMore`. Private messages appear only for sender and recipient.
- `POST /api/rooms/{id}/messages`: `{"kind":"chat","text"}`,
  `{"kind":"private","to","text"}`, `{"kind":"image","image":<base64>,"text"}`
  (JPEG/PNG/GIF/WebP, up to 4 MiB) or `{"kind":"roll","notation"}`.
  Rate-limited per user.
- `GET /api/rooms/{id}/messages/{msgId}/image`: an image message's bytes.
- `GET /api/rooms/{id}/events?token=…&after=<id>`: server-sent events:
  `presence` (who's in the call) and `message` (with `id:`, so a
  reconnecting `EventSource` gets what it missed via `Last-Event-ID`).

Messages are deleted with their room.

## Direct messages

A DM is a private room for exactly two users, so chat, history and calls
work as in any room. It can't take invites or be deleted, and it doesn't count
toward the 10-rooms-per-user limit. `GET /api/rooms` lists DMs separately
(`directs`, `directRequests`, `directPending`), so the TUI never sees them.

- `POST /api/directs {username}`: ask for a DM. Returns
  `{"status":"pending"}`, or `{"status":"open","room":{id,with}}` if the DM
  already exists (it's reopened) or they had already asked you.
- `POST /api/directs/accept|decline|cancel {username}`: answer a request, or
  withdraw your own. Declining doesn't tell the sender.
- `POST /api/directs/close {roomId}`: hide a DM for yourself only. It comes
  back when the other person posts in it, or when you message them again.

Deleting an account deletes every DM it was in. Room invites can also be
declined now: `POST /api/invites/{roomId}/decline`.

## Profile pictures and room icons

Users can set an avatar, and room owners an icon for their room. Clients crop
and shrink them before upload (the web client sends a 256px WebP); the server
takes JPEG/PNG/GIF/WebP up to 512 KiB and stores them unencrypted.
`GET /api/rooms` reports a version (last change, unix ms) for each: `icon` on
every room, and `avatars` (username -> version) for everyone you share a room,
DM, invite or DM request with. Clients refetch a picture when its version
changes. Both are additive, so the TUI ignores them.

- `POST /api/account/avatar {image:<base64>}`: set yours. Returns `{version}`.
- `DELETE /api/account/avatar`: remove yours.
- `GET /api/users/{name}/avatar`: anyone's, for any signed-in user.
- `POST|DELETE /api/rooms/{id}/icon`: set or remove a room's icon (owner only,
  not for DMs).
- `GET /api/rooms/{id}/icon`: a room's icon, for its members.

The GETs answer 404 when no picture is set. With `?v=<version>` they're cached
by the browser for good, since a new picture gets a new version. Avatars are
deleted with their account, icons with their room.

## Data persistence

The signaling container stores its SQLite database under
`/signaling-server/data`, backed by the `signaling_data` named volume, so
data survives container restarts and rebuilds.
