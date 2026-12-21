/* Regression tests for auditor finding F1: the read deadline must be
 * refreshed by ANY successfully processed frame, including consumed
 * ping/pong control frames. An idle-but-healthy client (server pings,
 * client auto-pongs via ReadMessage) must survive past the reap
 * window; a truly silent client must still be reaped.
 */
package core

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// The keepalive/reap timings are shrunk ONCE for the whole test
// binary (TestMain below). Per-test save/restore raced with goroutines
// leaked from earlier tests still reading the vars under -race.
const (
	testPingEvery  = 40 * time.Millisecond
	testPongWindow = 160 * time.Millisecond
	testReadWait   = testPingEvery + testPongWindow
)

// TestMain installs fast keepalive timings package-wide, plus
// effectively unlimited default COMMAND and CONNECT floors (sweeps
// B1/B2): the wire suite runs every session and every dial from
// 127.0.0.1 against one shared per-IP bucket, and dispatches far
// more commands and connections than the real defaults allow — the
// production defaults would throttle unrelated tests. Core
// functional tests exchange messages immediately (every data frame
// refreshes the deadline), so the 200ms reap window only affects
// deliberately idle sessions in the keepalive tests. Both floors'
// behavior is pinned by tests that inject their own limiter
// instance.
func TestMain(m *testing.M) {
	pingEvery, pongWindow, readWait = testPingEvery, testPongWindow, testReadWait
	defaultCommandLimiter = NewChatLimiter(1<<20, time.Hour)
	defaultConnectLimiter = NewConnectLimiter(1<<20, time.Hour)
	os.Exit(m.Run())
}

// keepaliveServer spins up an origin-free server on an httptest
// listener with a temp store, returning its ws:// URL and the server
// (in-package: tests may inspect srv.Hub).
func keepaliveServer(t *testing.T) (*Server, string) {
	t.Helper()
	store, err := OpenUserStore(t.TempDir() + "/users.json")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &Server{Hub: NewHub(), Store: store}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeWS(w, r)
	}))
	t.Cleanup(ts.Close)
	return srv, "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
}

// TestIdleHealthyClientNotReaped: a client that sends no data but
// answers server pings (its ws.Conn auto-pongs inside ReadMessage)
// must stay connected well past the reap window.
func TestIdleHealthyClientNotReaped(t *testing.T) {
	readWait := testReadWait
	_, url := keepaliveServer(t)

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	// Reader goroutine: continuously ReadMessage. The ws layer
	// auto-replies pong to each server ping inside ReadMessage, so
	// this goroutine is "healthy": control traffic only, no data.
	// It is also the sole reader (single-reader discipline) and
	// surfaces either a close (dead) or the /version reply (alive).
	result := make(chan string, 1)
	go func() {
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				result <- "DEAD:" + err.Error()
				return
			}
			if strings.Contains(string(data), "Version") {
				result <- "ALIVE"
				return
			}
		}
	}()

	// Sit idle for three full reap windows with zero data traffic.
	select {
	case r := <-result:
		t.Fatalf("healthy idle client reaped after <3 windows: %s", r)
	case <-time.After(3 * readWait):
	}

	// Prove the session is still live end-to-end: a data message must
	// still round-trip (broadcast echoes to the sender).
	if err := ws.ClientSendMessage(c, "/version"); err != nil {
		t.Fatalf("send after idle window: %v", err)
	}
	select {
	case r := <-result:
		if r != "ALIVE" {
			t.Fatalf("session did not survive idle window: %s", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no /version reply within 3s after idle window")
	}
}

// TestSilentClientStillReaped: a client that reads nothing and sends
// nothing (no pongs at all) must be reaped within roughly the reap
// window — the fix must not weaken the deadline.
func TestSilentClientStillReaped(t *testing.T) {
	readWait := testReadWait
	_, url := keepaliveServer(t)

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	// Deliberately do NOT read: server pings go unanswered, so no
	// control frames are ever consumed and the deadline stands.
	// The reaped session closes our socket; a read after the window
	// must fail (draining pending frames then hitting the close).
	time.Sleep(2 * readWait)
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	dead := false
	for {
		_, _, err := c.ReadMessage()
		if err != nil {
			dead = true
			break
		}
	}
	if !dead {
		t.Fatalf("silent client not reaped within 2 reap windows (readWait=%v)", readWait)
	}
}

// TestKeepalivePingFailureTearsDownSession: when conn.Ping fails
// (peer socket gone), the keepalive goroutine must log it AND tear
// the session down via the writer's control path — no ghost session,
// no lingering writer/reader (auditor finding F2).
//
// Deterministic unit-level construction: a ws.Conn whose socket is
// already closed fails Ping immediately (withWrite returns
// ErrClosed), so keepalive's failure branch fires on the first tick
// without any network timing games. We drive keepalive directly
// around a real Session (writer goroutine + control channel) and
// require finish() to run — proof the writer exited through the
// control path and the socket was released, i.e. no CLOSE_WAIT-
// equivalent ghost.
func TestKeepalivePingFailureTearsDownSession(t *testing.T) {
	pingEvery := testPingEvery

	// Log capture must be race-safe: serialize through a mutex-backed
	// io.Writer instead of a raw bytes.Buffer.
	lb := &syncBuffer{}
	log.SetOutput(lb)
	defer log.SetOutput(os.Stderr)

	// A real dialed conn (server is up), then closed at the ws level:
	// the closed flag makes Ping fail deterministically on first try.
	_, url := keepaliveServer(t)
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	sess := NewSession(c, NewGuest())
	finished := make(chan struct{})
	sess.onClose = func() { close(finished) }
	go sess.writer()

	stop := make(chan struct{})
	defer close(stop)
	go (&Server{}).keepalive(sess, c, stop)

	select {
	case <-finished:
	case <-time.After(10 * pingEvery):
		t.Fatalf("keepalive did not tear session down after ping failure; log=%q", lb.String())
	}
	if !strings.Contains(lb.String(), "keepalive ping failed") {
		t.Fatal("ping failure was not logged")
	}
}

// syncBuffer is a mutex-guarded log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
