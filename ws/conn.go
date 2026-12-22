package ws

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"time"
)

const (
	// defaultMaxMessage bounds messages this side WRITES (outbound).
	// Deliberately NOT lowered alongside the read limit (sweep B11):
	// an inbound-tuned cap must never truncate an outbound frame —
	// a large /who listing or fan-out broadcast still ships whole.
	defaultMaxMessage = 1 << 20 // 1 MiB

	// defaultMaxRead bounds messages this side READS (inbound,
	// sweep B11): lowered 1 MiB -> 16 KiB (auditor band 8-16 KiB,
	// picked at the top: the longest legitimate inbound payload is
	// a chat line — 084 caps length at 1,000 code points, ≤4 KiB
	// worst-case UTF-8 — or a command/JSON envelope, both well
	// under). Refused BEFORE the payload buffer is allocated
	// (readFrame checks the length header first). Under the
	// command floor, not overlapping it: 084's length cap and
	// 108's token bucket still apply above this transport bound.
	defaultMaxRead = 16 << 10 // 16 KiB
)

// maxControlPayload is the RFC 6455 limit for control frame payloads.
const maxControlPayload = 125

// controlWriteTimeout bounds each control-frame write (ping, pong,
// close). Control frames are tiny and must never inherit a stale
// write deadline: Go deadlines are sticky until changed, so after an
// idle gap the deadline left by the last data write is already in
// the past and the control write fails instantly with i/o timeout —
// killing idle-but-healthy sessions at the first keepalive tick and
// turning teardown closes into codeless FINs. The prior deadline is
// saved and restored after the write so the data path's per-message
// deadline semantics are untouched.
const controlWriteTimeout = 10 * time.Second

// Conn is a server-side WebSocket connection over a hijacked TCP
// connection. Exactly one goroutine may call ReadMessage and one
// goroutine may write concurrently, as recommended by RFC 6455; the
// internal write mutex additionally serializes interleaved control
// frames, so Ping, WriteMessage and Close may be called from any
// goroutine.
type Conn struct {
	conn    net.Conn
	br      *bufio.Reader
	maxRead  int64 // inbound cap: readFrame + fragment reassembly
	maxWrite int64 // outbound cap: WriteMessage
	client   bool  // true when operating as client: writes masked, reads unmasked

	// idleRefresh, when non-zero, is added to the current time to
	// extend the read deadline whenever a ping or pong control frame is
	// successfully consumed in ReadMessage. Set via SetIdleRefresh; it
	// lets a ponging-but-otherwise-silent peer prove liveness. The
	// initial/per-data-message deadline policy stays with the caller.
	idleRefresh time.Duration

	writeMu sync.Mutex // serializes frame writes and closed flag
	closed  bool       // guarded by writeMu

	// priorWriteDeadline mirrors the write deadline last set by the
	// DATA path (SetWriteDeadline), so control-frame writers can
	// install their own fresh deadline and restore this one afterward.
	// Guarded by writeMu.
	priorWriteDeadline time.Time
}

func newConn(nc net.Conn, br *bufio.Reader, maxRead, maxWrite int64) *Conn {
	return &Conn{conn: nc, br: br, maxRead: maxRead, maxWrite: maxWrite}
}

// SetIdleRefresh arms control-frame deadline refreshes: after a
// successfully consumed ping or pong frame, the read deadline is
// pushed to now+idleRefresh. Zero (the default) disables it.
func (c *Conn) SetIdleRefresh(d time.Duration) { c.idleRefresh = d }

// LocalAddr returns the local network address.
func (c *Conn) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// RemoteAddr returns the remote network address.
func (c *Conn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

// SetReadDeadline sets the deadline for future Read calls and any
// currently-blocked Read.
func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

// SetWriteDeadline sets the deadline for future Write calls and any
// currently-blocked Write.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.writeMu.Lock()
	c.priorWriteDeadline = t
	c.writeMu.Unlock()
	return c.conn.SetWriteDeadline(t)
}

// ReadMessage reads the next data message, automatically replying to
// ping and pong control frames. Text and binary messages are
// assembled from fragments; control frames interleaved between
// fragments are handled per RFC 6455 §5.4.
func (c *Conn) ReadMessage() (MessageType, []byte, error) {
	pendingType := MessageType(-1) // opcode of the message being reassembled
	var pending []byte
	for {
		final, opcode, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch opcode {
		case opPing:
			// A failed pong during the peer's teardown window (socket
			// already closing underneath us) must not abort the read
			// loop: the close frame we are about to read matters more
			// than a control reply nobody is listening for. The failed
			// pong leaves the write side broken; any REAL problem
			// surfaces as the next read error.
			_ = c.writeControl(opPong, payload)
			c.refreshIdle()
		case opPong:
			// Unsolicited pongs are ignored; they simply clear the
			// peer's obligation. Payload size was validated in
			// readFrame. They still count as proof of liveness:
			// refresh the read deadline when armed.
			c.refreshIdle()
		case opClose:
			code := uint16(1005) // "no status" placeholder
			reason := ""
			switch len(payload) {
			case 0:
				// no status body
			case 1:
				return 0, nil, c.protocolViolation("close frame with 1-byte payload")
			default:
				code = binary.BigEndian.Uint16(payload[:2])
				reason = string(payload[2:])
				if !validCloseCode(code) {
					return 0, nil, c.protocolViolation("invalid close code")
				}
			}
			// Echo the close frame, then tear down the TCP connection.
			_ = c.closeOnce(func() ([]byte, error) {
				body := make([]byte, 2)
				binary.BigEndian.PutUint16(body, code)
				return c.controlFrameFor(opClose, body), nil
			})
			c.conn.Close()
			return 0, nil, CloseError{Code: code, Reason: reason}
		case opContinuation:
			if pendingType == -1 {
				return 0, nil, c.protocolViolation("continuation without initial frame")
			}
			pending = append(pending, payload...)
			if int64(len(pending)) > c.maxRead {
				return 0, nil, c.protocolViolation("message exceeds maximum size")
			}
			if final {
				return pendingType, pending, nil
			}
		case opText, opBinary:
			if pendingType != -1 {
				return 0, nil, c.protocolViolation("new data frame during fragmented message")
			}
			pendingType = MessageType(opcode)
			pending = payload
			if int64(len(pending)) > c.maxRead {
				return 0, nil, c.protocolViolation("message exceeds maximum size")
			}
			if final {
				return pendingType, pending, nil
			}
		default:
			return 0, nil, c.protocolViolation("reserved opcode")
		}
	}
}

// readFrame reads one complete frame from the wire.
func (c *Conn) readFrame() (final bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return
	}
	final = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := int64(hdr[1] & 0x7F)
	switch {
	case length == 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case length == 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}

	// length < 0: a 64-bit length with the top bit set casts
	// NEGATIVE (audit F3) — it would sail past the comparison below
	// and panic at the allocation. Reject it here, alongside the
	// over-limit check and BEFORE any allocation, on the same
	// protocolViolation/1002 path.
	if length < 0 || length > c.maxRead {
		err = c.protocolViolation("frame exceeds maximum size")
		return
	}
	if !masked && !c.client {
		// RFC 6455 §5.1: client-to-server frames must be masked.
		err = c.protocolViolation("unmasked client frame")
		return
	}

	// Control frames must be <=125 bytes and must not be fragmented.
	if isControl(opcode) && (length > maxControlPayload || !final) {
		err = c.protocolViolation("invalid control frame")
		return
	}

	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	if masked {
		applyMask(mask, payload)
	}
	return
}

// WriteMessage writes a single data message as one unfragmented frame.
func (c *Conn) WriteMessage(opcode MessageType, data []byte) error {
	if opcode != TextMessage && opcode != BinaryMessage {
		return c.protocolViolation("WriteMessage: invalid opcode")
	}
	return c.withWrite(func() ([]byte, error) {
		if int64(len(data)) > c.maxWrite {
			return nil, c.protocolViolation("WriteMessage: message exceeds maximum size")
		}
		if c.client { // client->server frames must be masked (RFC 6455 §5.3)
			return clientDataFrame(byte(opcode), data), nil
		}
		return dataFrame(opcode, data), nil
	})
}

// Underlying exposes the raw net.Conn for transport-level control
// (test tooling: abrupt TCP teardown without a close frame).
func (c *Conn) Underlying() net.Conn { return c.conn }

// Ping sends a ping control frame with a random nonce payload.
func (c *Conn) Ping() error {
	var nonce [4]byte
	rand.Read(nonce[:])
	return c.withControlWrite(func() ([]byte, error) {
		return c.controlFrameFor(opPing, nonce[:]), nil
	})
}

// controlFrameFor builds a control frame honoring the connection's
// direction: client-mode conns mask all outbound frames (RFC 6455
// §5.3 — client-to-server frames MUST be masked), server-mode conns
// send unmasked. Fixes the client-mode unmasked-control defect
// (auditor finding F6).
func (c *Conn) controlFrameFor(opcode byte, payload []byte) []byte {
	if c.client {
		return buildFrame(frameOpts{client: true}, opcode, payload)
	}
	return controlFrame(opcode, payload)
}

// writeControl writes a control frame; control payload limits were
// already validated by the caller.
func (c *Conn) writeControl(opcode byte, payload []byte) error {
	return c.withControlWrite(func() ([]byte, error) {
		return c.controlFrameFor(opcode, payload), nil
	})
}

// refreshIdle pushes the read deadline out by the armed idleRefresh
// duration after a consumed ping/pong control frame. Errors extending
// the deadline surface from the next read; there is nothing useful
// to do here (a failed SetReadDeadline also implies connection woes).
func (c *Conn) refreshIdle() {
	if c.idleRefresh <= 0 {
		return
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(c.idleRefresh))
}

// CloseWithCode performs the closing handshake: sends a close frame
// with the given status code, then closes the underlying connection.
func (c *Conn) CloseWithCode(code uint16) error {
	err := c.closeOnce(func() ([]byte, error) {
		body := make([]byte, 2)
		binary.BigEndian.PutUint16(body, code)
		return c.controlFrameFor(opClose, body), nil
	})
	c.conn.Close()
	return err
}

// Close closes the connection without a close frame.
func (c *Conn) Close() error {
	c.writeMu.Lock()
	c.closed = true
	c.writeMu.Unlock()
	return c.conn.Close()
}

// withWrite serializes a DATA-frame write under the write mutex; it is
// a no-op returning ErrClosed after the connection has closed. No
// deadline is managed here: the data path's per-message deadline
// policy (e.g. the writer goroutine's now+8s) stays with the caller.
func (c *Conn) withWrite(build func() ([]byte, error)) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return ErrClosed
	}
	frame, err := build()
	if err != nil {
		return err
	}
	_, err = c.conn.Write(frame)
	return err
}

// withControlWrite serializes a CONTROL-frame write under the write
// mutex with its own fresh deadline, saving and restoring whatever
// deadline the connection carried (so data-path semantics are
// unchanged). It is a no-op returning ErrClosed after the connection
// has closed.
func (c *Conn) withControlWrite(build func() ([]byte, error)) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return ErrClosed
	}
	return c.deadlinedWrite(build)
}

// deadlinedWrite runs build and writes the frame under a fresh
// control-write deadline, restoring the data path's tracked deadline
// afterward so its per-message semantics are unchanged. Caller holds
// writeMu.
func (c *Conn) deadlinedWrite(build func() ([]byte, error)) error {
	prior := c.priorWriteDeadline
	if err := c.conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout)); err != nil {
		return err
	}
	frame, err := build()
	if err == nil {
		_, err = c.conn.Write(frame)
	}
	// Restore the data path's deadline; surface a failure to do so too.
	if rerr := c.conn.SetWriteDeadline(prior); err == nil {
		err = rerr
	}
	return err
}

// closeOnce sends the frame produced by build exactly once, marking
// the connection closed so subsequent writes return ErrClosed. The
// close frame travels under the control-write deadline: inheriting a
// stale (already-expired) deadline from the idle data path is what
// turned teardown closes into codeless FINs.
func (c *Conn) closeOnce(build func() ([]byte, error)) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.closed = true
	return c.deadlinedWrite(build)
}

// isControl reports whether opcode is a control opcode.
func isControl(opcode byte) bool {
	return opcode&0x8 != 0
}

// validCloseCode reports whether code may appear in a close frame
// (RFC 6455 §7.4.1 / RFC 8311 §2).
func validCloseCode(code uint16) bool {
	switch code {
	case 1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011:
		return true
	}
	// 1004, 1005, 1006, 1015 are reserved / never-on-the-wire codes;
	// 3000-4999 are registered/private ranges.
	return code >= 3000 && code <= 4999
}
