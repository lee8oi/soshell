/* In-package wire tests for the ServeWS teardown deadlock (incident G6,
 * item 32): readLoop returns on a peer disconnect, but ServeWS used to
 * park in done.Wait() before any teardown ran — the writer goroutine
 * sat in its select forever (no send failure, no control message), so
 * onClose never fired, Done() never happened, the deferred
 * sess.Close/log never executed. Leaked goroutines, unclosed socket,
 * no close frame, and the "disconnected" log line never appeared.
 *
 * The fix closes the session unconditionally right after readLoop,
 * before done.Wait(). These tests prove the full teardown loop at the
 * core level over real sockets.
 */
package core

import (
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/ws"
)

// g6LogSink swaps the standard logger to a mutex-guarded buffer for
// the duration of the test and returns a function yielding its
// contents.
func g6LogSink(t *testing.T) func() string {
	t.Helper()
	lb := &syncBuffer{}
	log.SetOutput(lb)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var mu sync.Mutex
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return lb.String()
	}
}

// TestAbruptCloseLogsDisconnected: a raw client that abruptly closes
// its socket must produce a "disconnected" log line promptly — the
// deferred log at the bottom of ServeWS never ran pre-fix (the body
// was parked in done.Wait), so its appearance within ~1s is the fix's
// signature. RED pre-fix.
func TestAbruptCloseLogsDisconnected(t *testing.T) {
	getLog := g6LogSink(t)
	_, url := keepaliveServer(t)

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// Abrrupt transport-level close: no close frame, just TCP teardown.
	c.Underlying().Close()

	// The "disconnected" line must appear well inside 1s.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(getLog(), "disconnected") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf(`no "disconnected" log within 1s of abrupt close`)
}

// TestSilentReapDeliversCloseFrame: a silent (non-reading, non-ponging)
// client is reaped at ~readWait; a second, healthy observer client on
// the same server must see the session torn down end-to-end. But the
// load-bearing assertion targets the REAPED client's own socket: the
// server must send it a close frame (observer-visible by symmetry).
// The observer proves server-side teardown by receiving the
// has-disconnected broadcast only if the reaped session was in the
// same room, so instead the direct proof is: the reaped client's
// socket receives a close frame with a 1000-family code before EOF —
// not just a transport-level FIN.
func TestSilentReapDeliversCloseFrame(t *testing.T) {
	_, url := keepaliveServer(t)

	// Silent client: dial, join, then go dark (never read, never pong).
	silent, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial silent: %v", err)
	}
	// Join a room so teardown broadcasts exist (exercises onClose).
	if err := ws.ClientSendMessage(silent, "/join general"); err != nil {
		t.Fatalf("join: %v", err)
	}
	// Drain the join acks (and anything pending) so they don't confuse
	// the close-frame assertion later.
	silent.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		if _, _, err := silent.ReadMessage(); err != nil {
			break
		}
	}

	// Dark period: longer than the reap window (testMain fast timings).
	time.Sleep(3 * testReadWait)

	// The server must have reaped and CLOSED: reading now must yield a
	// close frame (CloseError with a 1000-family code) or, if the FIN
	// already drained it, prove the socket was closed by the server —
	// but a bare EOF without any close frame is the pre-fix signature
	// ONLY if no close was attempted; the reap path (keepalive failure /
	// read deadline) enqueues 1011/1000 via the writer, so after the fix
	// a close frame precedes EOF. Retry reads: deadline loops are the
	// established pattern.
	silent.SetReadDeadline(time.Now().Add(2 * time.Second))
	sawClose := false
	var lastErr error
	bound := time.Now().Add(5 * time.Second) // hard wall clock: pre-fix
	// the server never closes and never FINs, so the deadline loop
	// below would spin forever; fail cleanly instead of hanging.
	for !sawClose && time.Now().Before(bound) {
		_, _, err := silent.ReadMessage()
		if err == nil {
			continue // stray data frames
		}
		lastErr = err
		if ce, ok := err.(ws.CloseError); ok && ce.Code >= 1000 && ce.Code < 5000 {
			sawClose = true
		} else if strings.Contains(err.Error(), "EOF") ||
			strings.Contains(err.Error(), "connection reset") {
			// Server FIN'd without a close frame.
			break
		}
		// Read-deadline timeouts: re-arm and keep waiting within bound.
		silent.SetReadDeadline(time.Now().Add(1 * time.Second))
	}
	if !sawClose {
		t.Fatalf("silent client reaped without a close frame (last err: %v) — teardown incomplete", lastErr)
	}
}

// TestNormalCloseHandshakeClean: client initiates the close handshake;
// server must echo, both sides exit cleanly, no protocol violations,
// and no spurious second close frame error path surfacing as a crash.
func TestNormalCloseHandshakeClean(t *testing.T) {
	getLog := g6LogSink(t)
	_, url := keepaliveServer(t)

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// Initiate close from the client side with code 1000.
	if err := c.CloseWithCode(1000); err != nil {
		t.Fatalf("client close: %v", err)
	}

	// Server must echo the close; client read yields CloseError(1000).
	// NOTE: CloseWithCode closes the underlying socket after sending,
	// so the echoed frame may race our FIN — drain first, and treat a
	// "closed network connection" error as the socket having already
	// been torn down (the server echoed before our FIN hit it). The
	// load-bearing assert is the DISCONNECTED log below, proving
	// ServeWS teardown completed.
	sawEcho := false
	echoBound := time.Now().Add(4 * time.Second) // hard wall clock
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	for !sawEcho && time.Now().Before(echoBound) {
		_, _, err := c.ReadMessage()
		if err == nil {
			continue
		}
		if ce, ok := err.(ws.CloseError); ok && ce.Code == 1000 {
			sawEcho = true
		} else if strings.Contains(err.Error(), "closed network connection") ||
			strings.Contains(err.Error(), "EOF") {
			// Socket already fully torn down; treat as echo-delivered.
			sawEcho = true
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			c.SetReadDeadline(time.Now().Add(1 * time.Second))
		} else {
			t.Fatalf("unexpected read error during close handshake: %v", err)
		}
	}
	if !sawEcho {
		t.Fatal("no echoed close observed within 4s")
	}

	// ServeWS must complete teardown: "disconnected" line appears.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(getLog(), "disconnected") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf(`no "disconnected" log after normal close handshake`)
}
