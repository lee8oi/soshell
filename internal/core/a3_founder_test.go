/* Tests for security sweep A3 (founder target protection): /kick and
 * /ban gate only the CALLER's rank — an op could kick and durably
 * ban the room founder (name + IP), contradicting /deop's founder
 * guard. Refusal mirrors /deop: founder target refused unless the
 * caller is a global admin (the supersession exception). Covers the
 * live-member target, the offline known-account /ban path, the GA
 * exception, and the founderless-room no-op.
 */
package core

import (
	"testing"
	"time"
)

// TestOpCannotKickOrBanFounder: a plain op holds the op-or-better
// caller gate but is refused both actions on the founder target —
// alert default (Sev absent), no ejection, no ban record.
func TestOpCannotKickOrBanFounder(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}

	ctxB.Dispatch("/kick alice", "alpha")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "The founder cannot be kicked." {
		t.Fatalf("/kick founder refusal = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", sev)
	}

	ctxB.Dispatch("/ban alice", "alpha")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "The founder cannot be banned." {
		t.Fatalf("/ban founder refusal = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", sev)
	}

	if got := srv.Hub.RoomCount("alpha"); got != 2 {
		t.Fatalf("room count = %d, want 2 (founder not ejected)", got)
	}
	if b := srv.Store.Ban("alpha"); len(b.Names) != 0 || len(b.IPs) != 0 {
		t.Fatalf("refused /ban wrote a record: %+v", b)
	}
}

// TestOfflineFounderBanRefused: the founder has LEFT the room (the
// durable record outlives membership) — the offline known-account
// /ban path must hit the same guard, not slip through the
// HasAccount branch.
func TestOfflineFounderBanRefused(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	if err := srv.Store.Register("alice", "hunter2-pass", "alice@example.com"); err != nil {
		t.Fatalf("register: %v", err)
	}

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}
	// Founder leaves: membership gone, durable record stays.
	ctxA.Dispatch("/part", "alpha")
	expectType(t, cA, MsgLeft)
	cA.Close()
	time.Sleep(200 * time.Millisecond)
	if srv.Store.Founder("alpha") != "alice" {
		t.Fatalf("founder record lost on leave: %q", srv.Store.Founder("alpha"))
	}

	ctxB.Dispatch("/ban alice", "alpha")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "The founder cannot be banned." {
		t.Fatalf("offline founder ban refusal = %q", out.Data["Text"])
	}
	if b := srv.Store.Ban("alpha"); len(b.Names) != 0 || len(b.IPs) != 0 {
		t.Fatalf("offline founder ban wrote a record: %+v", b)
	}
}

// TestGlobalAdminCanKickAndBanFounder: the GA supersession
// exception (mirrors /deop) — a global admin may kick and durably
// ban the founder, including the offline account path after the
// kick.
func TestGlobalAdminCanKickAndBanFounder(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	if err := srv.Store.Register("alice", "hunter2-pass", "alice@example.com"); err != nil {
		t.Fatalf("register: %v", err)
	}

	cA, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()

	// The operator: authed as root, config set, never joins alpha.
	cG, sG := dialOrphan(t, url, sessCh)
	defer cG.Close()
	sG.setUser(authedUser("root"))
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	ctxG.GlobalAdmins = map[string]bool{"root": true}

	ctxG.Dispatch("/kick alice", "alpha")
	out := expectType(t, cA, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "kicked by root" {
		t.Fatalf("GA kick left = %v", out.Data)
	}
	expectType(t, cA, MsgMessage) // polite Status line
	if got := srv.Hub.RoomCount("alpha"); got != 0 {
		t.Fatalf("room count after GA kick = %d, want 0", got)
	}

	// Founder is now offline in-room terms: the account path.
	ctxG.Dispatch("/ban alice", "alpha")
	b := srv.Store.Ban("alpha")
	if !containsFold(b.Names, "alice") {
		t.Fatalf("GA ban record = %+v, want alice", b)
	}
}

// TestFounderlessRoomUnprotected: an empty founder record never
// matches — an op in a roleless room kicks normally.
func TestFounderlessRoomUnprotected(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// Guest creates beta: roleless (no founder record).
	cG0, _, _ := dialJoin(t, url, sessCh, srv, "beta", "", "10.0.0.1")
	defer cG0.Close()
	if srv.Store.Founder("beta") != "" {
		t.Fatalf("guest create set a founder: %q", srv.Store.Founder("beta"))
	}
	// An op without a founder (GA/store-level grant shape).
	if !srv.Store.AddOp("beta", "mallory") {
		t.Fatal("AddOp(mallory) = false")
	}
	cM, _, ctxM := dialJoin(t, url, sessCh, srv, "beta", "mallory", "10.0.0.2")
	defer cM.Close()
	cV, sV, _ := dialJoin(t, url, sessCh, srv, "beta", "", "10.0.0.3")
	defer cV.Close()

	ctxM.Dispatch("/kick "+sV.Name(), "beta")
	out := expectType(t, cV, MsgLeft)
	if out.Data["Room"] != "beta" {
		t.Fatalf("founderless kick left = %v", out.Data)
	}
	if got := srv.Hub.RoomCount("beta"); got != 2 {
		t.Fatalf("room count = %d, want 2", got)
	}
}
