package core

import (
	"testing"
)

// Tests for task 093 (design/channel-ops §3 + owner ruling 19 Dec):
// /topic set and clear are op-or-better in rooms that HAVE an owner
// (durable founder record), byte-identical any-member in roleless
// rooms, and the view is never gated. Refusals ride SendError —
// Sev absent = alert (090 default).

// TestTopicGateOwnedRoom: the full gate matrix in an owned room —
// plain member and guest refused (set AND clear, state unchanged),
// view universal, founder/op succeed, global admin passes via
// isOpOrBetter, and the refusal carries no Sev (default alert).
func TestTopicGateOwnedRoom(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// Alice founds alpha.
	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	ctxA := NewCtx(sA, srv.Hub, srv.Store)
	sA.setUser(authedUser("alice"))
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)

	// The founder may set (baseline topic for the refusal checks).
	ctxA.Dispatch("/topic first topic", "alpha")
	expectType(t, cA, MsgMessage)
	if got := srv.Store.GetTopic("alpha"); got != "first topic" {
		t.Fatalf("founder set stored %q", got)
	}

	// A plain authed member: refused on set AND clear, state intact.
	cB, sB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sB.Close(1000) }()
	ctxB := NewCtx(sB, srv.Hub, srv.Store)
	sB.setUser(authedUser("bob"))
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)

	ctxB.Dispatch("/topic evil set", "alpha")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "You need op status in this room." {
		t.Fatalf("member set refusal = %q", out.Data["Text"])
	}
	if _, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("refusal carries Sev=%q — must stay default alert (absent)", out.Data["Sev"])
	}
	if got := srv.Store.GetTopic("alpha"); got != "first topic" {
		t.Fatalf("refused set mutated topic: %q", got)
	}

	ctxB.Dispatch("/topic clear", "alpha")
	if out := expectType(t, cB, MsgError); out.Data["Text"] != "You need op status in this room." {
		t.Fatalf("member clear refusal = %q", out.Data["Text"])
	}
	if got := srv.Store.GetTopic("alpha"); got != "first topic" {
		t.Fatalf("refused clear mutated topic: %q", got)
	}

	// A guest: same refusal.
	cG, sG := dialOrphan(t, url, sessCh)
	defer func() { cG.Close(); sG.Close(1000) }()
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	ctxG.Dispatch("/join alpha", "")
	expectType(t, cG, MsgJoined)
	ctxG.Dispatch("/topic guest set", "alpha")
	if out := expectType(t, cG, MsgError); out.Data["Text"] != "You need op status in this room." {
		t.Fatalf("guest set refusal = %q", out.Data["Text"])
	}

	// The view stays universal — even for a gated-out member.
	ctxB.Dispatch("/topic", "alpha")
	if out := expectType(t, cB, MsgInfo); out.Data["Topic"] != "first topic" {
		t.Fatalf("member view = %v", out.Data)
	}
	ctxG.Dispatch("/topic", "alpha")
	if out := expectType(t, cG, MsgInfo); out.Data["Topic"] != "first topic" {
		t.Fatalf("guest view = %v", out.Data)
	}

	// Founder ops bob; bob's set AND clear now pass.
	ctxA.Dispatch("/op bob", "alpha")
	expectType(t, cA, MsgInfo)
	ctxB.Dispatch("/topic second topic", "alpha")
	expectType(t, cB, MsgMessage)
	if got := srv.Store.GetTopic("alpha"); got != "second topic" {
		t.Fatalf("op set stored %q", got)
	}
	ctxB.Dispatch("/topic clear", "alpha")
	expectType(t, cB, MsgMessage)
	if got := srv.Store.GetTopic("alpha"); got != "" {
		t.Fatalf("op clear left %q", got)
	}

	// Global admin: a plain member (no op record) whose account is
	// config-assigned — isOpOrBetter must fold GA in (verified, not
	// assumed).
	cR, sR := dialOrphan(t, url, sessCh)
	defer func() { cR.Close(); sR.Close(1000) }()
	ctxR := NewCtx(sR, srv.Hub, srv.Store)
	sR.setUser(authedUser("root"))
	ctxR.GlobalAdmins = map[string]bool{"root": true}
	ctxR.Dispatch("/join alpha", "")
	expectType(t, cR, MsgJoined)
	if srv.Store.IsOp("alpha", "root") {
		t.Fatal("test setup: root should not hold an op record")
	}
	ctxR.Dispatch("/topic from the admin", "alpha")
	expectType(t, cR, MsgMessage)
	if got := srv.Store.GetTopic("alpha"); got != "from the admin" {
		t.Fatalf("GA set stored %q", got)
	}
}

// TestTopicGateRolelessRoom: no owner record = today's behavior —
// any-member set and clear, byte-identical (the gate checks the
// durable founder record, never member presence).
func TestTopicGateRolelessRoom(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// A guest creates the room (roleless by construction).
	cG, sG := dialOrphan(t, url, sessCh)
	defer func() { cG.Close(); sG.Close(1000) }()
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	ctxG.Dispatch("/join plain", "")
	expectType(t, cG, MsgJoined)
	if srv.Store.Founder("plain") != "" {
		t.Fatal("guest create should be roleless")
	}

	// An authed member joins: still no owner (no retro-found).
	cB, sB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sB.Close(1000) }()
	ctxB := NewCtx(sB, srv.Hub, srv.Store)
	sB.setUser(authedUser("bob"))
	ctxB.Dispatch("/join plain", "")
	expectType(t, cB, MsgJoined)
	if srv.Store.Founder("plain") != "" {
		t.Fatal("join must not found over a roleless room")
	}

	// Any-member set (authed member), any-member clear (guest) —
	// unchanged behavior.
	ctxB.Dispatch("/topic anyone may write", "plain")
	expectType(t, cB, MsgMessage)
	if got := srv.Store.GetTopic("plain"); got != "anyone may write" {
		t.Fatalf("roleless set stored %q", got)
	}
	ctxG.Dispatch("/topic clear", "plain")
	expectType(t, cG, MsgMessage)
	if got := srv.Store.GetTopic("plain"); got != "" {
		t.Fatalf("roleless clear left %q", got)
	}

	// View edge (existing 080/086 resolution, gate untouched): a
	// single-room member's foreign tag is ignored — the view reads
	// their own room.
	ctxB.Dispatch("/topic view", "plain") // seed for the view
	expectType(t, cB, MsgMessage)
	ctxB.Dispatch("/topic", "ghost")
	if out := expectType(t, cB, MsgInfo); out.Data["Topic"] != "view" {
		t.Fatalf("foreign-tag view = %v", out.Data)
	}
}
