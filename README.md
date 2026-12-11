# Soshell

Soshell is a web-based chat console: a Go server with a
command-driven, chatroom-style interface served over WebSockets.
Current version: **0.0.2** (see `VERSION`).

Architecture highlights:

* **Zero-framework WebSocket**: RFC 6455 implemented on the Go
  standard library (`internal/ws`) — no Gorilla, no third-party
  transport.
* **Semantic message protocol**: the server sends typed JSON
  messages (`message`, `info`, `prompt`, `error`, …); the client
  renders via DOM text nodes only, never `innerHTML`. No raw
  HTML/CSS crosses the wire.
* **Stdlib-only user storage**: `internal/core/store.go` persists
  accounts (bcrypt-hashed passwords) to an atomically-written JSON
  file. No embedded database.
* **Leeforest child-app compatible**: single plain-HTTP listener on
  `127.0.0.1:<port>` for deployment behind the
  [leeforest](https://github.com/lee8oi/leeforest) gateway
  (`soshell.leeforest.dev`), with SIGTERM drain inside the gateway's
  5s kill window and 25s keepalive pings against its 120s idle
  timeout.

## Commands

| Command | Where | Description |
|---|---|---|
| `/help` | anywhere | list commands; `/help <cmd>` for details |
| `/version` | anywhere | show the running version |
| `/login <name>` | lobby | log into a registered account (bcrypt, rate-limited) |
| `/register <name>` | lobby | create an account (interactive prompts) |
| `/logout` | lobby | return to guest identity |
| `/connect <room>` | lobby | join a room |
| `/rooms` | lobby | list active rooms |
| `/clear` | lobby | clear the message view |
| `/disconnect` | room | leave the current room |
| `/who` | room | list room members |

Chat: any non-`/` line while in a room is broadcast to all members
(sender included), rendered as `[name] text`. In the lobby it draws
a hint instead.

Passwords must be 8–72 bytes. Failed logins are throttled per
account and per IP (5 strikes, escalating 30s → 15m blocks).

## Build & Test

    go build ./...
    go test -race ./...

Dependencies: Go 1.27+, `golang.org/x/crypto` (bcrypt only).

## Run Locally

    go run . -addr 127.0.0.1:8082

Then open <http://localhost:8082>. Flags:

    -addr <host:port>          listen address (default 127.0.0.1:8082)
    -public <dir>              static web directory (default "public")
    -data <dir>                data directory, user store (default "data")
    -origin <url>              allowed WebSocket origin (default: any)
    -trust-proxy               trust X-Forwarded-For (behind gateway only)
    -shutdown-grace <dur>      graceful shutdown budget (default 4s)

## Deploy (leeforest gateway)

Soshell runs as a leeforest child app:

    {
      "hostname": "soshell.leeforest.dev",
      "upstream_port": 8082,
      "binary_path": "/opt/leeforest/apps/soshell/soshell"
    }

The gateway handles TLS termination, subdomain routing, and process
supervision; see the leeforest `docs/child-app.md`. Start soshell
with `-origin https://soshell.leeforest.dev -trust-proxy
-data <datadir>` when running behind it.

## Versioning

`VERSION` (embedded at build time via `go:embed`) is the single
source of truth; `/version` reports it in-session.

* Dev: patch bumps per completed task (0.0.1 → 0.0.2 → …)
* Stable: minor bumps per release milestone (0.1.0, 0.2.0, …),
  tagged and published to GitHub
* 1.0.0: reserved for the full-featured state

## License

Mozilla Public License 2.0 — see `LICENSE`.
