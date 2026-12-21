/* Tests for security sweep B1 (command rate limit): commands were
 * unlimited while every mutator hits persistLocked — a flood is now
 * bounded by a second ChatLimiter instance (own session + IP
 * buckets, burst 8 / 1 per 1s in production; TestMain neutralizes
 * the package default for the wire suite). Direct-ctx tests inject
 * their own instance on a controllable clock, chat-floor style.
 */
package core

import (
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// newCmdClock builds a command-floor limiter on a fake clock the
// test advances by hand (1s cadence — the production command
// parameters).
func newCmdClock(burst int) (*ChatLimiter, func(d time.Duration)) {
	cl := NewChatLimiter(burst, time.Second)
	now := time.Now()
	cl.now = func() time.Time { return now }
	return cl, func(d time.Duration) { now = now.Add(d) }
}

// cmdFloorCtx wires a direct test ctx with a command limiter (chat
// stays unlimited — nil ChatLimiter — so only the command floor is
// under test).
func cmdFloorCtx(t *testing.T, cl *ChatLimiter, ip string) (*Ctx, *ws.Conn, func()) {
	t.Helper()
	ctx, c, cleanup := chatFloorCtx(t, nil, ip)
	ctx.CommandLimiter = cl
	return ctx, c, cleanup
}

// TestCommandFloorBurstAndEpisode: burst-sized accepts, then the
// one-per-episode throttle error (command copy, Sev absent = alert),
// silence on further drops, a refilled token accepts again, and the
// read-only exemption keeps /help answering even with an empty
// bucket.
func TestCommandFloorBurstAndEpisode(t *testing.T) {
	cl, advance := newCmdClock(3)
	ctx, c, cleanup := cmdFloorCtx(t, cl, "198.51.100.60")
	defer cleanup()

	// Three distinct joins fit the burst (no duplicate-join noise).
	for _, room := range []string{"alpha", "beta", "gamma"} {
		ctx.Dispatch("/join "+room, "")
		if out := expectType(t, c, MsgJoined); out.Data["Room"] != room {
			t.Fatalf("join %s = %v", room, out.Data)
		}
	}

	// 4th: throttle — command copy, alert default (no Sev stamp).
	ctx.Dispatch("/join delta", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending commands too quickly. Slow down." {
		t.Fatalf("throttle copy = %q", out.Data["Text"])
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("throttle Sev=%q — must stay default alert (absent)", sev)
	}

	// 5th: silent drop (one notice per episode).
	ctx.Dispatch("/join epsilon", "")
	expectSilence(t, c, 150*time.Millisecond)

	// Read-only exemption: /help still answers with an empty bucket.
	ctx.Dispatch("/help", "")
	if out := expectType(t, c, MsgInfo); len(out.Data) == 0 {
		t.Fatal("/help throttled despite read-only exemption")
	}

	// A refilled token accepts the next command and clears the
	// episode (a later flood would error once more).
	advance(time.Second)
	ctx.Dispatch("/join zeta", "")
	if out := expectType(t, c, MsgJoined); out.Data["Room"] != "zeta" {
		t.Fatalf("post-refill join = %v", out.Data)
	}
}

// TestCommandFloorPerIPShare: two sessions behind one IP share the
// IP bucket — the second session's first command is refused once
// (its own session bucket is full; the address is spent) and then
// drops silently.
func TestCommandFloorPerIPShare(t *testing.T) {
	cl, _ := newCmdClock(2)
	ctxA, cA, cleanupA := cmdFloorCtx(t, cl, "198.51.100.61")
	defer cleanupA()
	ctxB, cB, cleanupB := cmdFloorCtx(t, cl, "198.51.100.61")
	defer cleanupB()

	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxA.Dispatch("/join beta", "")
	expectType(t, cA, MsgJoined)

	// Same address: session B's own bucket is full, the IP bucket
	// is spent — first attempt notices, second is silent.
	ctxB.Dispatch("/join gamma", "")
	out := expectType(t, cB, MsgError)
	if out.Data["Text"] != "You're sending commands too quickly. Slow down." {
		t.Fatalf("shared-IP throttle = %q", out.Data["Text"])
	}
	ctxB.Dispatch("/join delta", "")
	expectSilence(t, cB, 150*time.Millisecond)
}

// TestCommandFloorSeparateFromChat: the two floors are independent
// limiter instances with separate buckets — exhausting the command
// bucket never drops chat (and vice versa), and each keeps its own
// copy.
func TestCommandFloorSeparateFromChat(t *testing.T) {
	// One shared fake clock feeds both limiters.
	now := time.Now()
	chatCl := NewChatLimiter(1, 2*time.Second)
	chatCl.now = func() time.Time { return now }
	cmdCl := NewChatLimiter(1, time.Second)
	cmdCl.now = func() time.Time { return now }
	advance := func(d time.Duration) { now = now.Add(d) }

	ctx, c, cleanup := chatFloorCtx(t, chatCl, "198.51.100.62")
	defer cleanup()
	ctx.CommandLimiter = cmdCl

	// Exhaust the command bucket.
	ctx.Dispatch("/join alpha", "")
	expectType(t, c, MsgJoined)
	ctx.Dispatch("/join beta", "")
	out := expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending commands too quickly. Slow down." {
		t.Fatalf("command throttle = %q", out.Data["Text"])
	}

	// Chat unaffected by the command drops: first line flows.
	ctx.Dispatch("hello", "")
	if out := expectType(t, c, MsgMessage); out.Data["Text"] != "hello" {
		t.Fatalf("chat line after cmd throttle = %v", out.Data)
	}
	// Second chat line hits the CHAT bucket with the CHAT copy.
	ctx.Dispatch("world", "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "You're sending messages too quickly. Slow down." {
		t.Fatalf("chat throttle copy = %q", out.Data["Text"])
	}

	// Advance 1s: the command bucket (1s cadence) refills, the
	// chat bucket (2s cadence) is still half-empty — commands
	// work again while chat stays throttled. The chat episode's
	// notice was already spent on "world", so the further drop is
	// SILENT (one-notice-per-episode) — no frame at all, and had
	// chat been accepted this read would have seen its echo.
	advance(time.Second)
	ctx.Dispatch("/join gamma", "")
	if out := expectType(t, c, MsgJoined); out.Data["Room"] != "gamma" {
		t.Fatalf("post-refill join = %v", out.Data)
	}
	expectType(t, c, MsgUserJoin) // the joiner's own announce, queued behind the ack
	ctx.Dispatch("again", "")
	expectSilence(t, c, 150*time.Millisecond)
}

// TestCommandFloorNilUnlimited: a nil command limiter (the
// direct-ctx default) restricts nothing — the shape the existing
// direct-ctx suite (and TestChatFloorSkipsCommandsAndLobby) relies
// on.
func TestCommandFloorNilUnlimited(t *testing.T) {
	ctx, c, cleanup := chatFloorCtx(t, nil, "192.0.2.77")
	defer cleanup()

	// /logout is a gated (non-read-only) command; nil limiter means
	// every dispatch runs its handler — ten refusals in a row, none
	// of them a throttle.
	for i := 0; i < 10; i++ {
		ctx.Dispatch("/logout", "")
		out := expectType(t, c, MsgError)
		if out.Data["Text"] != "Not logged in." {
			t.Fatalf("dispatch %d = %q, want the handler's own error", i, out.Data["Text"])
		}
	}
}
