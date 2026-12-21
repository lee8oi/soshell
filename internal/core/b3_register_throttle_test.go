/* Sweep B3 (task 110): /register is throttled by the same Limiter
 * /login uses (c.LoginLimiter, keys acct: + ip:). These direct-ctx
 * tests pin the gate's placement — a blocked attempt is refused with
 * /login's exact copy BEFORE the first prompt frame — on both keys.
 * The wire-side trip behavior (counting failures, shared ip: key
 * reaching /login) lives in b3_register_throttle_wire_test.go.
 */
package core

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// registerThrottleCtx wires a direct test ctx with the given login
// limiter and IP (orphanServer has no ServeWS wiring — the test sets
// the limiter itself; nil would panic in the handler, mirroring
// /login, which every wire path satisfies via server.go ServeWS).
func registerThrottleCtx(t *testing.T, lim *Limiter, ip string) (ctx *Ctx, c *ws.Conn, cleanup func()) {
	t.Helper()
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	conn, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess := <-sessCh

	ctx = NewCtx(sess, srv.Hub, srv.Store)
	ctx.LoginLimiter = lim
	ctx.RemoteIP = ip

	cleanup = func() {
		conn.Close()
		sess.Close(1000)
	}
	return ctx, conn, cleanup
}

// expectFirstError reads exactly ONE frame and requires it to be the
// given error — a stray prompt before it (a gate that slipped below
// the first prompt step) must fail, not be skipped over.
func expectFirstError(t *testing.T, c *ws.Conn, want string) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	var out Outbound
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode %q: %v", data, err)
	}
	if out.Type != MsgError || out.Data["Text"] != want {
		t.Fatalf("first frame = %s %v, want %s %q", out.Type, out.Data, MsgError, want)
	}
}

// TestRegisterThrottleBlocksIPBeforePrompts: a blocked ip: key
// refuses /register with the established limiter copy as the FIRST
// frame — no MsgPrompt ever reaches the client (the gate sits before
// the first prompt step).
func TestRegisterThrottleBlocksIPBeforePrompts(t *testing.T) {
	lim := NewLimiter(2, 30*time.Second, time.Minute)
	ctx, c, cleanup := registerThrottleCtx(t, lim, "198.51.100.77")
	defer cleanup()

	// Trip the IP key (two failures = block at maxFails 2).
	lim.Fail("ip:198.51.100.77")
	lim.Fail("ip:198.51.100.77")

	ctx.Dispatch("/register alice", "")
	expectFirstError(t, c, "Too many failed attempts. Try again later.")
	// Blocked-before-prompts pin: nothing else — above all, no prompt.
	expectSilence(t, c, 150*time.Millisecond)
}

// TestRegisterThrottleBlocksAccountKeyBeforePrompts: the acct: key is
// wired the same way — a blocked account name is refused at entry
// even though the IP key is clear (key independence is pinned by
// TestLimiterKeysAreIndependent).
func TestRegisterThrottleBlocksAccountKeyBeforePrompts(t *testing.T) {
	lim := NewLimiter(2, 30*time.Second, time.Minute)
	ctx, c, cleanup := registerThrottleCtx(t, lim, "198.51.100.78")
	defer cleanup()

	lim.Fail("acct:alice")
	lim.Fail("acct:alice")

	ctx.Dispatch("/register alice", "")
	expectFirstError(t, c, "Too many failed attempts. Try again later.")
	expectSilence(t, c, 150*time.Millisecond)
}
