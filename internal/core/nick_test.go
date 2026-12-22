package core

import (
	"strings"
	"testing"
	"time"
)

// Tests for task 088 (design/feature-gaps §FG-E + owner ruling 19
// Dec): /nick with ValidName validation, the Guest- reservation,
// account-name guards, the "X is now known as Y" room lines, the
// identity-status frame (mention anchor), and the resume-entry name
// update. Names are cosmetic — these tests assert no auth behavior.

// TestNickValidation: usage, invalid shapes, and the reserved prefix
// (case-insensitive) each produce their own refusal.
func TestNickValidation(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, sess := dialOrphan(t, url, sessCh)
	defer func() { c.Close(); sess.Close(1000) }()
	ctx := NewCtx(sess, srv.Hub, srv.Store)

	ctx.Dispatch("/nick", "")
	if out := expectType(t, c, MsgInfo); out.Data["Usage"] != "/nick <name>" {
		t.Fatalf("bare /nick = %v", out.Data)
	}
	ctx.Dispatch("/nick x", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "Invalid name." {
		t.Fatalf("too-short error = %q", out.Data["Text"])
	}
	ctx.Dispatch("/nick a-b", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "Invalid name." {
		t.Fatalf("hyphen error = %q", out.Data["Text"])
	}
	ctx.Dispatch("/nick Guest-abc", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "The Guest- prefix is reserved." {
		t.Fatalf("Guest- error = %q", out.Data["Text"])
	}
	ctx.Dispatch("/nick guest-abc", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "The Guest- prefix is reserved." {
		t.Fatalf("lowercase guest- error = %q", out.Data["Text"])
	}
}

// TestNickAccountGuards: account-held names are refused for guests
// (case-insensitive, mirroring Register's key), the caller's own
// account name is not (own-account exception), and a lobby rename
// emits no room lines.
func TestNickAccountGuards(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, sess := dialOrphan(t, url, sessCh)
	defer func() { c.Close(); sess.Close(1000) }()
	ctx := NewCtx(sess, srv.Hub, srv.Store)

	if err := srv.Store.Register("alice", "password1", ""); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Guest vs the account name: refused, both spellings.
	ctx.Dispatch("/nick alice", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "That name is held by an account." {
		t.Fatalf("account clash = %q", out.Data["Text"])
	}
	ctx.Dispatch("/nick ALICE", "")
	if out := expectType(t, c, MsgError); out.Data["Text"] != "That name is held by an account." {
		t.Fatalf("account clash (case) = %q", out.Data["Text"])
	}

	// Free name: lobby rename succeeds — identity status frame, and
	// no room system lines (session occupies none).
	ctx.Dispatch("/nick bob", "")
	if out := expectType(t, c, MsgStatus); out.Data["Text"] != "bob" {
		t.Fatalf("rename status = %v", out.Data)
	}
	expectSilence(t, c, 150*time.Millisecond)

	// Caller's own account: same-name is a notice (not a clash), a
	// case-variant is accepted by the own-account exception. The
	// fixture binds the LOGIN (authedUser) — the exception is
	// login-keyed (sweep A2); an authed session WITHOUT a login
	// cannot prove ownership and is not this test's "own account".
	sess.setUser(authedUser("alice"))
	ctx.Dispatch("/nick alice", "")
	if out := expectType(t, c, MsgInfo); out.Data["Text"] != "You are already known as alice." {
		t.Fatalf("own same-name = %v", out.Data)
	}
	ctx.Dispatch("/nick ALICE", "")
	if out := expectType(t, c, MsgStatus); out.Data["Text"] != "ALICE" {
		t.Fatalf("own-account exception = %v (want status ALICE)", out.Data)
	}
	if !sess.User().Authenticated() {
		t.Fatal("rename dropped the auth flag")
	}
}

// TestNickRenameFlow: two-room rename — status frame first, then one
// system line per room, future lines and /who use the new name, and
// the resume entry follows (resume must not restore the old name).
func TestNickRenameFlow(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, sess := dialOrphan(t, url, sessCh)
	defer func() { c.Close(); sess.Close(1000) }()
	ctx := NewCtx(sess, srv.Hub, srv.Store)

	// Mint under the ORIGINAL name so Rename has work to do.
	sess.issueResumeToken(srv.Store.Tokens)
	expectType(t, c, MsgResume)
	oldName := sess.Name()

	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)
	ctx.Dispatch("/join beta", "")
	expectType(t, c, MsgJoined)

	ctx.Dispatch("/nick bob", "alpha")

	// Identity status first (chip + mention anchor), then one
	// system line per room in join order.
	out := expectType(t, c, MsgStatus)
	if out.Data["Text"] != "bob" {
		t.Fatalf("status after rename = %v", out.Data)
	}
	wantLine := oldName + " is now known as bob"
	for _, room := range []string{"alpha", "beta"} {
		out = expectType(t, c, MsgMessage)
		if out.Data["Kind"] != "system" || out.Data["Room"] != room ||
			out.Data["Text"] != wantLine {
			t.Fatalf("%s rename line = %v, want Room=%s Text=%q",
				room, out.Data, room, wantLine)
		}
	}

	// Future lines carry the new name; /who lists it.
	ctx.Dispatch("after", "alpha")
	if out := expectType(t, c, MsgMessage); out.Data["From"] != "bob" ||
		out.Data["Text"] != "after" {
		t.Fatalf("future line = %v", out.Data)
	}
	ctx.Dispatch("/who", "alpha")
	out = expectType(t, c, MsgInfo)
	if !strings.Contains(out.Data["In room"], "bob") ||
		strings.Contains(out.Data["In room"], oldName) {
		t.Fatalf("/who after rename = %q", out.Data["In room"])
	}

	// The resume entry follows the rename (FG-E), auth untouched.
	e, ok := srv.Store.Tokens.Verify(sess.resumeTokenOf())
	if !ok {
		t.Fatal("resume token vanished after rename")
	}
	if e.Name != "bob" || e.Auth {
		t.Fatalf("resume entry = Name %q Auth %v, want bob/false", e.Name, e.Auth)
	}
}

// TestNickReclaimsOwnAccountAfterDisplayChange (sweep A2, logic
// fix): an authenticated owner who /nick'd away from their account
// name can still reclaim a case-variant of their LOGIN — the
// own-account exception keys on LoginName, not the display (the old
// EqualFold(display, name) refused after any display change). The
// reclaim emits the full first-choice bookkeeping (status, then the
// room system line), and OTHER accounts' names stay refused,
// case-variant included (authz unchanged).
func TestNickReclaimsOwnAccountAfterDisplayChange(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	if err := srv.Store.Register("alice", "hunter2-pass", "alice@example.com"); err != nil {
		t.Fatalf("register alice: %v", err)
	}
	if err := srv.Store.Register("mallory", "hunter2-pass", "mallory@example.com"); err != nil {
		t.Fatalf("register mallory: %v", err)
	}

	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	sA.setUser(authedUser("alice"))
	ctxA := NewCtx(sA, srv.Hub, srv.Store)

	// In a room so the rename bookkeeping (system lines) exercises
	// the same shape as a first-choice nick.
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)

	// Display away from the account name (free name): status, then
	// the room line — consumed so the reclaim reads strictly.
	ctxA.Dispatch("/nick coolguy", "alpha")
	if out := expectType(t, cA, MsgStatus); out.Data["Text"] != "coolguy" {
		t.Fatalf("status after step 1 = %v", out.Data)
	}
	out := expectType(t, cA, MsgMessage)
	if out.Data["Kind"] != "system" ||
		out.Data["Text"] != "alice is now known as coolguy" {
		t.Fatalf("step-1 rename line = %v", out.Data)
	}

	// THE A2 CASE: reclaim a CASE-VARIANT of the login while the
	// display no longer matches it — must succeed (login-keyed
	// exception), with the full bookkeeping.
	ctxA.Dispatch("/nick ALICE", "alpha")
	if out := expectType(t, cA, MsgStatus); out.Data["Text"] != "ALICE" {
		t.Fatalf("reclaim status = %v", out.Data)
	}
	out = expectType(t, cA, MsgMessage)
	if out.Data["Kind"] != "system" || out.Data["Room"] != "alpha" ||
		out.Data["Text"] != "coolguy is now known as ALICE" {
		t.Fatalf("reclaim rename line = %v", out.Data)
	}

	// Authz unchanged: another account's name is still refused —
	// case-variant included — and the refusal leaves the display
	// untouched.
	ctxA.Dispatch("/nick MALLORY", "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != "That name is held by an account." {
		t.Fatalf("other-account refusal = %q", out.Data)
	}
	if sA.Name() != "ALICE" {
		t.Fatalf("display after refusal = %q, want ALICE", sA.Name())
	}

	// Login carried through both renames (092): identity intact.
	if !sA.User().Authenticated() || sA.LoginName() != "alice" {
		t.Fatalf("identity after renames: auth=%v login=%q",
			sA.User().Authenticated(), sA.LoginName())
	}
}
