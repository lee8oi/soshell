# ws

A hand-rolled RFC 6455 (WebSocket Protocol) implementation using only
the Go standard library — no Gorilla, no third-party transport.

This is a reusable nested module of the soshell repository
(`github.com/lee8oi/soshell/ws`), consumed by the root module via a
relative `replace` directive.

## Feature scope

* Text and binary messages (`TextMessage`, `BinaryMessage`)
* Ping/pong keepalive (server `Ping`, automatic pong replies)
* Close handshake (server-initiated close with status codes)
* Read/write deadlines on the connection
* Client-mode frame masking (`ClientDial` / `ClientHandshake` /
  `ClientSendMessage`)

Not supported: compression extensions (never negotiated).

## Usage example

```go
conn, err := ws.Upgrade(w, r, nil)
if err != nil {
    log.Fatal(err)
}
defer conn.Close()

for {
    _, data, err := conn.ReadMessage()
    if err != nil {
        return
    }
    _ = conn.WriteMessage(ws.TextMessage, data)
    _ = conn.Ping()
}
```

## Scope notes

* The server side (`Upgrade`) is the production path; it performs the
  RFC 6455 opening handshake over `net/http` connections.
* `ClientDial` is plaintext-only (`ws://` URLs) — a convenience for
  local tests and tooling. TLS (`wss://`) dialing is deliberately out
  of scope for the current stage.
