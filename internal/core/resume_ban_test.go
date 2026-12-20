/* Integration tests for task 096 (design/channel-ops §4 + owner
 * directive 19 Dec): the resume rejoin path is ban-checked — offline
 * bans (recorded after disconnect) no longer walk back in on
 * reconnect. Refused rooms surface "You are banned from <room>."
 * (Sev absent = alert) in 065's per-failure wire position and drop
 * from the token's stored set; partial restore and byte-identical
 * non-banned rejoins stand.
 *
 * HARNESS DISCIPLINE: TestMain shrinks readWait to 200ms package-
 * wide (server_keepalive_test.go) — a session idle through ANOTHER
 * user's bcrypt (~register/login) is reaped. These tests therefore
 * run strictly one live tclient at a time: each slow (bcrypt) phase
 * owns the wire alone, and short overlaps are join-fast-only.
 * Sessions retired after their job may reap freely — assertions only
 * ever depend on the durable store, the token registry, and the
 * session currently being driven.
 */
package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/core"
)

// expectStrict receives exactly ONE frame and requires its type —
// for wire-order assertions where expect()'s skip-until-match would
// hide a regression (a joined/error sneaking in before the reissue).
func (c *tclient) expectStrict(want string) core.Outbound {
	c.t.Helper()
	out := c.recv()
	if out.Type != want {
		c.t.Fatalf("frame = %s %v, want %s", out.Type, out.Data, want)
	}
	return out
}

// expectResumePreamble consumes the fixed resume header — login,
// status, "resumed" system line — strictly, in order.
func expectResumePreamble(c *tclient, name string) {
	c.t.Helper()
	if out := c.expectStrict(core.MsgLogin); out.Data["Name"] != name {
		c.t.Fatalf("resumed name = %q, want %q", out.Data["Name"], name)
	}
	c.expectStrict(core.MsgStatus)
	out := c.expectStrict(core.MsgMessage)
	if out.Data["Kind"] != "system" || !strings.Contains(out.Data["Text"], "resumed") {
		c.t.Fatalf("resumed line = %v", out.Data)
	}
}

// expectBanEvent scans for the room's system event line (094
// surfacing), skipping presence frames.
func expectBanEvent(c *tclient, want string) {
	c.t.Helper()
	for i := 0; i < 16; i++ {
		out := c.recv()
		if out.Type == core.MsgMessage && strings.Contains(out.Data["Text"], want) {
			return
		}
	}
	c.t.Fatalf("no system event containing %q", want)
}

// registerOnly drives /register to its confirmation (account
// created); the session's job ends there.
func registerOnly(c *tclient, name string) {
	c.t.Helper()
	c.send("/register " + name)
	c.replyToPrompt(name + "@example.com")
	c.replyToPrompt("hunter2-pass")
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); out.Data["Text"] == "" {
		c.t.Fatal("registration confirmation missing")
	}
}

// loginOnly drives /login for an ALREADY-REGISTERED account and
// returns the reissued account token (the token /join then adds
// rooms to).
func loginOnly(c *tclient, name string) string {
	c.t.Helper()
	c.send("/login " + name)
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); out.Data["Text"] == "" {
		c.t.Fatal("login welcome missing")
	}
	for i := 0; i < 8; i++ {
		out := c.recv()
		if out.Type == core.MsgResume {
			return out.Data["Token"]
		}
	}
	c.t.Fatal("no reissued resume token after /login")
	return ""
}

// registerLogin drives /register + /login in one session (the
// account's FIRST session) and returns the account token.
func registerLogin(c *tclient, name string) string {
	c.t.Helper()
	registerOnly(c, name)
	return loginOnly(c, name)
}

// joinRoom sends /join and consumes the ack.
func joinRoom(c *tclient, room string) {
	c.t.Helper()
	c.send("/join " + room)
	if out := c.expect(core.MsgJoined); out.Data["Room"] != room {
		c.t.Fatalf("joined = %v, want %s", out.Data, room)
	}
}

// TestResumeBannedAccountRefusedAndDropped: eve's account is banned
// while she is OFFLINE (094's known-account path — name-only
// record). Her resume rejoin of alpha is refused with the honest
// copy at alert default (Sev absent), the reissued token's room set
// lacks alpha, and a second reconnect does not re-attempt.
func TestResumeBannedAccountRefusedAndDropped(t *testing.T) {
	h := newHarness(t)

	// Phase 1: eve's account exists (register-only session).
	cR := h.dial(t)
	cR.firstResume()
	registerOnly(cR, "eve")
	cR.ws.Close()

	// Phase 2: alice registers, logs in, founds alpha; her session
	// retires — the durable founder record survives the GC.
	cA1 := h.dial(t)
	cA1.firstResume()
	registerLogin(cA1, "alice")
	joinRoom(cA1, "alpha")
	cA1.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 3: eve logs in, joins alpha on her account token, then
	// goes offline (token keeps alpha).
	cE := h.dial(t)
	cE.firstResume()
	tokE := loginOnly(cE, "eve")
	joinRoom(cE, "alpha")
	cE.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 4: alice returns on a fresh session and bans the
	// OFFLINE account (name-only record — findMember must miss).
	cA2 := h.dial(t)
	cA2.firstResume()
	loginOnly(cA2, "alice")
	joinRoom(cA2, "alpha")
	cA2.send("/ban eve")
	expectBanEvent(cA2, "eve was banned by alice")

	// Phase 5: eve resumes — preamble, then the refusal as the
	// VERY next frame (no joined for alpha), then the reissue last.
	cE2 := h.dial(t)
	cE2.firstResume()
	cE2.sendResume(tokE)
	expectResumePreamble(cE2, "eve")
	out := cE2.expectStrict(core.MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("refusal = %v", out.Data)
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("ban refusal carries Sev=%q — must stay default alert (absent)", sev)
	}
	reissue := cE2.expectStrict(core.MsgResume)
	e, ok := h.srv.Store.Tokens.Verify(reissue.Data["Token"])
	if !ok {
		t.Fatal("reissued token does not verify")
	}
	for _, r := range e.Rooms {
		if r == "alpha" {
			t.Fatalf("reissued token still holds banned room: %v", e.Rooms)
		}
	}

	// Phase 6: second reconnect with the reissued token — no
	// re-attempt: the frame after the preamble IS the reissue.
	cE3 := h.dial(t)
	cE3.firstResume()
	cE3.sendResume(reissue.Data["Token"])
	expectResumePreamble(cE3, "eve")
	cE3.expectStrict(core.MsgResume)
}

// TestResumeBannedIPRefusedAndDropped: a guest BAN records ONLY the
// IP (no account name). A DIFFERENT guest session on the same
// address — name path cannot match — is refused on resume via the
// IP path, dropped from the token set, and does not re-attempt.
func TestResumeBannedIPRefusedAndDropped(t *testing.T) {
	h := newHarness(t)

	// Phase 1: alice founds alpha, session retires.
	cA1 := h.dial(t)
	cA1.firstResume()
	registerLogin(cA1, "alice")
	joinRoom(cA1, "alpha")
	cA1.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 2: victim guest holds alpha on her token, offline.
	cV := h.dial(t)
	tokV, nameV := cV.firstResume()
	joinRoom(cV, "alpha")
	cV.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 3: founder returns; bait guest joins (fast overlap —
	// no bcrypt); the live guest ban records IP-only and ejects
	// the bait.
	cA2 := h.dial(t)
	cA2.firstResume()
	loginOnly(cA2, "alice")
	joinRoom(cA2, "alpha")
	cB := h.dial(t)
	_, nameB := cB.firstResume()
	joinRoom(cB, "alpha")
	cA2.send("/ban " + nameB)
	expectBanEvent(cA2, nameB+" was banned by alice")

	// Phase 4: victim resumes — name path misses (guest display,
	// empty name set), IP path refuses.
	cV2 := h.dial(t)
	cV2.firstResume()
	cV2.sendResume(tokV)
	expectResumePreamble(cV2, nameV)
	out := cV2.expectStrict(core.MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("IP-path refusal = %v", out.Data)
	}
	if sev, stamped := out.Data["Sev"]; stamped {
		t.Fatalf("ban refusal carries Sev=%q — must stay default alert (absent)", sev)
	}
	reissue := cV2.expectStrict(core.MsgResume)
	e, ok := h.srv.Store.Tokens.Verify(reissue.Data["Token"])
	if !ok {
		t.Fatal("reissued token does not verify")
	}
	for _, r := range e.Rooms {
		if r == "alpha" {
			t.Fatalf("reissued token still holds banned room: %v", e.Rooms)
		}
	}

	// Phase 5: second reconnect — no re-attempt.
	cV3 := h.dial(t)
	cV3.firstResume()
	cV3.sendResume(reissue.Data["Token"])
	expectResumePreamble(cV3, nameV)
	cV3.expectStrict(core.MsgResume)
}

// TestResumeBannedPartialRestoreMixed: one banned room among
// restorable ones — beta/gamma restore byte-identically in stored
// order, the ban refusal lands in 065's per-failure position (after
// joined acks, before reissue), no "Could not rejoin" notice
// appears, and the reissue is last.
func TestResumeBannedPartialRestoreMixed(t *testing.T) {
	h := newHarness(t)

	// Phases 1-2: account + founder setup, sessions retired.
	cR := h.dial(t)
	cR.firstResume()
	registerOnly(cR, "eve")
	cR.ws.Close()

	cA1 := h.dial(t)
	cA1.firstResume()
	registerLogin(cA1, "alice")
	joinRoom(cA1, "alpha")
	cA1.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 3: eve joins alpha, beta, gamma (stored join order),
	// then offline.
	cE := h.dial(t)
	cE.firstResume()
	tokE := loginOnly(cE, "eve")
	joinRoom(cE, "alpha")
	joinRoom(cE, "beta")
	joinRoom(cE, "gamma")
	cE.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 4: founder bans the offline account from alpha.
	cA2 := h.dial(t)
	cA2.firstResume()
	loginOnly(cA2, "alice")
	joinRoom(cA2, "alpha")
	cA2.send("/ban eve")
	expectBanEvent(cA2, "eve was banned by alice")

	// Phase 5: partial restore — beta/gamma joined in stored order
	// with byte-identical acks, refusal in the failure position,
	// reissue last.
	cE2 := h.dial(t)
	cE2.firstResume()
	cE2.sendResume(tokE)
	expectResumePreamble(cE2, "eve")

	var seq []string
	var reissueTok string
loop:
	for {
		out := cE2.recv()
		switch out.Type {
		case core.MsgJoined:
			// Byte-identical join ack: Data is exactly {Room}.
			if len(out.Data) != 1 || out.Data["Room"] == "" {
				t.Fatalf("joined frame Data = %v, want exactly {Room}", out.Data)
			}
			seq = append(seq, "joined:"+out.Data["Room"])
		case core.MsgError:
			seq = append(seq, "error:"+out.Data["Text"])
		case core.MsgResume: // reissue — last frame per wire order
			reissueTok = out.Data["Token"]
			break loop
		}
	}
	want := []string{
		"joined:beta",
		"joined:gamma",
		"error:You are banned from alpha.",
	}
	if len(seq) != len(want) {
		t.Fatalf("event sequence = %v, want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("event sequence = %v, want %v", seq, want)
		}
	}
	// The reissued token's room set is the restored membership —
	// exactly beta+gamma (guards the mid-iteration token-set drop
	// against corrupting the stored rooms).
	e, ok := h.srv.Store.Tokens.Verify(reissueTok)
	if !ok {
		t.Fatal("reissued token does not verify")
	}
	if len(e.Rooms) != 2 || e.Rooms[0] != "beta" || e.Rooms[1] != "gamma" {
		t.Fatalf("reissued token rooms = %v, want [beta gamma]", e.Rooms)
	}
}

// TestResumeBannedDurableAcrossEmptyRoom: the ban outlives room
// emptiness (owner amendment — durable records). With alpha GC'd to
// nothing, eve's resume is still refused against the store record,
// and the gate fires BEFORE Hub.Join — the dead room is not
// recreated by the refusal path.
func TestResumeBannedDurableAcrossEmptyRoom(t *testing.T) {
	h := newHarness(t)

	// Phases 1-3: account, founder, eve's membership — each
	// session retires before the next phase's slow work.
	cR := h.dial(t)
	cR.firstResume()
	registerOnly(cR, "eve")
	cR.ws.Close()

	cA1 := h.dial(t)
	cA1.firstResume()
	registerLogin(cA1, "alice")
	joinRoom(cA1, "alpha")
	cA1.ws.Close()
	time.Sleep(200 * time.Millisecond)

	cE := h.dial(t)
	cE.firstResume()
	tokE := loginOnly(cE, "eve")
	joinRoom(cE, "alpha")
	cE.ws.Close()
	time.Sleep(200 * time.Millisecond)

	// Phase 4: founder bans the offline account, then leaves —
	// alpha empties and GCs; the ban record stays (never
	// auto-pruned).
	cA2 := h.dial(t)
	cA2.firstResume()
	loginOnly(cA2, "alice")
	joinRoom(cA2, "alpha")
	cA2.send("/ban eve")
	expectBanEvent(cA2, "eve was banned by alice")
	cA2.ws.Close()
	time.Sleep(200 * time.Millisecond)
	if got := h.srv.Hub.RoomCount("alpha"); got != 0 {
		t.Fatalf("room count before resume = %d, want 0 (emptied)", got)
	}

	// Phase 5: resume — refused against the durable record; the
	// dead room stays dead (Hub.Join never ran for this session).
	cE2 := h.dial(t)
	cE2.firstResume()
	cE2.sendResume(tokE)
	expectResumePreamble(cE2, "eve")
	out := cE2.expectStrict(core.MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("durable refusal = %v", out.Data)
	}
	cE2.expectStrict(core.MsgResume)
	if got := h.srv.Hub.RoomCount("alpha"); got != 0 {
		t.Fatalf("room count after refused resume = %d, want 0 (gate before Join)", got)
	}
}
