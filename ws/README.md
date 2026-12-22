# ws

A hand-rolled RFC 6455 (WebSocket Protocol) implementation using only
the Go standard library — no Gorilla, no third-party transport.

This is a reusable nested module of the soshell repository
(`github.com/lee8oi/soshell/ws`), consumed by the root module via a
relative `replace` directive.

## Feature scope

* Text and binary messages (`ws.TextMessage`, `ws.BinaryMessage` —
  typed `MessageType`)
* Ping/pong keepalive (server `Ping`, automatic pong replies)
* Close handshake with status codes; `CloseError` carries both the
  code and the peer's reason text
* Read/write deadlines on the connection; control-frame writes carry
  their own fresh deadline so they never inherit a stale data-path
  deadline
* Client dialing: `ClientDial` (plaintext `ws://`) and `ClientDialTLS`
  (`wss://` / `https://`, with a configurable `*tls.Config`;
  `ServerName` defaults from the URL host)
* Configurable maximum message size on the server side:
  `ws.Upgrade(w, r, ws.MaxMessage(bytes))` — defaults are split
  (sweep B11): 16 KiB reads / 1 MiB writes

Not supported: compression extensions (never negotiated).

## Usage example

See `example_test.go` for runnable godoc examples
(`ExampleUpgrade`, `ExampleClientDial`) — they run as part of
`go test`.

```go
conn, err := ws.Upgrade(w, r)
if err != nil {
    log.Fatal(err)
}
defer conn.Close()

for {
    mt, data, err := conn.ReadMessage()
    if err != nil {
        return
    }
    _ = conn.WriteMessage(mt, data)
    _ = conn.Ping()
}
```

Client side:

```go
conn, err := ws.ClientDial("ws://127.0.0.1:8080/ws", 5*time.Second)
// TLS: ws.ClientDialTLS("wss://example.com/ws", 5*time.Second, nil)
```

## Scope notes

* The server side (`Upgrade`) is the production path; it performs the
  RFC 6455 opening handshake over `net/http` connections. Functional
  options (`ws.MaxMessage`) configure per-connection limits; the
  defaults are 16 KiB reads / 1 MiB writes.
* `ClientDial` is plaintext-only (`ws://` URLs) — a convenience for
  local tests and tooling. TLS dialing goes through `ClientDialTLS`,
  which composes `tls.Client` around the TCP connection before the
  shared opening handshake.
