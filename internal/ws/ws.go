// Package ws implements the server side of RFC 6455 (The WebSocket
// Protocol) using only the Go standard library.
//
// It intentionally supports the subset needed by soshell: text and
// binary messages, ping/pong keepalive, the close handshake, and
// read/write deadlines. Compression extensions are not negotiated.
package ws

import (
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
)

// Message types, mirroring RFC 6455 opcodes for complete messages.
const (
	TextMessage   = 1
	BinaryMessage = 2
)

// Frame opcodes (RFC 6455 §5.2).
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrClosed is returned by ReadMessage and WriteMessage after the
// connection has been closed locally.
var ErrClosed = errors.New("ws: connection closed")

// HandshakeError reports a malformed WebSocket upgrade request.
type HandshakeError struct{ msg string }

func (e HandshakeError) Error() string { return "ws: bad handshake: " + e.msg }

// CloseError is returned by ReadMessage when the peer closes the
// connection via a close frame. Echoing the close is handled
// automatically before the error is returned.
type CloseError struct{ Code uint16 }

func (e CloseError) Error() string {
	return "ws: peer closed connection"
}

// tokenList reports whether a comma separated header value contains
// the given token (RFC 7230 list rule, case-insensitive).
func tokenList(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// acceptKey computes the Sec-WebSocket-Accept value for a given
// Sec-WebSocket-Key (RFC 6455 §4.2.2).
func acceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// Upgrade performs the server side of the opening handshake and
// returns the resulting connection. The request must already be routed
// here for the WebSocket endpoint; Upgrade validates the handshake
// headers, hijacks the connection, and writes the 101 response.
//
// The ResponseWriter must implement http.Hijacker (all net/http
// server writers do).
func Upgrade(w http.ResponseWriter, r *http.Request, maxMessage int64) (*Conn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "websocket: method not allowed", http.StatusMethodNotAllowed)
		return nil, HandshakeError{"request method is not GET"}
	}
	if !tokenList(r.Header.Get("Connection"), "upgrade") {
		http.Error(w, "websocket: missing 'Connection: Upgrade'", http.StatusBadRequest)
		return nil, HandshakeError{"'Connection: Upgrade' header required"}
	}
	if !tokenList(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket: missing 'Upgrade: websocket'", http.StatusBadRequest)
		return nil, HandshakeError{"'Upgrade: websocket' header required"}
	}
	if v := r.Header.Get("Sec-Websocket-Version"); v != "13" {
		w.Header().Set("Sec-Websocket-Version", "13")
		http.Error(w, "websocket: unsupported version", http.StatusUpgradeRequired)
		return nil, HandshakeError{"unsupported websocket version"}
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "websocket: missing 'Sec-WebSocket-Key'", http.StatusBadRequest)
		return nil, HandshakeError{"'Sec-WebSocket-Key' header required"}
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket: connection cannot be hijacked", http.StatusInternalServerError)
		return nil, HandshakeError{"ResponseWriter does not implement http.Hijacker"}
	}
	netConn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	if _, err := brw.WriteString(resp); err != nil {
		netConn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		netConn.Close()
		return nil, err
	}

	if maxMessage <= 0 {
		maxMessage = defaultMaxMessage
	}
	return newConn(netConn, brw.Reader, maxMessage), nil
}
