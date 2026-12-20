# Soshell

Soshell is a web-based chat console: a Go server with a
command-driven, chatroom-style interface served over WebSockets.
The running version comes from the `VERSION` file (embedded at
build time); check it in-session with `/version`.

Architecture highlights:

* **Zero-framework WebSocket**: RFC 6455 implemented on the Go
  standard library (`ws/`, a reusable nested module) — no Gorilla,
  no third-party transport.
* **Semantic message protocol**: the server sends typed JSON
  messages (`message`, `info`, `prompt`, `error`, …); the client
  renders via DOM text nodes only, never `innerHTML`. No raw
  HTML/CSS crosses the wire.
* **Session resume**: every session (guest or account) gets a
  cryptographic resume token stored in `sessionStorage`. Reloads,
  reconnects, and deploys restore identity and the full set of
  joined rooms automatically — a session may hold up to 8
  concurrent room memberships (`MaxRooms`), and resume rejoins
  every one of them. Sessions survive server restarts via a
  persisted token registry (7-day sliding expiry; `/logout`
  unbinds the device).
* **Stdlib-only user storage**: `internal/core/store.go` persists
  accounts (bcrypt-hashed passwords) to an atomically-written JSON
  file. No embedded database.
* **Leeforest child-app compatible**: single plain-HTTP listener on
  `127.0.0.1:<port>` for deployment behind the
  [leeforest](https://github.com/lee8oi/leeforest) gateway
  (`soshell.leeforest.dev`), with SIGTERM drain inside the gateway's
  5s kill window, close frames delivered to connected clients on
  shutdown, and 25s keepalive pings against its 120s idle timeout.

## Commands

| Command | Where | Description |
|---|---|---|
| `/help` | anywhere | list commands; `/help <cmd>` for details |
| `/version` | anywhere | show the running version |
| `/login <name>` | lobby | log into a registered account (bcrypt, rate-limited) |
| `/register <name>` | lobby | create an account (interactive prompts) |
| `/logout` | lobby | return to guest identity (unbinds this device's resume token) |
| `/join <room>` | anywhere | join a room — works from the lobby *and* from a room; a session can join a second room without leaving the first |
| `/rooms` | lobby | list active rooms as sorted `name (n)` counts (e.g. `dev (3), ops (1)`); empty → "No active rooms." |
| `/clear` | lobby | clear the message view |
| `/part [<room>]` | room | leave a room; bare `/part` leaves your only room — several rooms joined and no arg prints a usage listing them |
| `/who [<room>]` | room | list room members; bare `/who` lists the room of the active tab |
| `/topic [<text>]` | room | show or set the room topic — bare shows "No topic set." when absent; single line, ≤160 characters; op-or-better in rooms with roles ("You need op status in this room."), any member in roleless rooms; the sole word `clear` clears (a topic that is exactly "clear" is unreachable); durable — survives restarts and empty rooms — and joining a room with a topic shows "Topic: <text>" after the ack |
| `/nick <name>` | anywhere | change your display name — the `Guest-` prefix is reserved case-insensitively ("The Guest- prefix is reserved."), names held by registered accounts are refused ("That name is held by an account.") except your own; roles follow the login, not the display name |
| `/op <name>` | room | grant op status — founder or global admin only (ops cannot op: "You need to be the room owner."); targets resolve by display name or account login |
| `/deop <name>` | room | revoke op status — same founder/global-admin gate; a global admin deopping the founder clears the founder record (supersession); "The founder cannot be deopped." guards self-deop |
| `/kick <name>` | room | remove a member — op status or better ("You need op status in this room."); instant rejoin is possible: kick is attention, ban is the durable tool |
| `/ban [<name>]` | room | op status or better to ban durably (account name + IP recorded, survives restart, same refusal); the bare form is the any-member view — account names verbatim, IP bans shown as "IP-banned (n)" to non-ops; there is no `/unban` |

Rooms carry two role tiers — founder (`@`) and op (`+`), both
visible as `/who` prefixes — and the role records are durable:
they survive restarts and outlive empty rooms. `/op` and `/deop`
are founder-or-global-admin only (ops cannot op). Server operators
assigned via the `-admin` launcher flag are global admins, whose
powers supersede room powers in any room.

Chat: any non-`/` line while in a room is broadcast to all members
(sender included), rendered as `[name] text`. The line needs a
target room: the active tab supplies it, but a session in several
rooms sending an untagged line gets an error ("chat needs a target
room"), not a broadcast. In the lobby it draws a hint instead.

Chat lines run against an abuse floor: a line over 1,000 Unicode
code points is rejected whole, never truncated ("Message too long
(max 1,000 characters)."), and a per-session, per-IP token bucket
(burst 5, refill 1 per 2 s) drops over-limit lines with a single
"You're sending messages too quickly. Slow down." per episode — the
next accepted line resumes normal flow.

The tab bar holds a Status tab plus one tab per joined room, with
unread-count badges capped at `99+`; every new connection greets
with "Connected to Soshell."

An `@name` token matching a room member (case-insensitive,
word-boundary checked; never your own name) highlights the line for
the mentioned member, and the room tab's accessible name gains
", mention". `document.title` reads "(N) soshell" while unread
exists and returns to "soshell" when cleared. An opt-in "enable
notifications" button appears when the Notification API exists and
permission is undecided; it prompts only on that click, fires only
while the page is hidden, and coalesces to one live notification —
denial falls back silently to title and badge.

Passwords must be 8–72 bytes. Failed logins are throttled per
account and per IP (5 strikes, escalating 30s → 15m blocks).

## Keyboard shortcuts

* **Alt+1…9** — quick-switch to tab 1…9 from anywhere, including
  while typing in the composer. Global; inert on macOS (Alt
  produces symbol characters there, so the digits never match).
* **Arrow Left / Arrow Right, Home / End** — move between tabs
  while focus is in the tab bar.
* **Delete** (the key labeled Delete on macOS sends Backspace) —
  with a room tab focused, leave that room: issues `/part` for
  that room.
* **×** on a room tab — leave that room (mouse affordance; same
  `/part`).
* **"Leave \<room\>" button** — at the top-right of each room
  panel: leaves that room (issues `/part`), with the same focus
  handoff as × and Delete.

## Build & Test

    go build ./...
    go test -race ./...

Dependencies: Go 1.27+, `golang.org/x/crypto` (bcrypt only).

The client script has its own parse gate. Before every commit —
in this checkout it is enforced by a git hook — verify:

    node --check public/scripts.js

Clones don't inherit git hooks; opt in after cloning with:

    scripts/install-hooks.sh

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
      "binary_path": "/opt/leeforest/apps/soshell/soshell.sh"
    }

`binary_path` points at the **launcher script**, not the binary
itself: the gateway spawns children with no CLI arguments, so the
launcher supplies soshell's flags (listen address, allowed origin,
data directory, `-trust-proxy`). Deploy is `git push` to the VPS
bare repo; the post-receive hook builds and signals the gateway.
Note that the hook's SIGHUP only reloads gateway config — updating
a running soshell binary requires a SIGTERM on the child process,
after which the gateway respawns it via the launcher.

The gateway handles TLS termination, subdomain routing, and process
supervision; see the leeforest `docs/child-app.md`.

## License

Mozilla Public License 2.0 — see `LICENSE`.
