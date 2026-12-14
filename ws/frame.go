package ws

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
)

// maxFrameHeader is the largest header a frame can have on the wire:
// 2 bytes fixed + 8 bytes extended length, plus a 4-byte mask when
// the sender is a client.
const maxFrameHeader = 14

// appendLength appends the 7-bit / 16-bit / 64-bit length encoding,
// setting the MASK bit when masked is true.
func appendLength(frame []byte, n int, masked bool) []byte {
	var lenByte byte
	if masked {
		lenByte = 0x80
	}
	switch {
	case n <= 125:
		return append(frame, lenByte|byte(n))
	case n <= 0xFFFF:
		frame = append(frame, lenByte|126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		return append(frame, ext[:]...)
	default:
		frame = append(frame, lenByte|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		return append(frame, ext[:]...)
	}
}

// applyMask XORs data with a repeating 4-byte key (RFC 6455 §5.3).
func applyMask(mask [4]byte, data []byte) {
	for i := range data {
		data[i] ^= mask[i&3]
	}
}

// frameOpts controls buildFrame for client- vs server-direction
// frames.
type frameOpts struct {
	client bool
}

// buildFrame constructs a complete frame for opcode carrying payload.
func buildFrame(opts frameOpts, opcode byte, payload []byte) []byte {
	hdr := make([]byte, 0, maxFrameHeader+len(payload))
	hdr = append(hdr, byte(0x80|opcode)) // FIN + opcode
	hdr = appendLength(hdr, len(payload), opts.client)
	var frame []byte
	if opts.client {
		var mask [4]byte
		randomMask(&mask)
		hdr = append(hdr, mask[:]...)
		frame = make([]byte, 0, len(hdr)+len(payload))
		frame = append(frame, hdr...)
		frame = append(frame, payload...)
		applyMask(mask, frame[len(hdr):])
	} else {
		frame = make([]byte, 0, len(hdr)+len(payload))
		frame = append(frame, hdr...)
		frame = append(frame, payload...)
	}
	return frame
}

// randomMask fills mask with cryptographic randomness.
func randomMask(mask *[4]byte) {
	// crypto/rand is used to prevent cache-poisoning via chosen masks
	// (RFC 6455 §10.8 mitigation).
	if _, err := rand.Read(mask[:]); err != nil {
		panic("ws: crypto/rand failure: " + err.Error())
	}
}

// dataFrame and controlFrame remain the server-side conveniences used
// by Conn methods; both delegate to buildFrame.
func dataFrame(opcode MessageType, payload []byte) []byte {
	return buildFrame(frameOpts{client: false}, byte(opcode), payload)
}

func controlFrame(opcode byte, payload []byte) []byte {
	return buildFrame(frameOpts{client: false}, opcode, payload)
}

// clientDataFrame builds a masked client frame (used by Dial).
func clientDataFrame(opcode byte, payload []byte) []byte {
	return buildFrame(frameOpts{client: true}, opcode, payload)
}

// ProtocolError describes a violation detected by this side; the
// connection is closed with status 1002 (protocol error) when one is
// returned.
type ProtocolError struct{ msg string }

func (e ProtocolError) Error() string { return "ws: protocol violation: " + e.msg }

// protocolViolation tears down the connection with a 1002 close after
// returning the error to the caller.
func (c *Conn) protocolViolation(msg string) error {
	_ = c.closeOnce(func() ([]byte, error) {
		body := make([]byte, 2)
		binary.BigEndian.PutUint16(body, 1002)
		return controlFrame(opClose, body), nil
	})
	_ = c.conn.Close()
	return ProtocolError{msg: msg}
}

// OpcodeString returns a human-readable name for debugging use.
func OpcodeString(opcode int) string {
	switch opcode {
	case opText:
		return "text"
	case opBinary:
		return "binary"
	case opClose:
		return "close"
	case opPing:
		return "ping"
	case opPong:
		return "pong"
	}
	return fmt.Sprintf("opcode(%d)", opcode)
}
