# signaling-server-web

WebSocket signaling + REST API server for skulls. Handles account
registration/login, room and invite management, room chat (stored,
encrypted at rest), and relays WebRTC signaling (offer/answer/ICE) between
connected peers over `/ws`. State is persisted to a local SQLite database via
GORM.

## Layout

- `signaling_server.go` — entrypoint, WebSocket handler, message relay
- `http_api.go` — REST endpoints (register, login, rooms, invites, account)
- `messages_api.go` — room chat endpoints (history, send, images)
- `messages.go` — chat message storage
- `reactions.go` — emoji reactions on chat messages
- `gifs.go` — GIF search (proxied to KLIPY)
- `chatcrypto.go` — AES-256-GCM encryption of stored messages
- `events.go` — per-room server-sent event streams (presence, chat)
- `calls.go` — express calls opened from a link, and ending them once empty
- `sfu.go` — selective forwarding unit (pion) for express calls, when turned on
- `directs.go`, `directs_api.go` — direct messages (two-person rooms)
- `middleware.go` — per-IP rate limiting on auth endpoints
- `allowlist.go` — optional list of usernames allowed to register and log in
- `rooms.go` — in-memory room/peer state
- `outbox.go` — each socket's outgoing queue (never blocks; keepalive pings)
- `turn.go` — ICE servers for clients, with short-lived TURN credentials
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

- `ALLOWED_USERS`: comma-separated usernames allowed to register and log in
  (e.g. `alice,bob,carol`), like an OAuth app in testing mode; anyone else
  gets 403. Matching ignores case. Unset or empty: anyone can. Read at
  startup, so a change needs a restart, which also logs everyone out
  (sessions are in memory): someone taken off the list can't keep a session.

- `KLIPY_API_KEY`: API key for GIF search, from KLIPY's partner panel
  (https://partner.klipy.com/api-keys). Without it, `GET /api/gifs` answers
  503 and the web client's GIF tab says GIF search isn't set up.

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

- `SFU_UDP_PORT`: turns on the SFU for express calls (see [SFU](#sfu)); all
  call media goes through this one UDP port, e.g. `50000`. Unset: calls stay
  a peer-to-peer mesh.

- `SFU_PUBLIC_IP`: the address clients reach `SFU_UDP_PORT` on, when it isn't
  one of the server's own interface addresses (behind NAT, or in a container).
  It replaces them in the SFU's ICE candidates.

- `TURN_URLS`, `TURN_SECRET`: a TURN relay for clients whose network blocks
  UDP or direct connections. `TURN_URLS` is comma-separated (e.g.
  `turn:turn.example.com:3478?transport=udp,turn:turn.example.com:3478?transport=tcp`),
  `TURN_SECRET` is the relay's shared secret (coturn's `static-auth-secret`).
  Each client gets credentials valid for 12 hours in its `welcome` message
  (`iceServers`), so the secret never leaves the server. Unset: STUN only.
  `STUN_URLS` overrides the default STUN server.

## Signaling socket

Every message to a client goes through its outbox (`outbox.go`): a send
never blocks the sender, and a send to someone who just left is ignored. If
a client's queue fills up (256 messages), its connection is closed rather
than silently losing an offer or ICE candidate; the client reconnects. The
server pings every 25 seconds and drops a socket that's been silent for 60,
so a vanished client leaves the call instead of lingering in it.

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

The SFU is on by default here: set `SFU_PUBLIC_IP` (the host's public IP) in
`.env`, and open UDP port 50000 (or your `SFU_UDP_PORT`) in the host's
firewall. Compose publishes it straight from the container: media doesn't go
through Caddy. Set `SFU_UDP_PORT=` (empty) to go back to the mesh.

To add the TURN relay, set `TURN_SECRET` (`openssl rand -hex 32`) and
`TURN_URLS` (e.g. `turn:<host>:3478?transport=udp,turn:<host>:3478?transport=tcp`)
in `.env`, open 3478/udp, 3478/tcp and 49160-49200/udp, and start with
`docker compose --profile turn up -d`. coturn runs on the host network; it
refuses to relay to private address ranges.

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
- `{"kind":"gif","gif":{"url","width","height"}}` posts a GIF. It's stored as a
  link only (it must point at KLIPY's CDN), and viewers load it from there.
- `GET /api/gifs?q=<search>&page=<n>`: GIF search through KLIPY (trending
  without `q`), `{"gifs":[{"id","title","preview","send"}],"hasNext"}`, each
  of `preview`/`send` being `{"url","width","height"}`. The API key stays on
  the server; KLIPY gets an opaque per-user id, never the username.
- `POST /api/rooms/{id}/messages/{msgId}/reactions`: `{"emoji":"👍","on":true}`
  adds your reaction, `"on":false` removes it. Answers with the message's
  reactions, `{"messageId","reactions":[{"emoji","users"}]}`. At most 20
  different emoji per message. Rate-limited with sending.
- `GET /api/rooms/{id}/events?token=…&after=<id>`: server-sent events:
  `presence` (who's in the call), `message` (with `id:`, so a
  reconnecting `EventSource` gets what it missed via `Last-Event-ID`) and
  `reaction` (a message's full reaction list after a change; these aren't
  replayed, so clients re-read recent history after reconnecting).

History messages carry their `reactions`. Reactions are stored in plaintext,
unlike message bodies. Messages are deleted with their room, and reactions
with their message.

## Calls from a link

The web client's calls, Google Meet style. A call is a room with the
`express` flag whose id is a code like `abc-defg-hij`; once joined, chat,
`/members`, `/events` and `/ws` work as for any room. Calls aren't listed by
`GET /api/rooms` and don't count toward the room limit, so the TUI never sees
them.

- `POST /api/calls`: open a call, `{"id","owner"}`. At most 5 open per user.
- `POST /api/calls/{id}/join`: become a member (anyone signed in with the
  code). 404 if it doesn't exist or has ended. Rate-limited per user.
- `DELETE /api/rooms/{id}`: the owner ends it for everyone. Call sockets get
  `room-deleted`; event streams get an `ended` event.
- `GET /api/me`: `{"username"}`, to check a stored session.

A call is deleted, with its members and chat, once nobody has had it open (in
the call or on its event stream) for 60 seconds. Calls can't take invites.

## SFU

With `SFU_UDP_PORT` set, express calls don't use a mesh. Each participant
keeps one WebRTC connection, to the server, uploads each stream once, and the
server forwards it to everyone else. In a mesh, each participant uploads (and
encodes) a copy for every other one: with 6 people, a screen share goes up 5
times. The TUI's rooms aren't affected; they stay a mesh.

- The `welcome` message says `"mode": "sfu"` (or `"mesh"`).
- The server's peer id is `sfu`. It always makes the offer, with a `slots`
  field mapping each of the client's sources (`mic`, `media`, `camera`,
  `screen`) to the mid of the m-line to send it on. The client answers and
  sends its ICE candidates `to: "sfu"`.
- Forwarded media arrives on streams with the id `<peerId>_<slot>`.
- Without a data channel between peers, call state and music player messages
  go over the socket as `peer-data`: `to` one peer, or to the whole room when
  it's empty.
- A client whose connection to the SFU failed sends `sfu-reset`, and gets a
  fresh connection and offer.

Only Opus and VP8 are offered. There's no simulcast or bandwidth estimation:
each source has a fixed bitrate cap set by the client, and the server's
upload grows with participants × streams. For 6 people with every camera on
(~1 Mbps each), that's about 30 Mbps out.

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

## Data persistence

The signaling container stores its SQLite database under
`/signaling-server/data`, backed by the `signaling_data` named volume, so
data survives container restarts and rebuilds.
