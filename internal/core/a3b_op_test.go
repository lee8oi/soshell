/* Tests for the op half of sweep A3 (owner ruling 21 Dec): ops are
 * PEERS — an op may not kick or ban another op holding the same
 * room's op record; only the founder or a global admin may act on an
 * op (106's founder guard ran first; this is the second refusal in
 * the chain). Mirrors a3_founder_test.go: the live-member target, the
 * offline known-account /ban path, the founder/GA exceptions, the
 * guard-order pin (founder copy wins on a founder target), and the
 * roleless-room no-op (covered by 106's TestFounderlessRoomUnprotected
 * — no op record there either).
 */
package core

import (
	"testing"
	"time"
)

// TestOpCannotKickOrBanPeerOp: a plain op holds the op-or-better
// caller gate but is refused both actions on a fellow op target —
// alert default (Sev absent), no ejection, no ban record. The founder
// guard runs FIRST: on a founder target who also holds op, the founder
// copy wins (order pin — the new guard must not shadow 106's).
func TestOpCannotKickOrBanPeerOp(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	cC, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "carol", "10.0.0.3")
	defer cC.Close()
	for _, acct := range []string{"alice", "bob", "carol"} {
		if !srv.Store.AddOp("alpha", acct) {
			t.Fatalf("AddOp(%s) = false", acct)
		}
	}

	// ORDER PIN: founder guard first — bob on the founder target
	// (who ALSO holds op) gets 106's refusal, never the new copy.
	ctxB.Dispatch("/kick alice", "alpha")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "The founder cannot be kicked." {
		t.Fatalf("order-pin /kick = %q, want the founder refusal", out.Data["Text"])
	}
	ctxB.Dispatch("/ban alice", "alpha")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "The founder cannot be banned." {
		t.Fatalf("order-pin /ban = %q, want the founder refusal", out.Data["Text"])
	}

	// The new guard: a peer op may kick or ban no fellow op.
	ctxB.Dispatch("/kick carol", "alpha")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "The op cannot be kicked." {
		t.Fatalf("/kick peer-op refusal = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", sev)
	}
	ctxB.Dispatch("/ban carol", "alpha")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "The op cannot be banned." {
		t.Fatalf("/ban peer-op refusal = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", sev)
	}

	// No side effects: nobody ejected, no ban record.
	if got := srv.Hub.RoomCount("alpha"); got != 3 {
		t.Fatalf("room count = %d, want 3 (no op ejected)", got)
	}
	if b := srv.Store.Ban("alpha"); len(b.Names) != 0 || len(b.IPs) != 0 {
		t.Fatalf("refused /ban wrote a record: %+v", b)
	}
}

// TestOfflineOpBanRefused: the op has LEFT the room (the durable op
// record outlives membership) — the offline known-account /ban path
// must hit the same guard, not slip through the HasAccount branch.
func TestOfflineOpBanRefused(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	if err := srv.Store.Register("carol", "hunter2-pass", "carol@example.com"); err != nil {
		t.Fatalf("register: %v", err)
	}

	cA, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}
	if !srv.Store.AddOp("alpha", "carol") {
		t.Fatal("AddOp(carol) = false")
	}

	// Carol joins as an op, then leaves: membership gone, the
	// durable record stays.
	cC, _, ctxC := dialJoin(t, url, sessCh, srv, "alpha", "carol", "10.0.0.3")
	ctxC.Dispatch("/part", "alpha")
	expectType(t, cC, MsgLeft)
	cC.Close()
	time.Sleep(200 * time.Millisecond)
	if !srv.Store.IsOp("alpha", "carol") {
		t.Fatal("op record lost on leave")
	}

	ctxB.Dispatch("/ban carol", "alpha")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "The op cannot be banned." {
		t.Fatalf("offline op ban refusal = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", sev)
	}
	if b := srv.Store.Ban("alpha"); len(b.Names) != 0 || len(b.IPs) != 0 {
		t.Fatalf("offline op ban wrote a record: %+v", b)
	}
}

// TestFounderAndGACanKickAndBanOp: the exceptions — the founder may
// kick and durably ban an op (live kick, then the offline account
// path after the kick), and a global admin may kick one (mirrors
// 106's GA exception exactly).
func TestFounderAndGACanKickAndBanOp(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	if err := srv.Store.Register("carol", "hunter2-pass", "carol@example.com"); err != nil {
		t.Fatalf("register: %v", err)
	}

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	cC, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "carol", "10.0.0.3")
	defer cC.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}
	if !srv.Store.AddOp("alpha", "carol") {
		t.Fatal("AddOp(carol) = false")
	}

	// Founder exception: kick the peer op.
	ctxA.Dispatch("/kick carol", "alpha")
	out := expectType(t, cC, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "kicked by alice" {
		t.Fatalf("founder kick left = %v", out.Data)
	}
	expectType(t, cC, MsgMessage) // polite Status line

	// Founder exception on the OFFLINE account path: carol is out
	// of the room now; the durable ban still lands.
	ctxA.Dispatch("/ban carol", "alpha")
	b := srv.Store.Ban("alpha")
	if !containsFold(b.Names, "carol") {
		t.Fatalf("founder ban record = %+v, want carol", b)
	}

	// GA exception: root (never joins alpha) kicks the remaining op.
	cG, sG := dialOrphan(t, url, sessCh)
	defer cG.Close()
	sG.setUser(authedUser("root"))
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	ctxG.GlobalAdmins = map[string]bool{"root": true}

	ctxG.Dispatch("/kick bob", "alpha")
	out = expectType(t, cB, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "kicked by root" {
		t.Fatalf("GA kick left = %v", out.Data)
	}
	expectType(t, cB, MsgMessage) // polite Status line
	if got := srv.Hub.RoomCount("alpha"); got != 1 {
		t.Fatalf("room count after GA kick = %d, want 1 (founder alice remains)", got)
	}
}
