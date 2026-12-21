/* Tests for security sweep B7 (token hygiene, EXPLOITABLE before this
 * change): a session could hold MULTIPLE live tokens — the connect
 * mint outlived a /login reissue and /logout's delete of the current
 * token left the predecessor resumable for the 7-day sliding TTL.
 * issueResumeToken now retires the previous token after a successful
 * mint (caller-owned deletion; Mint itself still replaces nothing).
 * These tests pin: (1) post-login the connect token is gone, the
 * reissue is live, and a resume with the dead token falls back to
 * guest; (2) the resume -> /login chain stays single-live at every
 * step with no double-delete; (3) a failed mint keeps the old token
 * bound and live.
 */
package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// b7Answer waits for one prompt and answers it (package-core twin of
// the wire suite's replyToPrompt).
func b7Answer(t *testing.T, c *ws.Conn, answer string) {
	t.Helper()
	expectWire(t, c, MsgPrompt)
	sendLine(t, c, answer)
}

// b7Register drives /register to its confirmation frame.
func b7Register(t *testing.T, c *ws.Conn, name string) {
	t.Helper()
	sendLine(t, c, "/register "+name)
	b7Answer(t, c, name+"@example.com")
	b7Answer(t, c, "hunter2-pass")
	b7Answer(t, c, "hunter2-pass")
	expectWire(t, c, MsgMessage)
}

// b7Login drives /login for an already-registered account and returns
// the reissued token (the MsgResume frame after the welcome).
func b7Login(t *testing.T, c *ws.Conn, name string) string {
	t.Helper()
	sendLine(t, c, "/login "+name)
	b7Answer(t, c, "hunter2-pass")
	expectWire(t, c, MsgMessage) // welcome (status/login frames skipped)
	return expectWire(t, c, MsgResume).Data["Token"]
}

// TestLoginRetiresConnectToken: the connect mint is this session's
// ONE token until /login retires it — post-login the old token no
// longer verifies or resumes, the reissue does, and exactly one live
// token remains per identity. The connect path itself issues exactly
// once (no second mint frame on a fresh session).
func TestLoginRetiresConnectToken(t *testing.T) {
	srv, url := keepaliveServer(t)
	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	first := expectWire(t, c, MsgResume)
	guestTok, guestName := first.Data["Token"], first.Data["Name"]

	// Connect issues exactly ONE token: no second resume frame ever
	// follows on an untouched session (each connection = a single
	// issueResumeToken call; a re-issue would enqueue another frame).
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, data, err := c.ReadMessage(); err == nil {
		t.Fatalf("unexpected frame after the connect mint: %s", data)
	}
	if n := liveTokenCount(srv, guestName); n != 1 {
		t.Fatalf("after connect: %d live tokens for %s, want 1", n, guestName)
	}

	// Pre-login: the connect mint is live — the token /login must
	// retire.
	if _, ok := srv.Store.Tokens.Verify(guestTok); !ok {
		t.Fatal("connect mint missing before /login")
	}

	b7Register(t, c, "alice")
	acctTok := b7Login(t, c, "alice")

	// THE pin: the orphan is gone, the reissue is live, counts exact.
	if _, ok := srv.Store.Tokens.Verify(guestTok); ok {
		t.Fatal("connect token survived /login (orphan still resumable)")
	}
	if _, ok := srv.Store.Tokens.Verify(acctTok); !ok {
		t.Fatal("reissued token does not verify")
	}
	if n := liveTokenCount(srv, guestName); n != 0 {
		t.Fatalf("after /login: %d live tokens for the old guest name, want 0", n)
	}
	if n := liveTokenCount(srv, "alice"); n != 1 {
		t.Fatalf("after /login: %d live tokens for alice, want 1", n)
	}

	// Fallback: resuming with the dead token refuses honestly and
	// lands as guest (the error path, not a silent accept).
	c2, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	expectWire(t, c2, MsgResume) // fresh session's own connect mint
	sendResumeToken(t, c2, guestTok)
	out := expectWire(t, c2, MsgError)
	if !strings.Contains(out.Data["Text"], "could not be restored") ||
		!strings.Contains(out.Data["Text"], "guest") {
		t.Fatalf("dead-token resume = %v, want the guest fallback refusal", out.Data)
	}
}

// TestResumeThenLoginKeepsSingleToken: the chain from the task's
// cautions — session A logs in (T2), session B connects (T3) and
// resumes with T2 (handleResume retires T2+T3, mints T4), then /login
// on B (issueResumeToken retires T4, mints T5). Every step leaves
// exactly one live token, and the two retirement sites never delete
// the same token twice (each owns its own predecessors).
func TestResumeThenLoginKeepsSingleToken(t *testing.T) {
	srv, url := keepaliveServer(t)

	// Session A: register + login alice → the account token.
	c1, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	guest1 := expectWire(t, c1, MsgResume).Data["Token"]
	b7Register(t, c1, "alice")
	acctTok := b7Login(t, c1, "alice")
	c1.Close()

	// Session B: fresh connect mint, resume with A's account token.
	c2, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	guest2 := expectWire(t, c2, MsgResume).Data["Token"]
	sendResumeToken(t, c2, acctTok)
	expectWire(t, c2, MsgLogin)
	expectWire(t, c2, MsgStatus)
	res := expectWire(t, c2, MsgMessage)
	if !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}
	tok4 := expectWire(t, c2, MsgResume).Data["Token"] // handleResume reissue

	// handleResume's own retirement: presented T2 and connect-mint T3
	// are gone; T4 is the only live account token.
	if _, ok := srv.Store.Tokens.Verify(acctTok); ok {
		t.Fatal("presented token survived a successful resume")
	}
	if _, ok := srv.Store.Tokens.Verify(guest2); ok {
		t.Fatal("connect mint survived a successful resume")
	}

	// /login on the resumed session: issueResumeToken retires T4
	// (its own predecessor) and mints T5 — no overlap with the two
	// tokens handleResume already deleted.
	tok5 := b7Login(t, c2, "alice")
	if _, ok := srv.Store.Tokens.Verify(tok4); ok {
		t.Fatal("pre-login token survived /login on the resumed session")
	}
	if _, ok := srv.Store.Tokens.Verify(tok5); !ok {
		t.Fatal("final reissued token does not verify")
	}
	if n := liveTokenCount(srv, "alice"); n != 1 {
		t.Fatalf("chain end: %d live tokens for alice, want 1", n)
	}
	if n := liveTokenCount(srv, guest1); n != 0 {
		t.Fatalf("chain end: %d live tokens for session A's guest name, want 0", n)
	}
	if n := liveTokenCount(srv, guest2); n != 0 {
		t.Fatalf("chain end: %d live tokens for session B's guest name, want 0", n)
	}
}

// TestIssueResumeTokenKeepsOldTokenOnMintFailure: forced persist
// failure (data dir read-only, chmod restored LIFO before TempDir
// cleanup) — the mint fails, so the old token must stay bound to the
// session AND live in the registry (a live token beats a dead one),
// and no frame is enqueued (the nil conn is never touched).
func TestIssueResumeTokenKeepsOldTokenOnMintFailure(t *testing.T) {
	dir := t.TempDir()
	// Registered AFTER TempDir's own cleanup: cleanups run LIFO, so
	// the mode is restored before the framework removes the tree.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	store, err := OpenUserStore(filepath.Join(dir, "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}

	// A live session bound to its current token (the shape after
	// connect or /login).
	sess := NewSession(nil, NewGuest())
	tok, err := store.Tokens.Mint("guest", false, nil)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	sess.setResumeToken(tok)

	// Kill persistence: the next mint's persist fails.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	sess.issueResumeToken(store.Tokens) // best-effort: fails, no frame, no retire

	if got := sess.resumeTokenOf(); got != tok {
		t.Fatalf("session token = %q, want the old %q retained", got, tok)
	}
	if _, ok := store.Tokens.Verify(tok); !ok {
		t.Fatal("old token retired despite the mint failure")
	}
}
