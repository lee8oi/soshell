package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// Tests for task 086 (design/feature-gaps §4 FG-D, owner-approved
// 19 Dec): /rooms member counts in deterministic order, and /topic
// get/set/clear with the join greeting line. Topic state is
// hub-owned, room-lifetime (dies with the empty-room GC).

// dialOrphan opens one client session on an orphan test server and
// waits for its *Session.
func dialOrphan(t *testing.T, url string, sessCh <-chan *Session) (*ws.Conn, *Session) {
	t.Helper()
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess := <-sessCh
	return c, sess
}

// TestRoomsCountsAndOrder: empty lobby -> "No active rooms."; with
// members -> "name (n)" entries in sorted order with live counts.
func TestRoomsCountsAndOrder(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// Lobby viewer: no rooms yet.
	cL, sessL := dialOrphan(t, url, sessCh)
	defer func() { cL.Close(); sessL.Close(1000) }()
	ctxL := NewCtx(sessL, srv.Hub, srv.Store)

	ctxL.Dispatch("/rooms", "")
	out := expectType(t, cL, MsgInfo)
	if out.Data["Text"] != "No active rooms." {
		t.Fatalf("empty /rooms = %v, want Text=No active rooms.", out.Data)
	}

	// Two members, overlapping rooms, join order zeta-before-alpha
	// (the sort must not depend on it).
	cA, sessA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sessA.Close(1000) }()
	ctxA := NewCtx(sessA, srv.Hub, srv.Store)
	cB, sessB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sessB.Close(1000) }()
	ctxB := NewCtx(sessB, srv.Hub, srv.Store)

	ctxA.Dispatch("/join zeta", "")
	expectType(t, cA, MsgJoined)
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)

	ctxL.Dispatch("/rooms", "")
	out = expectType(t, cL, MsgInfo)
	if out.Data["Rooms"] != "alpha (2), zeta (1)" {
		t.Fatalf("/rooms = %q, want %q", out.Data["Rooms"], "alpha (2), zeta (1)")
	}
}

// TestTopicLifecycle: bare show (empty + set), set broadcast to every
// member, join greeting after the ack, over-length rejection with
// unchanged state, clear token, and no greeting once cleared.
func TestTopicLifecycle(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, sessA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sessA.Close(1000) }()
	ctxA := NewCtx(sessA, srv.Hub, srv.Store)
	cB, sessB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sessB.Close(1000) }()
	ctxB := NewCtx(sessB, srv.Hub, srv.Store)

	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)

	// Bare with no topic.
	ctxA.Dispatch("/topic", "alpha")
	if out := expectType(t, cA, MsgInfo); out.Data["Text"] != "No topic set." {
		t.Fatalf("bare empty topic = %v", out.Data)
	}

	// Set: every member gets the system line (sender included).
	ctxA.Dispatch("/topic hello world", "alpha")
	wantSet := "Topic: hello world — set by " + sessA.Name()
	for _, c := range []*ws.Conn{cA, cB} {
		out := expectType(t, c, MsgMessage)
		if out.Data["Kind"] != "system" || out.Data["Room"] != "alpha" ||
			out.Data["Text"] != wantSet {
			t.Fatalf("set broadcast = %v, want Kind=system Room=alpha Text=%q",
				out.Data, wantSet)
		}
	}

	// Bare shows it (info rides the key).
	ctxB.Dispatch("/topic", "alpha")
	if out := expectType(t, cB, MsgInfo); out.Data["Topic"] != "hello world" {
		t.Fatalf("bare set topic = %v", out.Data)
	}

	// A new joiner is greeted after the ack.
	cC, sessC := dialOrphan(t, url, sessCh)
	defer func() { cC.Close(); sessC.Close(1000) }()
	ctxC := NewCtx(sessC, srv.Hub, srv.Store)
	ctxC.Dispatch("/join alpha", "")
	expectType(t, cC, MsgJoined)
	out := expectType(t, cC, MsgMessage)
	if out.Data["Kind"] != "system" || out.Data["Room"] != "alpha" ||
		out.Data["Text"] != "Topic: hello world" {
		t.Fatalf("join topic line = %v", out.Data)
	}

	// Over-length: error, state unchanged.
	ctxA.Dispatch("/topic "+strings.Repeat("x", maxTopicRunes+1), "alpha")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != "Topic too long (max 160 characters)." {
		t.Fatalf("over-length error = %q", out.Data["Text"])
	}
	ctxB.Dispatch("/topic", "alpha")
	if out := expectType(t, cB, MsgInfo); out.Data["Topic"] != "hello world" {
		t.Fatalf("topic changed after over-length reject: %v", out.Data)
	}

	// Clear token: broadcast, then bare shows the empty state.
	ctxA.Dispatch("/topic clear", "alpha")
	wantClear := "Topic cleared — set by " + sessA.Name()
	for _, c := range []*ws.Conn{cA, cB} {
		out := expectType(t, c, MsgMessage)
		if out.Data["Kind"] != "system" || out.Data["Text"] != wantClear {
			t.Fatalf("clear broadcast = %v, want Text=%q", out.Data, wantClear)
		}
	}
	ctxB.Dispatch("/topic", "alpha")
	if out := expectType(t, cB, MsgInfo); out.Data["Text"] != "No topic set." {
		t.Fatalf("bare after clear = %v", out.Data)
	}

	// A joiner after the clear: ack, then the NEXT frame must be
	// the joiner's own userjoin — never a topic line.
	cD, sessD := dialOrphan(t, url, sessCh)
	defer func() { cD.Close(); sessD.Close(1000) }()
	ctxD := NewCtx(sessD, srv.Hub, srv.Store)
	ctxD.Dispatch("/join alpha", "")
	expectType(t, cD, MsgJoined)
	cD.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := cD.ReadMessage()
	if err != nil {
		t.Fatalf("post-ack frame: %v", err)
	}
	var f Outbound
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("post-ack unmarshal: %v", err)
	}
	if f.Type != MsgUserJoin {
		t.Fatalf("post-ack frame type = %s (data %v), want userjoin — a topic line must not appear", f.Type, f.Data)
	}
}

// TestTopicResolution: envelope-tag rules under multi-room — untagged
// or foreign-tagged usage errors never act on a foreign room; a valid
// tag sets only that room; newlines normalize to a single line.
func TestTopicResolution(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	cA, sessA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sessA.Close(1000) }()
	ctxA := NewCtx(sessA, srv.Hub, srv.Store)

	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxA.Dispatch("/join beta", "")
	expectType(t, cA, MsgJoined)

	// Untagged + several rooms: usage listing (join order).
	ctxA.Dispatch("/topic", "")
	if out := expectType(t, cA, MsgError); !strings.Contains(out.Data["Text"],
		"Usage: /topic [<text>] (rooms: alpha, beta)") {
		t.Fatalf("untagged multi usage = %q", out.Data["Text"])
	}

	// Foreign tag + several rooms: same usage error — never a set.
	ctxA.Dispatch("/topic hacked", "ghost")
	if out := expectType(t, cA, MsgError); !strings.Contains(out.Data["Text"], "rooms:") {
		t.Fatalf("foreign-tag error = %q", out.Data["Text"])
	}

	// Valid tag under multi-room: sets exactly that room.
	ctxA.Dispatch("/topic two rooms ok", "alpha")
	out := expectType(t, cA, MsgMessage)
	if out.Data["Room"] != "alpha" ||
		out.Data["Text"] != "Topic: two rooms ok — set by "+sessA.Name() {
		t.Fatalf("tagged set = %v", out.Data)
	}

	// Per-room display: alpha has it, beta does not.
	ctxA.Dispatch("/topic", "alpha")
	if out := expectType(t, cA, MsgInfo); out.Data["Topic"] != "two rooms ok" {
		t.Fatalf("alpha topic = %v", out.Data)
	}
	ctxA.Dispatch("/topic", "beta")
	if out := expectType(t, cA, MsgInfo); out.Data["Text"] != "No topic set." {
		t.Fatalf("beta topic = %v", out.Data)
	}

	// Single-line guarantee: a newline inside a token normalizes.
	ctxA.Dispatch("/topic li\nne", "alpha")
	expectType(t, cA, MsgMessage)
	ctxA.Dispatch("/topic", "alpha")
	if out := expectType(t, cA, MsgInfo); out.Data["Topic"] != "li ne" {
		t.Fatalf("newline-normalized topic = %q", out.Data["Topic"])
	}
}
