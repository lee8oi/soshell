/* In-package wire tests for the /disconnect F4 registry fix (auditor
 * finding F4): the resolved room must be removed from the token's
 * stored room set on EVERY /disconnect, member or not (task 065 —
 * the old unconditional TouchRoom(token, "") clear, now at room
 * granularity; the set empties only as its last room leaves). The
 * non-member state — session believes it is in a room (rooms set
 * holds it) but hub membership is gone (hub-side reap) — is not
 * constructible through the public lobby API (the chat command
 * table is unreachable from the lobby), so these tests build the
 * session state directly and drive the dispatcher over a real
 * websocket, asserting both the outbound frames and the registry.
 */
package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// orphanServer starts a raw upgrade server that, per connection,
// builds a session the test controls (no ServeWS dispatch loop). The
// builder callback wires identity/token/room state. The session is
// delivered on the returned channel AFTER the test dials (the
// handshake handler runs on dial), avoiding an ordering deadlock.
func orphanServer(t *testing.T, build func(sess *Session, store *UserStore)) (*Server, string, <-chan *Session) {
	t.Helper()
	store, err := OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &Server{Hub: NewHub(), Store: store}

	sessCh := make(chan *Session, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		sess := NewSession(conn, NewGuest())
		build(sess, store)
		go sess.writer()
		sessCh <- sess
	}))
	t.Cleanup(ts.Close)
	return srv, "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws", sessCh
}

// expectType reads frames until one of the wanted type arrives (or a
// short deadline expires).
func expectType(t *testing.T, c *ws.Conn, want string) Outbound {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 32; i++ {
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("expectType %s: %v", want, err)
		}
		var out Outbound
		if json.Unmarshal(data, &out) == nil && out.Type == want {
			return out
		}
	}
	t.Fatalf("no %s frame within 32 messages", want)
	return Outbound{}
}

// TestOrphanDisconnectClearsLastRoom: session believes it is in a
// room (rooms list holds it) but hub membership is gone (what a
// hub-side reap dissolves); /disconnect errors "Not connected to a
// room." AND removes the resolved room from the token's stored set,
// so a later resume lands in the lobby.
func TestOrphanDisconnectClearsLastRoom(t *testing.T) {
	var tok string
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {
		var err error
		tok, err = store.Tokens.Mint("ghost", false, []string{"general"})
		if err != nil {
			t.Errorf("mint: %v", err)
		}
		sess.setResumeToken(tok)
		sess.SetRoom("general") // belief survives; membership does not
	})

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/disconnect", "")

	// 072: orphan /disconnect is error-only — scan the whole stream
	// up to the error; a left frame anywhere is a failure.
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var out Outbound
	found := false
	for i := 0; i < 32 && !found; i++ {
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read orphan stream: %v", err)
		}
		var m Outbound
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.Type == MsgLeft {
			t.Fatal("orphan /disconnect emitted a left frame")
		}
		if m.Type == MsgError {
			out = m
			found = true
		}
	}
	if !found {
		t.Fatal("no error frame from orphan /disconnect")
	}
	if !strings.Contains(out.Data["Text"], "Not connected") {
		t.Fatalf("orphan disconnect error = %v", out.Data)
	}
	if e, ok := srv.Store.Tokens.Verify(tok); !ok || len(e.Rooms) != 0 {
		t.Fatalf("stored rooms survived orphan /disconnect: %+v ok=%v", e, ok)
	}
}

// TestDoubleDisconnectClearsReseededLastRoom: first /disconnect takes
// the member path (broadcasts typed `left`, removes the room from the
// stored set); a re-seed of the stored room (any interim write) must
// NOT survive a second /disconnect — the non-member path removes too.
func TestDoubleDisconnectClearsReseededLastRoom(t *testing.T) {
	var tok string
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {
		var err error
		tok, err = store.Tokens.Mint("ghost", false, nil)
		if err != nil {
			t.Errorf("mint: %v", err)
		}
		sess.setResumeToken(tok)
		sess.SetRoom("general")
	})

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)

	// Member first call: membership is real.
	srv.Hub.Join("general", sess)
	ctx.Dispatch("/disconnect", "")
	sawLeft := false
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 16 && !sawLeft; i++ {
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read member path: %v", err)
		}
		var out Outbound
		if json.Unmarshal(data, &out) == nil &&
			out.Type == MsgLeft && out.Data["Room"] == "general" {
			sawLeft = true
		}
	}
	if !sawLeft {
		t.Fatal("missing typed left frame on member path")
	}
	if e, ok := srv.Store.Tokens.Verify(tok); !ok || len(e.Rooms) != 0 {
		t.Fatalf("member /disconnect left stored rooms: %+v ok=%v", e, ok)
	}

	// Re-seed: token points at the room again while the session is a
	// non-member (rooms list is empty after Leave — set belief to
	// exercise the chat table, as a half-reaped session would present).
	srv.Store.Tokens.AddRoom(tok, "general")
	sess.SetRoom("general") // belief only; hub membership is gone
	ctx.Dispatch("/disconnect", "")
	out := expectType(t, c, MsgError)
	if !strings.Contains(out.Data["Text"], "Not connected") {
		t.Fatalf("second disconnect error = %v", out.Data)
	}
	if e, ok := srv.Store.Tokens.Verify(tok); !ok || len(e.Rooms) != 0 {
		t.Fatalf("re-seeded rooms survived second /disconnect: %+v ok=%v", e, ok)
	}
}
