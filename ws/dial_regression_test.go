package ws

// Regression tests for the dial-path defects (item 41): the client
// handshake must send the FULL RequestURI (query string included,
// "/" default for path-less URLs) and a Host header derived from the
// URL, not the socket's remote address. Latent defects: no in-repo
// caller used query strings or vhost routing, but both matter to any
// real deployment fronted by a router.

import (
	"bufio"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordingHandler captures the request line and Host header of the
// upgraded request; the captured values are copied out through done
// under a channel receive, giving the test a happens-before edge
// (conn.Close alone does not order the handler's writes).
func recordingHandler(gotReq *string, gotHost *string, upgraded *bool) (http.Handler, chan struct{}) {
	done := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, host := r.URL.RequestURI(), r.Host
		conn, err := Upgrade(w, r)
		if err != nil {
			*gotReq, *gotHost, *upgraded = req, host, false
			done <- struct{}{}
			return
		}
		*gotReq, *gotHost, *upgraded = req, host, true
		conn.Close()
		done <- struct{}{}
	}), done
}

func waitForUpgrade(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler never finished")
	}
}

func TestDialPreservesQueryString(t *testing.T) {
	var gotReq, gotHost string
	var upgraded bool
	h, done := recordingHandler(&gotReq, &gotHost, &upgraded)
	srv := httptest.NewServer(h)
	defer srv.Close()

	u := strings.Replace(srv.URL, "http://", "ws://", 1)
	c, err := ClientDial(u+"/ws?ticket=abc&v=2", 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
	waitForUpgrade(t, done)
	if !upgraded {
		t.Fatal("connection not upgraded")
	}
	if gotReq != "/ws?ticket=abc&v=2" {
		t.Fatalf("request URI = %q, want query string preserved", gotReq)
	}
}

func TestDialPathlessURLDefaultsToRoot(t *testing.T) {
	var gotReq, gotHost string
	var upgraded bool
	h, done := recordingHandler(&gotReq, &gotHost, &upgraded)
	srv := httptest.NewServer(h)
	defer srv.Close()

	u := strings.Replace(srv.URL, "http://", "ws://", 1)
	c, err := ClientDial(u, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
	waitForUpgrade(t, done)
	if !upgraded {
		t.Fatal("connection not upgraded")
	}
	if gotReq != "/" {
		t.Fatalf("request URI = %q, want \"/\" default", gotReq)
	}
}

func TestDialHostHeaderFromURL(t *testing.T) {
	var gotReq, gotHost string
	var upgraded bool
	// httptest binds 127.0.0.1; dial via the same authority and assert
	// the Host header the server sees equals the dialed host:port —
	// not a conn.RemoteAddr-derived value (pre-fix it was inverted).
	h, done := recordingHandler(&gotReq, &gotHost, &upgraded)
	srv := httptest.NewServer(h)
	defer srv.Close()

	u := strings.Replace(srv.URL, "http://", "ws://", 1)
	c, err := ClientDial(u+"/ws", 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
	waitForUpgrade(t, done)
	if !upgraded {
		t.Fatal("connection not upgraded")
	}
	want := strings.TrimPrefix(srv.URL, "http://")
	if gotHost != want {
		t.Fatalf("Host header = %q, want %q", gotHost, want)
	}
}

// TestClientDialTLSRoundTrip: the TLS variant of the dial path must
// complete a handshake and a message round trip against a real TLS
// server, with ServerName defaulting from the URL host.
func TestClientDialTLSRoundTrip(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if err := conn.WriteMessage(mt, append([]byte("tls-echo:"), data...)); err != nil {
			return
		}
	}))
	defer srv.Close()

	u := strings.Replace(srv.URL, "http://", "wss://", 1)
	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig
	c, err := ClientDialTLS(u+"/ws", 5*time.Second, &tls.Config{RootCAs: cfg.RootCAs, Certificates: cfg.Certificates})
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	defer c.Close()
	if err := ClientSendMessage(c, "hi"); err != nil {
		t.Fatalf("send: %v", err)
	}
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "tls-echo:hi" {
		t.Fatalf("echo = %q", data)
	}
}

// TestClientDialTLSRejectsPlaintextScheme: ClientDialTLS must refuse
// ws:// URLs and ClientDial must refuse wss:// URLs (no silent
// fallback either way).
func TestClientDialTLSRejectsPlaintextScheme(t *testing.T) {
	if _, err := ClientDialTLS("ws://127.0.0.1:1/ws", time.Second, nil); err == nil {
		t.Fatal("ClientDialTLS accepted ws:// URL")
	}
	if _, err := ClientDial("wss://127.0.0.1:1/ws", time.Second); err == nil {
		t.Fatal("ClientDial accepted wss:// URL")
	}
}

// TestDeadlinedWritePropagatesSetWriteDeadlineError: deadlinedWrite
// must surface a SetWriteDeadline failure, not swallow it (the
// package's own error story, auditor-found).
func TestDeadlinedWritePropagatesSetWriteDeadlineError(t *testing.T) {
	disc := &failingDeadlineConn{}
	c := &Conn{conn: disc, br: bufio.NewReader(strings.NewReader("")), maxRead: defaultMaxMessage, maxWrite: defaultMaxMessage}
	if err := c.Ping(); err == nil {
		t.Fatal("Ping succeeded despite SetWriteDeadline failure")
	}
}

// failingDeadlineConn fails SetWriteDeadline but accepts writes, so
// the only possible error source in a control write is the deadline
// call itself.
type failingDeadlineConn struct {
	nopCloser
}

func (failingDeadlineConn) SetWriteDeadline(time.Time) error {
	return &net.OpError{Op: "set", Net: "tcp", Err: errTestDeadline}
}

type sentinelError struct{}

func (sentinelError) Error() string { return "test deadline failure" }

var errTestDeadline error = sentinelError{}
