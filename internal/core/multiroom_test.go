package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// mustReceive asserts ch delivers exactly the Text sequence in want
// (frames are already enqueued by the synchronous broadcaster) and
// nothing more.
func mustReceive(t *testing.T, ch chan Outbound, want []string) {
	t.Helper()
	for i, w := range want {
		select {
		case m := <-ch:
			if m.Data["Text"] != w {
				t.Fatalf("frame %d: Text=%q want %q", i, m.Data["Text"], w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("frame %d (%q) never arrived", i, w)
		}
	}
	select {
	case m := <-ch:
		t.Fatalf("unexpected extra frame: type=%s data=%v", m.Type, m.Data)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestBroadcastTypedSkipPerRoom: skip semantics hold per room — nil
// includes the sender, sess excludes it, and frames never cross
// rooms (sender-included/-excluded per room, task 62 done criteria).
func TestBroadcastTypedSkipPerRoom(t *testing.T) {
	h := NewHub()
	a := NewSession(nil, &User{Name: "a"})
	b := NewSession(nil, &User{Name: "b"})
	x := NewSession(nil, &User{Name: "x"})
	h.Join("r1", a)
	h.Join("r1", b)
	h.Join("r2", a)
	h.Join("r2", x)

	msg := func(text string) Outbound {
		return Outbound{Type: MsgMessage, Data: map[string]string{"Text": text}}
	}
	h.BroadcastTyped("r1", msg("m1"), nil) // sender included
	h.BroadcastTyped("r1", msg("m2"), a)   // sender excluded
	h.BroadcastTyped("r2", msg("m3"), nil) // separate room

	mustReceive(t, a.send, []string{"m1", "m3"}) // no m2: skip works
	mustReceive(t, b.send, []string{"m1", "m2"})
	mustReceive(t, x.send, []string{"m3"}) // no r1 traffic
}

// TestRoomCapEnforced: a session may join MaxRooms rooms; the next
// NEW room gets the polite cap error, with no membership leak on
// either side (session set or hub registry).
func TestRoomCapEnforced(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	for i := 0; i < MaxRooms; i++ {
		ctx.Dispatch(fmt.Sprintf("/join room%d", i), "")
	}
	if got := sess.RoomCount(); got != MaxRooms {
		t.Fatalf("RoomCount after %d joins = %d, want %d", MaxRooms, got, MaxRooms)
	}

	ctx.Dispatch("/join overflow", "")
	out := expectType(t, c, MsgError)
	if !strings.Contains(out.Data["Text"], "at most 8 rooms") {
		t.Fatalf("cap error = %q", out.Data["Text"])
	}
	if got := sess.RoomCount(); got != MaxRooms {
		t.Fatalf("cap error leaked membership: RoomCount = %d, want %d", got, MaxRooms)
	}
	if n := srv.Hub.RoomCount("overflow"); n != 0 {
		t.Fatalf("overflow room has %d members, want 0", n)
	}

	// Duplicate-join at the cap is a notice, not a cap violation.
	ctx.Dispatch("/join room0", "")
	out = expectType(t, c, MsgInfo)
	if out.Data["Text"] != "You're already in room0." {
		t.Fatalf("dup-join notice = %q", out.Data["Text"])
	}
	if got := sess.RoomCount(); got != MaxRooms {
		t.Fatalf("dup-join changed RoomCount: %d, want %d", got, MaxRooms)
	}
}

// TestDispatchRoomTagging: the inbound envelope's Room tag targets
// chat at a joined room; untagged lines fall back to the sole room
// (legacy byte-compat) and error under multi; tags for unjoined rooms
// are rejected server-side (task 64).
func TestDispatchRoomTagging(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)

	// Lobby: untagged chat is the hint path (no room to target).
	ctx.Dispatch("hello", "")
	if out := expectType(t, c, MsgInfo); out.Data["Hint"] == "" {
		t.Fatalf("lobby chat hint = %v", out.Data)
	}

	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)
	// Single room + untagged: sole-room fallback (echo carries Room).
	ctx.Dispatch("solo-hi", "")
	if out := expectType(t, c, MsgMessage); out.Data["Room"] != "alpha" || out.Data["Text"] != "solo-hi" {
		t.Fatalf("sole fallback echo = %v", out.Data)
	}

	ctx.Dispatch("/join beta", "")
	expectType(t, c, MsgJoined)
	// Tagged chat targets the named joined room.
	ctx.Dispatch("to-beta", "beta")
	if out := expectType(t, c, MsgMessage); out.Data["Room"] != "beta" || out.Data["Text"] != "to-beta" {
		t.Fatalf("tagged echo = %v", out.Data)
	}
	// Tag for an unjoined room: rejected server-side.
	ctx.Dispatch("to-ghost", "ghost")
	if out := expectType(t, c, MsgError); !strings.Contains(out.Data["Text"], "You're not in ghost") {
		t.Fatalf("unjoined tag error = %q", out.Data["Text"])
	}
	// Untagged chat under multi: accepted-error (no default target).
	ctx.Dispatch("untagged", "")
	if out := expectType(t, c, MsgError); !strings.Contains(out.Data["Text"], "multiple rooms") {
		t.Fatalf("multi untagged error = %q", out.Data["Text"])
	}

	// Arg-taking /part leaves ONLY the named room.
	ctx.Dispatch("/part beta", "")
	expectType(t, c, MsgLeft)
	if sess.RoomCount() != 1 || !sess.hasRoom("alpha") {
		t.Fatalf("after /part beta: rooms = %v, want [alpha]", sess.Rooms())
	}
	// Sole room again: untagged fallback works.
	ctx.Dispatch("solo-again", "")
	if out := expectType(t, c, MsgMessage); out.Data["Room"] != "alpha" || out.Data["Text"] != "solo-again" {
		t.Fatalf("post-leave fallback echo = %v", out.Data)
	}
}

// TestFanInSoak: broadcasts to many rooms fan in on one slow consumer
// (never drains its queue). No deadlock, every fast member still
// receives its full share, drop-on-full bounds the slow queue, and
// the control channel stays responsive under the saturated data
// queue (task 62 fan-in soak gate, folded from item 66).
func TestFanInSoak(t *testing.T) {
	h := NewHub()
	const (
		perRoom   = 100 // <= sendBuf: fast members cannot overflow
		extra     = 12  // hub rooms beyond the slow session's cap
		soakRooms = MaxRooms
	)

	slow := NewSession(nil, &User{Name: "slow"})
	rooms := make([]string, 0, soakRooms+extra)
	fasts := make([]*Session, 0, soakRooms+extra)
	for i := 0; i < soakRooms; i++ {
		room := fmt.Sprintf("soak%d", i)
		fast := NewSession(nil, &User{Name: fmt.Sprintf("fast%d", i)})
		h.Join(room, slow)
		h.Join(room, fast)
		rooms = append(rooms, room)
		fasts = append(fasts, fast)
	}
	for i := 0; i < extra; i++ {
		room := fmt.Sprintf("extra%d", i)
		fast := NewSession(nil, &User{Name: fmt.Sprintf("xfast%d", i)})
		h.Join(room, fast)
		rooms = append(rooms, room)
		fasts = append(fasts, fast)
	}

	msg := Outbound{Type: MsgMessage, Data: map[string]string{"Text": "soak"}}
	done := make(chan struct{})
	go func() {
		for n := 0; n < perRoom; n++ {
			for _, room := range rooms {
				h.BroadcastTyped(room, msg, nil)
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("fan-in soak: broadcast deadlock (10s)")
	}

	for i, f := range fasts {
		if n := len(f.send); n != perRoom {
			t.Fatalf("fast member %d received %d frames, want %d", i, n, perRoom)
		}
	}
	if n := len(slow.send); n != sendBuf {
		t.Fatalf("slow queue depth = %d, want %d (drop-on-full bound)", n, sendBuf)
	}
	if slow.sendEnqueue(msg) {
		t.Fatal("expected drop on the full slow queue")
	}
	// Control channel must stay responsive with the data queue full.
	slow.Close(1000)
	select {
	case code := <-slow.control:
		if code != 1000 {
			t.Fatalf("control code = %d, want 1000", code)
		}
	case <-time.After(time.Second):
		t.Fatal("control channel unresponsive under saturated data queue")
	}
}

// TestEndSentence pins task 074's punctuation absorption: a composed
// sentence gets its terminal "." only when the interpolated text does
// not already end in punctuation — "bad name!" never yields "!.".
func TestEndSentence(t *testing.T) {
	cases := []struct{ in, want string }{
		{"You're not in alpha", "You're not in alpha."},
		{"You're not in bad name!", "You're not in bad name!"},
		{"Could not rejoin bad name!", "Could not rejoin bad name!"},
		{"Could not rejoin dev?", "Could not rejoin dev?"},
		{"You're already in room0", "You're already in room0."},
		{"", ""},
	}
	for _, tc := range cases {
		if got := endSentence(tc.in); got != tc.want {
			t.Errorf("endSentence(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestJoinPartRename pins task 076's verb rename: /join and /part are
// the only spellings; /connect//disconnect fall through to the normal
// unknown-command error (no alias table); the renamed dup-join notice
// and the F4 zero-room strings carry their expected copy. Dispatch
// behavior is unchanged — /part stays chat-table only, so a 0-room
// session sees it via the lobby's "Command not found".
func TestJoinPartRename(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)

	// Old verbs are unrecognized — normal unknown-command error.
	ctx.Dispatch("/connect general", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "Command not found: connect" {
		t.Fatalf("/connect error = %q", out.Data["Text"])
	}
	ctx.Dispatch("/disconnect", "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "Command not found: disconnect" {
		t.Fatalf("/disconnect error = %q", out.Data["Text"])
	}

	// Renamed dup-join: /join on a held room is the Info notice, not
	// an error and not a second joined frame.
	ctx.Dispatch("/join general", "")
	expectType(t, c, MsgJoined)
	ctx.Dispatch("/join general", "")
	out = expectType(t, c, MsgInfo)
	if out.Data["Text"] != "You're already in general." {
		t.Fatalf("dup-join notice = %q", out.Data["Text"])
	}

	// F4 zero-room, public path: leave the last room, then /part from
	// the lobby is the unknown-command error (no lobby /part).
	ctx.Dispatch("/part", "")
	expectType(t, c, MsgLeft)
	if got := sess.RoomCount(); got != 0 {
		t.Fatalf("RoomCount after /part = %d, want 0", got)
	}
	ctx.Dispatch("/part", "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "Command not found: part" {
		t.Fatalf("0-room /part error = %q", out.Data["Text"])
	}

	// F4 zero-room branch string itself (chat table, empty set) —
	// in-package direct call; Dispatch routes 0-room lines to the
	// lobby table, so this branch is unreachable through the wire.
	chatCommands["part"].handler(ctx, "", nil)
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "Not connected to a room." {
		t.Fatalf("0-room F4 error = %q", out.Data["Text"])
	}
}
