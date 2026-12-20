package core

import (
	"strings"
	"testing"
)

// Tests for task 095 (design/channel-ops §8 task 4 + owner ruling
// 19 Dec): the /who role rider — "@" marks the founder's account,
// "+" marks ops, everyone else stays bare. Prefixes key to STORE
// records via the login name (never isOpOrBetter/isGlobalAdmin): a
// global admin with no room record lists plain; a renamed op keeps
// its "+" because the role follows the login, not the display.

// TestWhoRolePrefixes: founder @, op +, plain authed and guest
// members bare, GA-without-record plain — exact member line, sorted
// by display name (IRC order; the prefix never reorders).
func TestWhoRolePrefixes(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	cC, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "carol", "10.0.0.3")
	defer cC.Close()
	cG, sG, _ := dialJoin(t, url, sessCh, srv, "alpha", "", "10.0.0.4")
	defer cG.Close()
	cR, _, ctxR := dialJoin(t, url, sessCh, srv, "alpha", "root", "10.0.0.5")
	defer cR.Close()
	ctxR.GlobalAdmins = map[string]bool{"root": true}

	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}

	ctxA.Dispatch("/who", "alpha")
	out := expectType(t, cA, MsgInfo)
	guest := sG.Name()
	// Byte order: "Guest-..." (G) sorts before every lowercase
	// account name; alice < bob < carol < root.
	want := guest + ", @alice, +bob, carol, root"
	if got := out.Data["In room"]; got != want {
		t.Fatalf("In room = %q, want %q", got, want)
	}
	// The GA holds no room record: plain, powers invisible until
	// exercised (owner ruling 19 Dec).
	in := out.Data["In room"]
	if strings.Contains(in, "@root") || strings.Contains(in, "+root") {
		t.Fatalf("GA without a record must list plain: %q", in)
	}
	if !strings.Contains(out.Data["Room"], "alpha") {
		t.Fatalf("tagged /who lost the Room key: %v", out.Data)
	}
}

// TestWhoPrefixSurvivesNick: /nick changes the display only — the
// op's "+" rides the login, so a renamed op shows "+alias".
func TestWhoPrefixSurvivesNick(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, sB, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}

	ctxB.Dispatch("/nick robert", "alpha")
	expectType(t, cB, MsgStatus)
	if sB.Name() != "robert" || sB.LoginName() != "bob" {
		t.Fatalf("after /nick: name=%q login=%q", sB.Name(), sB.LoginName())
	}

	ctxA.Dispatch("/who", "alpha")
	out := expectType(t, cA, MsgInfo)
	in := out.Data["In room"]
	if !strings.Contains(in, "+robert") {
		t.Fatalf("renamed op lost the prefix: %q", in)
	}
	if strings.Contains(in, "+bob") {
		t.Fatalf("stale display leaked into /who: %q", in)
	}
}

// TestWhoRolelessPlain: a room with no role records lists bare
// names — byte-identical to pre-rider output (no @ or + anywhere).
func TestWhoRolelessPlain(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cG, _, ctxG := dialJoin(t, url, sessCh, srv, "beta", "", "10.0.0.1")
	defer cG.Close()
	_, _, _ = dialJoin(t, url, sessCh, srv, "beta", "", "10.0.0.2")
	_, _, _ = dialJoin(t, url, sessCh, srv, "beta", "", "10.0.0.3")

	ctxG.Dispatch("/who", "beta")
	out := expectType(t, cG, MsgInfo)
	in := out.Data["In room"]
	if strings.Contains(in, "@") || strings.Contains(in, "+") {
		t.Fatalf("roleless room must stay bare: %q", in)
	}
	// All three members present (bare, comma-joined).
	if n := strings.Count(in, ","); n != 2 {
		t.Fatalf("member line %q: %d separators, want 2", in, n)
	}
}
