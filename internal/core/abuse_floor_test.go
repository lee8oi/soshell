package core

import (
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// Tests for task 084 (design/feature-gaps §4 FG-A, owner-adopted 19
// Dec): the chat abuse floor — 1,000-code-point length cap rejected
// whole, and a per-session + per-IP token bucket (burst 5, refill 1
// per 2s) that drops over-limit lines with one error per episode.
// Every test injects its own ChatLimiter on a controllable clock; the
// package default is never touched (direct-ctx tests are unlimited
// unless they opt in — nil limiter = no floor).

// expectSilence asserts the connection delivers no frame within d
// (a read deadline expiry is the expected outcome).
func expectSilence(t *testing.T, c *ws.Conn, d time.Duration) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(d))
	_, data, err := c.ReadMessage()
	if err == nil {
		t.Fatalf("unexpected frame during silence: %s", data)
	}
}

// newFloorClock builds a limiter on a fake clock the test advances by
// hand; share one limiter across ctxs to test the shared IP bucket.
func newFloorClock(burst int) (*ChatLimiter, func(d time.Duration)) {
	cl := NewChatLimiter(burst, 2*time.Second)
	now := time.Now()
	cl.now = func() time.Time { return now }
	return cl, func(d time.Duration) { now = now.Add(d) }
}

// chatFloorCtx wires a direct test ctx with the given limiter and IP.
func chatFloorCtx(t *testing.T, cl *ChatLimiter, ip string) (ctx *Ctx, c *ws.Conn, cleanup func()) {
	t.Helper()
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	conn, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess := <-sessCh

	ctx = NewCtx(sess, srv.Hub, srv.Store)
	ctx.ChatLimiter = cl
	ctx.RemoteIP = ip

	cleanup = func() {
		conn.Close()
		sess.Close(1000)
	}
	return ctx, conn, cleanup
}

// TestChatLengthCap: 1,001 code points rejected whole with the exact
// copy and never broadcast; exactly 1,000 accepted; multibyte runes
// count as one code point each (not bytes).
func TestChatLengthCap(t *testing.T) {
	cl, _ := newFloorClock(1000)
	ctx, c, cleanup := chatFloorCtx(t, cl, "198.51.100.40")
	defer cleanup()

	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	// Over the cap: error, then silence (never broadcast).
	ctx.Dispatch(strings.Repeat("a", maxChatRunes+1), "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "Message too long (max 1,000 characters)." {
		t.Fatalf("length error = %q", out.Data["Text"])
	}
	expectSilence(t, c, 150*time.Millisecond)

	// Exactly the cap: accepted.
	want := strings.Repeat("a", maxChatRunes)
	ctx.Dispatch(want, "")
	if out := expectType(t, c, MsgMessage); out.Data["Text"] != want {
		t.Fatalf("cap-line Text len=%d, want %d", len(out.Data["Text"]), len(want))
	}

	// 1,001 two-byte runes (2,002 bytes): still rejected — code
	// points count, not bytes.
	ctx.Dispatch(strings.Repeat("é", maxChatRunes+1), "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "Message too long (max 1,000 characters)." {
		t.Fatalf("multibyte length error = %q", out.Data["Text"])
	}
	expectSilence(t, c, 150*time.Millisecond)

	// 1,000 two-byte runes (2,000 bytes): accepted.
	ctx.Dispatch(strings.Repeat("é", maxChatRunes), "")
	if out := expectType(t, c, MsgMessage); !strings.Contains(out.Data["Text"], "é") {
		t.Fatalf("multibyte cap-line missing runes: %q", out.Data["Text"])
	}
}

// TestChatRateBurstAndEpisode: burst 5 accepted, 6th dropped with the
// one-per-episode error, 7th silent; a refilled token accepts the
// next line (clearing the episode) and a fresh flood errors once more.
func TestChatRateBurstAndEpisode(t *testing.T) {
	cl, advance := newFloorClock(5)
	ctx, c, cleanup := chatFloorCtx(t, cl, "198.51.100.41")
	defer cleanup()

	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	for i := 1; i <= 5; i++ {
		line := "m" + string(rune('0'+i))
		ctx.Dispatch(line, "")
		if out := expectType(t, c, MsgMessage); out.Data["Text"] != line {
			t.Fatalf("burst line %d = %q, want %q", i, out.Data["Text"], line)
		}
	}

	// 6th: dropped with the episode's single error.
	ctx.Dispatch("m6", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending messages too quickly. Slow down." {
		t.Fatalf("throttle error = %q", out.Data["Text"])
	}

	// 7th: silent drop — no second error, no broadcast.
	ctx.Dispatch("m7", "")
	expectSilence(t, c, 150*time.Millisecond)

	// Refill one token: the next line flows and clears the episode.
	advance(2 * time.Second)
	ctx.Dispatch("m8", "")
	if out := expectType(t, c, MsgMessage); out.Data["Text"] != "m8" {
		t.Fatalf("post-refill line = %q, want m8", out.Data["Text"])
	}

	// Bucket empty again and the episode was cleared: a fresh flood
	// errors once more (episode reset proven), then goes silent.
	ctx.Dispatch("m9", "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending messages too quickly. Slow down." {
		t.Fatalf("second-episode error = %q", out.Data["Text"])
	}
	ctx.Dispatch("m10", "")
	expectSilence(t, c, 150*time.Millisecond)
}

// TestChatRateSharedPerIP: a fresh session (full session bucket)
// from an already-throttled IP meets the same IP bucket — dropped
// with its own one-per-episode error; refill restores it.
func TestChatRateSharedPerIP(t *testing.T) {
	const ip = "203.0.113.7"
	cl, advance := newFloorClock(5)

	// Two independent servers/sessions sharing one limiter + IP.
	ctxA, cA, cleanupA := chatFloorCtx(t, cl, ip)
	defer cleanupA()
	ctxB, cB, cleanupB := chatFloorCtx(t, cl, ip)
	defer cleanupB()

	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)

	// A floods its burst: session A and the shared IP bucket drain.
	for i := 1; i <= 5; i++ {
		ctxA.Dispatch("a-line", "")
		expectType(t, cA, MsgMessage)
	}
	ctxA.Dispatch("a-drop", "")
	expectType(t, cA, MsgError)

	// B is fresh (session bucket full) but the IP bucket is empty:
	// dropped with an error — a fresh guest meets the same IP budget.
	ctxB.Dispatch("b-line", "")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "You're sending messages too quickly. Slow down." {
		t.Fatalf("IP-shared throttle error = %q", out.Data["Text"])
	}

	// Refill: B's next line flows.
	advance(2 * time.Second)
	ctxB.Dispatch("b-line2", "")
	if out := expectType(t, cB, MsgMessage); out.Data["Text"] != "b-line2" {
		t.Fatalf("post-refill B line = %q", out.Data["Text"])
	}
}

// TestChatRatePerSessionIsolation: sessions from different IPs hold
// independent budgets — A throttled says nothing about B.
func TestChatRatePerSessionIsolation(t *testing.T) {
	cl, _ := newFloorClock(5)
	ctxA, cA, cleanupA := chatFloorCtx(t, cl, "198.51.100.50")
	defer cleanupA()
	ctxB, cB, cleanupB := chatFloorCtx(t, cl, "198.51.100.51")
	defer cleanupB()

	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)

	for i := 1; i <= 5; i++ {
		ctxA.Dispatch("flood", "")
		expectType(t, cA, MsgMessage)
	}
	ctxA.Dispatch("flood", "")
	expectType(t, cA, MsgError) // A throttled

	// B, different IP, untouched budget: first line flows.
	ctxB.Dispatch("calm", "")
	if out := expectType(t, cB, MsgMessage); out.Data["Text"] != "calm" {
		t.Fatalf("independent B line = %q, want calm", out.Data["Text"])
	}
}

// TestChatFloorSkipsCommandsAndLobby: with an empty bucket every chat
// line is dropped, but commands (own validation, never rate-gated)
// and the lobby hint path keep working untouched.
func TestChatFloorSkipsCommandsAndLobby(t *testing.T) {
	cl, _ := newFloorClock(0) // burst 0: chat always blocked
	ctx, c, cleanup := chatFloorCtx(t, cl, "192.0.2.55")
	defer cleanup()

	// Lobby chat line: hint path untouched by the floor.
	ctx.Dispatch("hi", "")
	if out := expectType(t, c, MsgInfo); out.Data["Hint"] == "" {
		t.Fatalf("lobby hint = %v", out.Data)
	}
	// Lobby command works with an empty bucket.
	ctx.Dispatch("/rooms", "")
	expectType(t, c, MsgInfo)

	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)

	// In-room chat: dropped with the episode error (burst 0).
	ctx.Dispatch("hello", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending messages too quickly. Slow down." {
		t.Fatalf("burst-0 throttle error = %q", out.Data["Text"])
	}

	// In-room command still works with an empty bucket.
	ctx.Dispatch("/who", "alpha")
	expectType(t, c, MsgInfo)
}
