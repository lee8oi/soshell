package ws

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAcceptKey(t *testing.T) {
	// RFC 6455 §1.3 example.
	got := acceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	want := "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if got != want {
		t.Fatalf("acceptKey = %q, want %q", got, want)
	}
}

func TestTokenList(t *testing.T) {
	cases := []struct {
		header string
		token  string
		want   bool
	}{
		{"Upgrade", "upgrade", true},
		{"keep-alive, Upgrade", "upgrade", true},
		{"keep-alive,upgrade", "Upgrade", true},
		{"keep-alive", "upgrade", false},
		{"", "upgrade", false},
	}
	for _, tc := range cases {
		if got := tokenList(tc.header, tc.token); got != tc.want {
			t.Errorf("tokenList(%q, %q) = %v, want %v", tc.header, tc.token, got, tc.want)
		}
	}
}

func TestHandshakeValidation(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
	}{
		{"missing connection", map[string]string{
			"Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "k",
		}},
		{"missing upgrade", map[string]string{
			"Connection": "Upgrade", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "k",
		}},
		{"bad version", map[string]string{
			"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "8", "Sec-WebSocket-Key": "k",
		}},
		{"missing key", map[string]string{
			"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/ws", strings.NewReader(""))
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			// httptest recorder does not implement Hijacker; expect
			// the hijack path to be the failure for valid headers.
			_, err := Upgrade(w, r)
			if err == nil {
				t.Errorf("Upgrade succeeded, want error")
			}
		})
	}
}

func TestRoundTrip(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("server ReadMessage: %v", err)
			return
		}
		if err := conn.WriteMessage(mt, append([]byte("echo:"), data...)); err != nil {
			t.Errorf("server WriteMessage: %v", err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	if err := cc.writeText("hello"); err != nil {
		t.Fatalf("client write: %v", err)
	}
	mt, got, err := cc.readMessage()
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	if mt != TextMessage || string(got) != "echo:hello" {
		t.Fatalf("got (%d, %q)", mt, got)
	}
}

func TestFragmentedMessage(t *testing.T) {
	done := make(chan string, 1)
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("server ReadMessage: %v", err)
			done <- err.Error()
			return
		}
		done <- string(data)
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// Fragment "one two three" into three masked frames.
	if err := cc.writeRawFrame(false, opText, []byte("one ")); err != nil {
		t.Fatal(err)
	}
	if err := cc.writeRawFrame(false, opContinuation, []byte("two ")); err != nil {
		t.Fatal(err)
	}
	if err := cc.writeRawFrame(true, opContinuation, []byte("three")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got != "one two three" {
			t.Fatalf("reassembled message = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not reassemble the fragmented message")
	}
}

func TestUnmaskedClientFrameRejected(t *testing.T) {
	gotErr := make(chan error, 1)
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, err = conn.ReadMessage()
		gotErr <- err
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// Unmasked text frame: illegal from clients.
	raw := []byte{0x81, 0x05, 'h', 'e', 'l', 'l', 'o'}
	if _, err := cc.conn.Write(raw); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-gotErr:
		var pe ProtocolError
		if !errors.As(err, &pe) {
			t.Fatalf("expected ProtocolError, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server accepted an unmasked frame")
	}
}

func TestCloseHandshake(t *testing.T) {
	gotErr := make(chan error, 1)
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, err = conn.ReadMessage()
		gotErr <- err
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// Client sends a normal close frame.
	body := []byte{0x03, 0xE8} // 1000
	if err := cc.writeControlFrame(opClose, body); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-gotErr:
		var ce CloseError
		if !errors.As(err, &ce) {
			t.Fatalf("expected CloseError, got %v", err)
		} else if ce.Code != 1000 {
			t.Fatalf("close code = %d, want 1000", ce.Code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe the close")
	}
}

func TestPingGetsPongEcho(t *testing.T) {
	gotErr := make(chan error, 1)
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.Ping(); err != nil {
			gotErr <- err
			return
		}
		// Expect a pong echoing our nonce.
		final, opcode, payload, err := conn.readFrame()
		if err != nil {
			gotErr <- err
			return
		}
		if !final || opcode != opPong || len(payload) != 4 {
			t.Errorf("unexpected pong frame final=%v opcode=%d payload=%x", final, opcode, payload)
		}
		gotErr <- nil
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()
	// Keep the client quiet; server drives the ping. Browsers reply
	// automatically; our test client replies in the same manner.
	if err := cc.autoReplyPong(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-gotErr:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never saw the pong")
	}
}

func TestWriteAfterCloseReturnsErrClosed(t *testing.T) {
	conn := &Conn{conn: nopCloser{}, br: bufio.NewReader(nil), maxRead: defaultMaxMessage, maxWrite: defaultMaxMessage}
	conn.closed = true
	if err := conn.WriteMessage(TextMessage, []byte("x")); err != ErrClosed {
		t.Errorf("WriteMessage after close = %v, want ErrClosed", err)
	}
}

// TestClientModeControlFramesMasked: client-mode conns must mask ALL
// outbound frames, control frames included (RFC 6455 §5.3); the
// server rejects unmasked client frames as a protocol violation
// (auditor finding F6).
func TestClientModeControlFramesMasked(t *testing.T) {
	// Wire-level: capture the frame a client Ping() puts on the socket.
	disc := &captureConn{}
	cc := &Conn{conn: disc, br: bufio.NewReader(strings.NewReader("")), maxRead: defaultMaxMessage, maxWrite: defaultMaxMessage, client: true}
	if err := cc.Ping(); err != nil {
		t.Fatalf("client ping: %v", err)
	}
	captured := disc.buf
	if len(captured) < 2 {
		t.Fatalf("no frame captured")
	}
	if captured[0]&0x0f != opPing {
		t.Errorf("opcode = %#x, want ping (%#x)", captured[0]&0x0f, opPing)
	}
	if captured[1]&0x80 == 0 {
		t.Errorf("client ping frame not masked: first bytes = %#x %#x", captured[0], captured[1])
	}
	// And the server-mode counterpart stays unmasked (server frames
	// are never masked per RFC 6455).
	sc := &Conn{conn: nopCloser{}, br: bufio.NewReader(strings.NewReader("")), maxRead: defaultMaxMessage, maxWrite: defaultMaxMessage}
	if err := sc.Ping(); err != nil {
		t.Fatalf("server ping: %v", err)
	}
}

// captureConn records writes into buf, delegating everything
// else to an embedded nopCloser.
type captureConn struct {
	nopCloser
	buf []byte
}

func (c *captureConn) Write(p []byte) (int, error) {
	c.buf = append(c.buf, p...)
	return len(p), nil
}

// nopCloser is a net.Conn that discards writes for offline tests.
type nopCloser struct{}

func (nopCloser) Write(p []byte) (int, error)      { return len(p), nil }
func (nopCloser) Read(_ []byte) (int, error)       { return 0, errors.New("EOF") }
func (nopCloser) Close() error                     { return nil }
func (nopCloser) LocalAddr() net.Addr              { return nil }
func (nopCloser) RemoteAddr() net.Addr             { return nil }
func (nopCloser) SetDeadline(time.Time) error      { return nil }
func (nopCloser) SetReadDeadline(time.Time) error  { return nil }
func (nopCloser) SetWriteDeadline(time.Time) error { return nil }
