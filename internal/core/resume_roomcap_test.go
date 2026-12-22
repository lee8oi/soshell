/* Tests for security sweep B5 (resume room-cap, EXPLOITABLE before
 * this change): handleResume joined every token room via the total
 * Hub.Join with no MaxRooms check, so a resume presented while the
 * session already held rooms could chain tokens into N x 8
 * memberships (and the replacement mint froze the inflated set).
 * The gate lives at the resume call site (never inside Hub.Join),
 * checks the LIVE count, tolerates already-held rooms, and shares
 * the deferred token-drop pass with the 096 ban gate.
 */
package core_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/core"
)

var (
	b5Rooms1 = []string{"r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8"}
	b5Rooms2 = []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8"}
)

// joinRooms drives /join for each room, consuming the acks.
func joinRooms(c *tclient, rooms []string) {
	c.t.Helper()
	for _, rm := range rooms {
		c.send("/join " + rm)
		if out := c.expect(core.MsgJoined); out.Data["Room"] != rm {
			c.t.Fatalf("joined = %v, want %s", out.Data, rm)
		}
	}
}

// TestResumeRoomCapHolds: the chain-attack sequence — a LIVE session
// holds MaxRooms memberships, then presents a second token listing
// eight OTHER rooms on the same connection. Every over-cap room is
// skipped with a notice-severity "(room limit)" line (never alert),
// no joined acks leak, the reissued token matches the session's
// real membership exactly, and a later resume with that reissue
// restores cleanly with zero notices.
func TestResumeRoomCapHolds(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	c.firstResume()

	joinRooms(c, b5Rooms1)

	// The attack payload: a fresh token whose stored set is eight
	// rooms the session does NOT hold.
	tok2, err := h.srv.Store.Tokens.Mint("attacker", false, b5Rooms2)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// Same live connection presents the resume (the resume path is
	// reachable any time — no disconnect needed).
	c.sendResume(tok2)

	// Preamble: login, status, resumed line (queued self-userjoins
	// from the eight joins are skipped by expect).
	if out := c.expect(core.MsgLogin); out.Data["Name"] != "attacker" {
		t.Fatalf("resumed name = %q", out.Data["Name"])
	}
	c.expect(core.MsgStatus)
	res := c.expect(core.MsgMessage)
	if !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}

	// Collect until the reissue: zero joined acks, eight cap
	// notices with notice severity (090 discipline), reissue last.
	var joined []string
	var notices, sevs []string
	var reissueTok string
loop:
	for {
		out := c.recv()
		switch out.Type {
		case core.MsgJoined:
			joined = append(joined, out.Data["Room"])
		case core.MsgError:
			notices = append(notices, out.Data["Text"])
			sevs = append(sevs, out.Data["Sev"])
		case core.MsgResume:
			reissueTok = out.Data["Token"]
			break loop
		}
	}
	if len(joined) != 0 {
		t.Fatalf("over-cap rooms produced joined acks: %v", joined)
	}
	if len(notices) != len(b5Rooms2) {
		t.Fatalf("notices = %d (%v), want %d", len(notices), notices, len(b5Rooms2))
	}
	for i, n := range notices {
		want := "Could not rejoin " + b5Rooms2[i] + " (room limit)."
		if n != want {
			t.Fatalf("notice[%d] = %q, want %q", i, n, want)
		}
		if sevs[i] != "notice" {
			t.Fatalf("notice[%d] Sev = %q, want notice (never alert)", i, sevs[i])
		}
	}

	// Reissued token: exactly the session's real membership, in
	// join order — no s-room leaked into the mint (mint copies the
	// LIVE room set).
	e, ok := h.srv.Store.Tokens.Verify(reissueTok)
	if !ok {
		t.Fatal("reissued token does not verify")
	}
	if len(e.Rooms) != len(b5Rooms1) {
		t.Fatalf("reissue rooms = %v, want %v", e.Rooms, b5Rooms1)
	}
	for i, rm := range b5Rooms1 {
		if e.Rooms[i] != rm {
			t.Fatalf("reissue rooms = %v, want %v", e.Rooms, b5Rooms1)
		}
	}
	// The presented token was retired on this success path (drop
	// loop + Delete together guarantee no re-attempt); the direct
	// RemoveRoom proof — presented token surviving with its dropped
	// set — is TestResumeCapDropsPresentedToken's mint-failure path.
	if _, still := h.srv.Store.Tokens.Verify(tok2); still {
		t.Fatal("presented token survived a successful resume")
	}

	// A later resume with the reissue restores exactly the eight
	// rooms, zero cap notices.
	c2 := h.dial(t)
	c2.firstResume()
	c2.sendResume(reissueTok)
	if out := c2.expect(core.MsgLogin); out.Data["Name"] != "attacker" {
		t.Fatalf("second resumed name = %q", out.Data["Name"])
	}
	var joined2 []string
	var notices2 int
loop2:
	for {
		out := c2.recv()
		switch out.Type {
		case core.MsgJoined:
			joined2 = append(joined2, out.Data["Room"])
		case core.MsgError:
			notices2++
		case core.MsgResume:
			break loop2
		}
	}
	if len(joined2) != len(b5Rooms1) || notices2 != 0 {
		t.Fatalf("second resume: joined=%v notices=%d, want %d rooms and 0 notices",
			joined2, notices2, len(b5Rooms1))
	}
	for i, rm := range b5Rooms1 {
		if joined2[i] != rm {
			t.Fatalf("second resume joined = %v, want %v", joined2, b5Rooms1)
		}
	}
}

// TestResumeCapDropsPresentedToken: forced mint failure (the data
// directory goes read-only, so the replacement persist fails) keeps
// the presented token bound — the mint-failure fallback the
// deferred drop exists for — making the token-set drop directly
// observable: after the capped resume the presented token verifies
// with ZERO rooms. The session's real memberships are untouched.
func TestResumeCapDropsPresentedToken(t *testing.T) {
	dir := t.TempDir()
	// Registered AFTER TempDir's own cleanup: cleanups run LIFO,
	// so the mode is restored before the framework removes the tree.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	store, err := core.OpenUserStore(filepath.Join(dir, "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &core.Server{Hub: core.NewHub(), Store: store}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeWS(w, r)
	}))
	t.Cleanup(ts.Close)
	h := &harness{srv: srv, ts: ts}

	c := h.dial(t)
	c.firstResume()
	joinRooms(c, b5Rooms1)

	tok2, err := store.Tokens.Mint("attacker", false, b5Rooms2)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// Kill persistence: the replacement mint will fail, the
	// presented token stays bound (handleResume's documented
	// mint-failure path), and the deferred RemoveRoom pass is
	// the only thing that changed its stored set.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	c.sendResume(tok2)
	if out := c.expect(core.MsgLogin); out.Data["Name"] != "attacker" {
		t.Fatalf("resumed name = %q", out.Data["Name"])
	}
	c.expect(core.MsgStatus)
	c.expect(core.MsgMessage)
	for i := 0; i < len(b5Rooms2); i++ {
		out := c.expect(core.MsgError)
		if !strings.HasSuffix(out.Data["Text"], " (room limit).") {
			t.Fatalf("notice = %q", out.Data["Text"])
		}
		if out.Data["Sev"] != "notice" {
			t.Fatalf("notice Sev = %q, want notice", out.Data["Sev"])
		}
	}
	// Mint failed → no reissue frame follows the notices: any
	// further frame within the window would be one.
	c.ws.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			break // quiet — the reissue never came
		}
		t.Fatalf("unexpected frame after capped notices: %s", data)
	}

	// THE drop proof: presented token still verifies (never
	// deleted) with every over-cap room removed.
	e, ok := store.Tokens.Verify(tok2)
	if !ok {
		t.Fatal("presented token should survive the mint failure")
	}
	if len(e.Rooms) != 0 {
		t.Fatalf("presented token rooms = %v, want empty (all dropped)", e.Rooms)
	}

	// F4 pin (implementation audit): the mint-failure resume ran
	// handleResume's else-branch Unclaim — the single-flight claim
	// taken by VerifyAndClaim at resume entry must be released, so
	// a LATER present of this live token still restores (Verify
	// above ignores claims and cannot see a stranded one). If the
	// else-branch regressed, the claim would stay set here and this
	// call — the first genuine post-resume present — must fail.
	if _, ok := store.Tokens.VerifyAndClaim(tok2); !ok {
		t.Fatal("claim stranded by the mint-failure resume: VerifyAndClaim refused a live token")
	}

	// The session's real eight memberships survived the capped
	// resume (Hub.Join was never called for the s-rooms; the
	// r-rooms were joined before the gate existed in this flow).
	c.send("/who r1")
	out := c.expect(core.MsgInfo)
	if !strings.Contains(out.Data["In room"], "attacker") {
		t.Fatalf("membership lost: %v", out.Data)
	}
}
