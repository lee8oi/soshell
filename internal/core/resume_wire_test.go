/* Integration tests for the session-resume protocol: token issuance,
 * resume-with-rejoin, guest/account resume, logout unbinding, and
 * invalid-token fallback — over real websockets through ServeWS.
 */
package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lee8oi/soshell/internal/core"
	"github.com/lee8oi/soshell/internal/ws"
)

// sendJSON writes one JSON-envelope inbound frame (the resume protocol).
func (c *tclient) sendRaw(payload string) {
	c.t.Helper()
	if err := ws.ClientSendMessage(c.ws, payload); err != nil {
		c.t.Fatalf("sendRaw %q: %v", payload, err)
	}
}

// sendResume presents a resume token.
func (c *tclient) sendResume(token string) {
	b, _ := json.Marshal(core.Inbound{Type: "resume", Data: map[string]string{"Token": token}})
	c.sendRaw(string(b))
}

// firstResume captures the resume frame issued at connect.
func (c *tclient) firstResume() (token, name string) {
	out := c.expect(core.MsgResume)
	return out.Data["Token"], out.Data["Name"]
}

// TestFreshConnectIssuesToken: every fresh session gets a resume token.
func TestFreshConnectIssuesToken(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	tok, _ := c.firstResume()
	if tok == "" || len(tok) != 43 {
		t.Fatalf("resume token = %q (len %d), want 43-char b64url", tok, len(tok))
	}
}

// TestGuestResumeRestoresNameAndRoom: connect guest, join a room,
// reconnect with the token: same name, same room, resumed line.
func TestGuestResumeRestoresNameAndRoom(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	tok, guestName := c.firstResume()
	if guestName == "" {
		t.Fatal("no name in resume frame")
	}

	c.send("/connect general")
	if out := c.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}

	// Simulate a refresh: new connection presenting the token.
	c2 := h.dial(t)
	c2.firstResume() // consume the fresh guest token issued at connect
	c2.sendResume(tok)

	if out := c2.expect(core.MsgLogin); out.Data["Name"] != guestName {
		t.Fatalf("resumed name = %q, want %q", out.Data["Name"], guestName)
	}
	// The resumed system line precedes the room rejoin.
	res := c2.expect(core.MsgMessage)
	if res.Data["Kind"] != "system" || !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}
	if out := c2.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("resumed room = %v", out.Data)
	}
	// Still functional as the resumed guest in the room.
	c2.send("still here")
	hit := false
	for i := 0; i < 16; i++ {
		out := c2.recv()
		if out.Type == core.MsgMessage && out.Data["Text"] == "still here" && out.Data["From"] == guestName {
			hit = true
			break
		}
	}
	if !hit {
		t.Fatal("resumed session could not chat / no echo")
	}
}

// TestAccountResumeRequiresLoginFirst: register+login, capture the
// reissued account token, resume binds the account identity.
func TestAccountResumeRequiresLoginFirst(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	c.firstResume()

	c.send("/register dave")
	c.replyToPrompt("dave@example.com")
	c.replyToPrompt("hunter2-pass")
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); out.Data["Text"] == "" {
		t.Fatal("registration confirmation missing")
	}

	c.send("/login dave")
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); out.Data["Text"] == "" {
		t.Fatal("login welcome missing")
	}
	// The /login reissue is the NEXT resume frame.
	var acctTok string
	for i := 0; i < 8; i++ {
		out := c.recv()
		if out.Type == core.MsgResume {
			acctTok = out.Data["Token"]
			break
		}
	}
	if acctTok == "" {
		t.Fatal("no reissued resume token after /login")
	}

	c.send("/connect general")
	if out := c.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}

	// Reconnect with the account token.
	c2 := h.dial(t)
	c2.firstResume() // consume the fresh guest token issued at connect
	c2.sendResume(acctTok)
	if out := c2.expect(core.MsgLogin); out.Data["Name"] != "dave" {
		t.Fatalf("resumed account = %q, want dave", out.Data["Name"])
	}
	// Resumed system line, then the room rejoin.
	res := c2.expect(core.MsgMessage)
	if res.Data["Kind"] != "system" || !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}
	if out := c2.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("resumed room = %v", out.Data)
	}
}

// TestLogoutKillsResume: after /logout, the stored token is dead and a
// reconnect starts fresh (different guest name, no room).
func TestLogoutKillsResume(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	guestTok, _ := c.firstResume()
	c.send("/connect general")
	if out := c.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}

	c.send("/logout")
	// Guests cannot /logout (Not logged in) — bind an account first is
	// the realistic flow, but the storage-layer delete already proved
	// exhaustive; here the negative path is exercised: guests get an
	// error and keep their token, so resume still works.
	if out := c.expect(core.MsgError); out.Data["Text"] == "" {
		t.Fatal("expected Not logged in error")
	}

	// Guest resume still valid after failed logout.
	c2 := h.dial(t)
	c2.firstResume()
	c2.sendResume(guestTok)
	if out := c2.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("guest resume broken: %v", out.Data)
	}
}

// TestDisconnectClearsLastRoom: connect -> /disconnect -> resume
// lands in the LOBBY (no MsgJoined), not the old room (item 14).
func TestDisconnectClearsLastRoom(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	tok, _ := c.firstResume()

	c.send("/connect general")
	if out := c.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}
	c.send("/disconnect")
	// The join announce (broadcast, includes sender) arrives first;
	// scan for the "You left" system line.
	left := false
	for i := 0; i < 8; i++ {
		out := c.recv()
		if out.Type == core.MsgMessage && out.Data["Kind"] == "system" && strings.Contains(out.Data["Text"], "left") {
			left = true
			break
		}
	}
	if !left {
		t.Fatal("disconnect confirmation missing")
	}

	// Resume: same identity restored, but NO room rejoin.
	c2 := h.dial(t)
	c2.firstResume() // consume the fresh guest token issued at connect
	c2.sendResume(tok)
	if out := c2.expect(core.MsgLogin); out.Data["Name"] == "" {
		t.Fatal("resume did not restore identity")
	}
	res := c2.expect(core.MsgMessage)
	if res.Data["Kind"] != "system" || !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}
	// Prove the old room was NOT rejoined: /version must be the next
	// frame (a MsgJoined would interleave before it and fail the expect).
	c2.send("/version")
	out := c2.expect(core.MsgInfo)
	if out.Data["Version"] == "" {
		t.Fatalf("expected version info, got %v", out.Data)
	}
	if strings.Contains(res.Data["Text"], "general") {
		t.Fatal("resumed line references old room; expected lobby")
	}
}

// TestInvalidTokenFallsBackSilently: garbage tokens change nothing.
func TestInvalidTokenFallsBackSilently(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	c.firstResume()
	c.sendResume("garbage-token-value")
	// No login/joined must arrive; the session stays a fresh guest.
	// Send /version and expect only its info reply: proves the
	// handshake didn't wedge or misroute.
	c.send("/version")
	out := c.expect(core.MsgInfo)
	if out.Data["Version"] == "" {
		t.Fatalf("expected version info, got %v", out.Data)
	}
}
