package core

import (
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// Tests for task 080 (auditor ruling 18 Dec, "who-in-room"): the
// envelope Room tag routes a bare /who's info frame into that room's
// tab — E1 honors the tag only when hasRoom(tag) && len(args)==0,
// everything else runs the pre-existing untagged logic byte-identical.

// TestWhoTaggedBareInRoom: bare /who with a valid envelope room ->
// info carries "Room" (routing key) alongside "In room".
func TestWhoTaggedBareInRoom(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	ctx.Dispatch("/who", "alpha")
	out := expectType(t, c, MsgInfo)
	if out.Data["Room"] != "alpha" {
		t.Fatalf("tagged bare /who Room = %q, want alpha (data=%v)", out.Data["Room"], out.Data)
	}
	if !strings.Contains(out.Data["In room"], sess.Name()) {
		t.Fatalf("In room = %q, want own name %q", out.Data["In room"], sess.Name())
	}
}

// TestWhoTaggedForeignIgnored (E1): a crafted envelope room the
// session does NOT belong to is ignored — no Room key, fallback
// (sole-room) unchanged; never a foreign listing.
func TestWhoTaggedForeignIgnored(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	ctx.Dispatch("/who", "evil")
	out := expectType(t, c, MsgInfo)
	if _, ok := out.Data["Room"]; ok {
		t.Fatalf("foreign tag produced Room=%q (E1 violated)", out.Data["Room"])
	}
	if !strings.Contains(out.Data["In room"], sess.Name()) {
		t.Fatalf("fallback In room = %q, want sole room alpha with own name", out.Data["In room"])
	}
}

// TestWhoTaggedExplicitRoom: /who <room> with an envelope tag stays
// Status/roomless — explicit args bypass the tag (E4); no Room key.
func TestWhoTaggedExplicitRoom(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	ctx.Dispatch("/who alpha", "alpha")
	out := expectType(t, c, MsgInfo)
	if _, ok := out.Data["Room"]; ok {
		t.Fatalf("explicit /who <room> produced Room=%q (must stay roomless)", out.Data["Room"])
	}
	if !strings.Contains(out.Data["In room"], sess.Name()) {
		t.Fatalf("In room = %q, want own name", out.Data["In room"])
	}
}

// TestWhoUntaggedMultiRoomUsage: multi-room bare /who keeps the
// usage error — with no tag AND with a foreign tag (E1 ignore path
// lands on the same untagged logic).
func TestWhoUntaggedMultiRoomUsage(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	sess := <-sessCh
	defer sess.Close(1000)

	ctx := NewCtx(sess, srv.Hub, srv.Store)
	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)
	ctx.Dispatch("/join beta", "")
	expectType(t, c, MsgJoined)

	want := "Usage: /who <room> (rooms: alpha, beta)"

	ctx.Dispatch("/who", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != want {
		t.Fatalf("untagged multi /who error = %q, want %q", out.Data["Text"], want)
	}

	ctx.Dispatch("/who", "evil")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != want {
		t.Fatalf("foreign-tag multi /who error = %q, want %q", out.Data["Text"], want)
	}
}
