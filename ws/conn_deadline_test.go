/* Regression tests for the sticky write-deadline poisoning bug
 * (incident G5): control-frame writes (ping, auto-pong, close) went
 * through a bare conn.Write with no deadline of their own, so after
 * an idle gap they inherited the data path's already-expired write
 * deadline and failed instantly with i/o timeout — killing
 * idle-but-healthy sessions at the first keepalive tick and turning
 * teardown closes into codeless FINs.
 *
 * The bug is only observable once the data path's deadline has
 * actually EXPIRED; with the production 8s writer deadline and fast
 * test timings the core-level idle-survival test passes vacuously
 * pre-fix, so the load-bearing reproduction lives here at the ws
 * layer with an expired deadline.
 */
package ws

import (
	"bufio"
	"net"
	"testing"
	"time"
)

// pipePair builds a server-mode and a client-mode Conn over net.Pipe.
func pipePair(t *testing.T) (server, client *Conn) {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	server = newConn(c1, bufio.NewReader(c1), defaultMaxMessage, defaultMaxMessage)
	client = newConn(c2, bufio.NewReader(c2), defaultMaxMessage, defaultMaxMessage)
	client.client = true
	return server, client
}

// startReader consumes frames on c continuously (auto-ponging inside
// ReadMessage) until the connection dies; it reports the first error.
func startReader(c *Conn) <-chan error {
	errc := make(chan error, 1)
	go func() {
		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				errc <- err
				return
			}
		}
	}()
	return errc
}

// TestPingSurvivesExpiredWriteDeadline: the exact G5 kill — the data
// path's deadline has expired (idle gap), and the next keepalive Ping
// must still succeed. Pre-fix this fails instantly with i/o timeout.
func TestPingSurvivesExpiredWriteDeadline(t *testing.T) {
	server, client := pipePair(t)
	clientErr := startReader(client)

	// Data-path style deadline: far enough out for one data write,
	// then let it expire and sit idle (the idle gap that poisoned the
	// deadline pre-fix).
	if err := server.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if err := server.WriteMessage(TextMessage, []byte("data")); err != nil {
		t.Fatalf("data write: %v", err)
	}
	time.Sleep(250 * time.Millisecond) // deadline now expired

	// The control write must carry its own fresh deadline.
	done := make(chan error, 1)
	go func() { done <- server.Ping() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ping after expired data deadline: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ping blocked for 2s")
	}

	// Connection still healthy end to end: the client reader saw no
	// error.
	select {
	case err := <-clientErr:
		t.Fatalf("client reader died during idle gap: %v", err)
	default:
	}
}

// TestAutoPongSurvivesExpiredWriteDeadline: the auto-pong written
// inside ReadMessage takes the same bare path; it must also survive
// the poisoned deadline (this is what a ponging idle client needs to
// stay reaped-proof).
func TestAutoPongSurvivesExpiredWriteDeadline(t *testing.T) {
	server, client := pipePair(t)
	serverErr := startReader(server)

	if err := server.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	time.Sleep(250 * time.Millisecond) // expired, idle

	// Client pings; the server's ReadMessage loop must auto-pong
	// successfully despite the server's expired deadline.
	if err := client.Ping(); err != nil {
		t.Fatalf("client ping: %v", err)
	}
	select {
	case err := <-serverErr:
		t.Fatalf("server reader died on ping (auto-pong write failed?): %v", err)
	case <-time.After(2 * time.Second):
		// reader still alive: the pong write succeeded
	}
}

// TestCloseFrameSurvivesExpiredWriteDeadline: the teardown close
// frame must go out under the poisoned deadline too — this is the
// codeless-FIN half of the incident.
func TestCloseFrameSurvivesExpiredWriteDeadline(t *testing.T) {
	server, client := pipePair(t)
	// net.Pipe is synchronous: someone must be reading for writes to
	// complete. A concurrent reader plays the peer.
	gotClose := make(chan error, 1)
	go func() {
		for {
			_, _, err := client.ReadMessage()
			if err != nil {
				gotClose <- err
				return
			}
		}
	}()

	if err := server.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	time.Sleep(250 * time.Millisecond) // expired, idle

	if err := server.CloseWithCode(1000); err != nil {
		t.Fatalf("CloseWithCode after expired data deadline: %v", err)
	}

	// The peer must actually SEE a close frame with the code (not a
	// bare FIN).
	select {
	case err := <-gotClose:
		if ce, ok := err.(CloseError); ok && ce.Code == 1000 {
			return // codeless-FIN half of the incident disproved
		}
		t.Fatalf("peer read: %v (no close frame?)", err)
	case <-time.After(2 * time.Second):
		t.Fatal("peer never observed the close frame")
	}
}

// TestDataWriteDeadlineSemanticsUnchanged: a control write must not
// clobber a LIVE data deadline — after a ping, a data write written
// under a caller-set deadline still fails when that deadline passes.
// Guards the restore half of the fix (over-broad clearing would let
// stalled data writes hang).
func TestDataWriteDeadlineSemanticsUnchanged(t *testing.T) {
	server, client := pipePair(t)
	clientErr := startReader(client)

	// Short live deadline, then a control write in between.
	if err := server.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if err := server.Ping(); err != nil {
		t.Fatalf("ping under live deadline: %v", err)
	}
	// Deadline (set before the ping) expires...
	time.Sleep(250 * time.Millisecond)
	// ...and a data write must now FAIL: the ping must not have pushed
	// the data deadline out.
	if err := server.WriteMessage(TextMessage, []byte("late")); err == nil {
		t.Fatal("data write succeeded despite expired deadline; ping mutated the data-path deadline")
	}

	select {
	case err := <-clientErr:
		t.Fatalf("client reader died: %v", err)
	default:
	}
}
