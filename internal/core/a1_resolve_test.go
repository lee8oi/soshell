/* Tests for security sweep A1 (target resolution, EXPLOITABLE
 * before this change): MemberByAny must prefer an exact account-
 * login match — a guest display can never shadow an authenticated
 * login — and must refuse (never arbitrarily pick) an ambiguous
 * display-name match. Single unambiguous display matches behave
 * exactly as before. Covers /kick, /deop, /ban and /op call sites
 * plus the /deop absent-op record path.
 */
package core

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// expectNoLeft reads frames until the quiet deadline and fails if a
// left frame arrives — other traffic (joiners receive their own
// userjoin; departure notices) is tolerated.
func expectNoLeft(t *testing.T, c *ws.Conn, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		c.SetReadDeadline(deadline)
		_, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		var o Outbound
		if json.Unmarshal(data, &o) == nil && o.Type == MsgLeft {
			t.Fatalf("unexpected left frame: %v", o.Data)
		}
	}
}

// dialNamed opens a session with an explicit identity (login != ""
// authenticates; display may differ from the login) and joins room.
func dialNamed(t *testing.T, url string, sessCh <-chan *Session,
	srv *Server, room, display, login, ip string) (*ws.Conn, *Session, *Ctx) {
	t.Helper()
	conn, sess := dialOrphan(t, url, sessCh)
	sess.setUser(&User{Name: display, auth: login != "", login: login})
	if ip != "" {
		sess.remoteIP = ip
	}
	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/join "+room, "")
	expectType(t, conn, MsgJoined)
	return conn, sess, ctx
}

// TestResolveLoginBeatsGuestDisplay: the A1 exploit shape — a guest
// squats the display "bob" while the ACCOUNT bob (display robert)
// is in the room. /kick bob must resolve the LOGIN (robert ejected)
// and never the guest shadow; the guest sees the departure but no
// left frame of its own.
func TestResolveLoginBeatsGuestDisplay(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cR, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "robert", "bob", "10.0.0.2")
	defer cR.Close()
	cG, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "bob", "", "10.0.0.3")
	defer cG.Close()

	ctxA.Dispatch("/kick bob", "alpha")

	// The account's session is the one removed: left + polite line,
	// then nothing.
	out := expectType(t, cR, MsgLeft)
	if out.Data["Room"] != "alpha" {
		t.Fatalf("kick left = %v", out.Data)
	}
	expectType(t, cR, MsgMessage)
	expectSilence(t, cR, 200*time.Millisecond)

	// The guest shadow is untouched: userleave for robert arrives,
	// no left of its own.
	expectType(t, cG, MsgUserLeave)
	expectType(t, cG, MsgMessage)
	expectSilence(t, cG, 200*time.Millisecond)

	if got := srv.Hub.RoomCount("alpha"); got != 2 {
		t.Fatalf("room count = %d, want 2 (alice + guest shadow)", got)
	}
	names := srv.Hub.RoomMembers("alpha")
	for _, n := range names {
		if n == "robert" {
			t.Fatalf("login match not ejected: %v", names)
		}
	}
}

// TestResolveAmbiguousDisplayRefused: two members share a display
// and no login matches — /kick, /deop and /ban must all refuse with
// the ambiguity error instead of picking one; no ejection, no ban
// record written.
func TestResolveAmbiguousDisplayRefused(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cG1, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "dup", "", "10.0.0.2")
	defer cG1.Close()
	cG2, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "dup", "", "10.0.0.3")
	defer cG2.Close()

	const refusal = "Ambiguous name. Use the account name."

	ctxA.Dispatch("/kick dup", "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != refusal {
		t.Fatalf("/kick refusal = %q", out.Data["Text"])
	}
	ctxA.Dispatch("/deop dup", "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != refusal {
		t.Fatalf("/deop refusal = %q", out.Data["Text"])
	}
	ctxA.Dispatch("/ban dup", "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != refusal {
		t.Fatalf("/ban refusal = %q", out.Data["Text"])
	}

	// Nobody was ejected and no record was written.
	if got := srv.Hub.RoomCount("alpha"); got != 3 {
		t.Fatalf("room count = %d, want 3 (all refused)", got)
	}
	expectNoLeft(t, cG1, 300*time.Millisecond)
	expectNoLeft(t, cG2, 300*time.Millisecond)
	if b := srv.Store.Ban("alpha"); len(b.Names) != 0 || len(b.IPs) != 0 {
		t.Fatalf("refused /ban still wrote a record: %+v", b)
	}
}

// TestOpAmbiguousDisplayRefused (implementation audit F6): /op shares
// MemberByAny with /kick//ban//deop — pinned there, but the /op call
// site lacked its own refusal test. Two guests squat one display,
// no account matches: the founder's /op must refuse with the
// ambiguity error, write no op record, and eject nobody.
func TestOpAmbiguousDisplayRefused(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cG1, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "dup", "", "10.0.0.2")
	defer cG1.Close()
	cG2, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "dup", "", "10.0.0.3")
	defer cG2.Close()

	ctxA.Dispatch("/op dup", "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != "Ambiguous name. Use the account name." {
		t.Fatalf("/op refusal = %q", out.Data["Text"])
	}

	// No op record was written and nobody was ejected.
	if ops := srv.Store.OpList("alpha"); len(ops) != 0 {
		t.Fatalf("refused /op wrote an op record: %v", ops)
	}
	if got := srv.Hub.RoomCount("alpha"); got != 3 {
		t.Fatalf("room count = %d, want 3 (all still present)", got)
	}
	expectNoLeft(t, cG1, 300*time.Millisecond)
	expectNoLeft(t, cG2, 300*time.Millisecond)
}

// TestResolveSingleDisplayUnchanged: a lone display match resolves
// exactly as before A1 (byte-identical behavior for the common
// case).
func TestResolveSingleDisplayUnchanged(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cS, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "solo", "", "10.0.0.2")
	defer cS.Close()

	ctxA.Dispatch("/kick solo", "alpha")
	out := expectType(t, cS, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "kicked by alice" {
		t.Fatalf("single-display kick left = %v", out.Data)
	}
	expectType(t, cS, MsgMessage)
	if got := srv.Hub.RoomCount("alpha"); got != 1 {
		t.Fatalf("room count = %d, want 1", got)
	}
}

// TestDeopAbsentOpWithDisplayNoise: the /deop absent-op path (op
// record keyed by account name, target not in the room) must keep
// working even when two live members squat that display — the
// account-keyed record resolves; live-member ambiguity never
// preempts it.
func TestDeopAbsentOpWithDisplayNoise(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cG1, _, _ := dialNamed(t, url, sessCh, srv, "alpha", "carol", "", "10.0.0.2")
	defer cG1.Close()
	_, _, _ = dialNamed(t, url, sessCh, srv, "alpha", "carol", "", "10.0.0.3")

	if !srv.Store.AddOp("alpha", "carol") {
		t.Fatal("AddOp(carol) = false")
	}

	ctxA.Dispatch("/deop carol", "alpha")
	out := expectType(t, cA, MsgInfo)
	if out.Data["Text"] != "carol is no longer an op." {
		t.Fatalf("absent-op deop = %v", out.Data)
	}
	if srv.Store.IsOp("alpha", "carol") {
		t.Fatal("op record survived the deop")
	}
}
