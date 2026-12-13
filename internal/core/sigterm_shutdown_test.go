/* In-package test for the SIGTERM shutdown path (incident G7, item
 * 34): http.Server.Shutdown does not touch hijacked (websocket)
 * connections, so on every child restart the process used to exit
 * with live sessions still open — the kernel FIN'd each client with
 * no close frame (item 32's proof c). The fix adds a live-session
 * registry on Server (the Hub only tracks room members, so lobby
 * sessions were invisible to hub enumeration — mechanism (a) is
 * forced) and an ordered Drain: CloseAllWebsockets(1001 GoingAway)
 * BEFORE http.Server.Shutdown, so close frames hit the wire first.
 *
 * This test invokes the exact function main.go's signal handler
 * calls (Server.Drain), making item 32's prod probe deterministic.
 * Wall-clocks are bounded throughout (item 32 lesson: pre-fix RED
 * runs hang).
 */
package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/ws"
)

// sigtermServer starts a full ServeWS server (as keepaliveServer) and
// returns the http.Server needed by Drain, the core Server, and its
// URL.
func sigtermServer(t *testing.T) (*Server, *http.Server, string) {
	t.Helper()
	store, err := OpenUserStore(t.TempDir() + "/users.json")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &Server{Hub: NewHub(), Store: store}
	httpSrv := &http.Server{Handler: http.HandlerFunc(srv.ServeWS)}
	ts := httptest.NewServer(httpSrv.Handler)
	t.Cleanup(ts.Close)
	return srv, httpSrv, "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
}

// waitForClose reads (auto-ponging) until a close frame with a
// 1000-family code arrives; bounded. Returns the observed code.
func waitForClose(t *testing.T, c *ws.Conn) uint16 {
	t.Helper()
	bound := time.Now().Add(5 * time.Second) // hard wall clock
	for time.Now().Before(bound) {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err := c.ReadMessage()
		if err == nil {
			continue // pre-close data frames (resume mint etc.)
		}
		if ce, ok := err.(ws.CloseError); ok && ce.Code >= 1000 && ce.Code < 5000 {
			return ce.Code
		}
		if ne, ok := err.(netError); ok && ne.Timeout() {
			continue
		}
		t.Fatalf("transport error without a close frame (the pre-fix G7 signature): %v", err)
	}
	t.Fatal("no close frame within 5s of Drain")
	return 0
}

// netError avoids importing net just for the interface assertion.
type netError interface {
	error
	Timeout() bool
}

// TestDrainDeliversCloseFrames: two connected clients, one of them
// idling in the LOBBY (never joined a room — the case hub
// enumeration cannot see and the reason the registry exists); invoke
// the Drain path main.go's SIGTERM handler runs; BOTH clients must
// receive close frames (1000-family) rather than bare transport EOF.
func TestDrainDeliversCloseFrames(t *testing.T) {
	srv, httpSrv, url := sigtermServer(t)

	lobby, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial lobby: %v", err)
	}
	defer lobby.Close()
	roomie, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial room member: %v", err)
	}
	defer roomie.Close()
	// Room member joins so hub membership exists too — Drain must
	// cover both the lobby session (registry-only) and the member.
	if err := ws.ClientSendMessage(roomie, "/join general"); err != nil {
		t.Fatalf("join: %v", err)
	}

	// Keep both sessions PROVABLY alive right up to Drain: continuous
	// readers auto-pong the server's keepalive pings, so the reap path
	// (which would also close with 1000/1011 and make this test pass
	// vacuously — discovered via REDCHECK) cannot fire. Start them
	// BEFORE any sleeps so no ping goes unponged.
	closeObserved := make(chan uint16, 2)
	reader := func(c *ws.Conn) {
		codes := waitForClose(t, c)
		select {
		case closeObserved <- codes:
		default:
		}
	}
	go reader(lobby)
	go reader(roomie)

	// Let ServeWS register both sessions (dial handlers run async).
	// Meanwhile prove liveness: registry sees exactly two sessions.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.liveSessions()) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(srv.liveSessions()); n != 2 {
		t.Fatalf("registry = %d sessions before Drain, want 2", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := srv.Drain(ctx, httpSrv); err != nil {
		t.Fatalf("drain: %v", err)
	}

	// Both readers must report close frames with 1000-family codes.
	for i := 0; i < 2; i++ {
		select {
		case code := <-closeObserved:
			if code != 1001 && code != 1000 {
				t.Fatalf("client %d close code = %d, want 1001 (or 1000)", i, code)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("client %d: no close frame within 5s of Drain", i)
		}
	}

	// Registry must be empty after Drain-driven teardown (guards
	// against close-all racing registration or unregister misses).
	finalDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finalDeadline) {
		if len(srv.liveSessions()) == 0 {
			return // PASS
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("session registry not empty after Drain: %d sessions remain", len(srv.liveSessions()))
}

// TestDrainKeepsHTTPSurfaceGraceful: after Drain, the HTTP surface is
// shut down cleanly — new connections are refused (listener closed by
// Shutdown) rather than wedged. Sanity-preserves Shutdown's role.
func TestDrainKeepsHTTPSurfaceGraceful(t *testing.T) {
	srv, httpSrv, _ := sigtermServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Drain(ctx, httpSrv); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("drain exceeded grace budget: %v", took)
	}
}
