package ws

// Minimal RFC 6455 client implementation used only by tests to
// exercise the server-side implementation from the other side of a
// real TCP connection.

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const clientGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type testClient struct {
	conn net.Conn
	br   *bufio.Reader
}

// mustDial upgrades a WebSocket connection against srv.URL and
// verifies the server's opening handshake.
func mustDial(t *testing.T, rawURL string) *testClient {
	t.Helper()
	host := strings.TrimPrefix(rawURL, "http://")
	var keyBytes [16]byte
	rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.Dial("tcp", host)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	req := "GET /ws HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("upgrade status = %q", statusLine)
	}
	var accept, connected string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if line == "\r\n" {
			break
		}
		switch {
		case strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:"):
			accept = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		case strings.HasPrefix(strings.ToLower(line), "connection:"):
			connected = strings.ToLower(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]))
		}
	}
	if connected != "upgrade" {
		t.Fatalf("Connection header = %q", connected)
	}
	want := acceptKey(key)
	if accept != want {
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q", accept, want)
	}
	return &testClient{conn: conn, br: br}
}

// maskBytes applies the RFC 6455 client masking transformation.
func maskBytes(mask [4]byte, data []byte) {
	for i := range data {
		data[i] ^= mask[i&3]
	}
}

// writeRawFrame writes a masked client frame.
func (tc *testClient) writeRawFrame(final bool, opcode byte, payload []byte) error {
	var hdr []byte
	first := byte(0x80 | opcode)
	if !final {
		first &= ^byte(0x80)
	}
	hdr = append(hdr, first)
	n := len(payload)
	switch {
	case n <= 125:
		hdr = append(hdr, byte(0x80|n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		hdr = append(hdr, ext[:]...)
	default:
		hdr = append(hdr, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	var mask [4]byte
	rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	frame := append(hdr, payload...)
	maskBytes(mask, frame[len(hdr):])
	_, err := tc.conn.Write(frame)
	return err
}

func (tc *testClient) writeText(s string) error {
	return tc.writeRawFrame(true, opText, []byte(s))
}

// autoReplyPong reads one frame from the server; if it is a ping,
// replies with a pong echoing the payload, mimicking browser behavior.
func (tc *testClient) autoReplyPong() error {
	var hdr [2]byte
	if _, err := io.ReadFull(tc.br, hdr[:]); err != nil {
		return err
	}
	opcode := hdr[0] & 0x0F
	length := int(hdr[1] & 0x7F)
	payload := make([]byte, length)
	if _, err := io.ReadFull(tc.br, payload); err != nil {
		return err
	}
	if opcode == opPing {
		return tc.writeControlFrame(opPong, payload)
	}
	return nil
}

func (tc *testClient) writeControlFrame(opcode byte, payload []byte) error {
	return tc.writeRawFrame(true, opcode, payload)
}

// readMessage reads a server frame (never masked) and returns it.
func (tc *testClient) readMessage() (MessageType, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(tc.br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := MessageType(hdr[0] & 0x0F)
	length := int64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(tc.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(tc.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(tc.br, payload); err != nil {
		return 0, nil, err
	}
	return opcode, payload, nil
}
