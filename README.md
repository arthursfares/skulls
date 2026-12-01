# skulls

A terminal-based voice/text chat app. Rooms are hosted by a signaling server, which peers use to exchange WebRTC offers/answers/ICE (Interactive Connectivity Establishment) candidates and establish a connection — once that handshake completes, audio and messages flows peer-to-peer directly.

<p align="center">
  <img src="dashboard.gif" width="400" alt="Login + Dashboard" />
  <img src="call.gif" width="400" alt="Call" />
</p>

## Components

- [`rtc-client/`](rtc-client/) — the TUI client (Bubble Tea + Lipgloss + WebRTC via pion, malgo for audio I/O, opus for encoding)
- [`signaling-server/`](signaling-server/) — WebSocket signaling + REST API server, with the additions the web client relies on (stored room chat, direct messages, avatars and room icons, CORS)
- [`signaling-server-lite/`](signaling-server-lite/) — the original TUI-only signaling server, a drop-in alternative for those who only use the terminal client; run it instead of `signaling-server/`, not alongside it

See each directory's README for setup and usage.

## Updates

### signaling-server-lite

The signaling server has grown to support the web client (stored chat, direct messages, avatars). The previous TUI-only version is kept in [`signaling-server-lite/`](signaling-server-lite/) for anyone who wants the simpler setup. New features land in [`signaling-server/`](signaling-server/).

### Image sharing in chat

The `/image` command shares a local file or http(s) URL image, rendered inline via the kitty graphics protocol ([bubblekitten](https://github.com/arthursfares/bubblekitten)) — this requires a terminal that supports the protocol.

<p align="center">
  <img src="demo-chat-image.png" width="400" alt="Image sharing in chat" />
</p>
