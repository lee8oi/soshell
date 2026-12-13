/* In-package regression coverage for the resume reissue fix (item 30):
 * restore previously retired the session's connect-mint (the token the
 * client had just stored as the latest resume frame) without deleting
 * the presented token or reissuing — the client held a dead token and
 * resume worked exactly once per identity, promoting a fresh guest
 * every later cycle while the registry accumulated garbage. These
 * tests walk connect -> resume -> disconnect -> re-resume TWICE and
 * assert identity stability, no rejection notice, and exactly one
 * live token per identity after each cycle.
 *
 * The wire client drives the full public API here (ServeWS), unlike
 * disconnect_orphan_test.go which builds session state directly; both
 * live in-package because they need registry/store internals.
 */
package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/ws"
)

// liveTokenCount counts live registry entries for the identity.
func liveTokenCount(srv *Server, name string) int {
	n := 0
	srv.Store.Tokens.mu.Lock()
	defer srv.Store.Tokens.mu.Unlock()
	for _, e := range srv.Store.Tokens.entries {
		if e.Name == name {
			n++
		}
	}
	return n
}

// sendLine writes one bare text line; sendResumeToken presents a
// resume envelope.
func sendLine(t *testing.T, c *ws.Conn, line string) {
	t.Helper()
	if err := ws.ClientSendMessage(c, line); err != nil {
		t.Fatalf("send %q: %v", line, err)
	}
}

func sendResumeToken(t *testing.T, c *ws.Conn, token string) {
	t.Helper()
	b, _ := json.Marshal(Inbound{Type: "resume", Data: map[string]string{"Token": token}})
	sendLine(t, c, string(b))
}

// readOutbound reads one frame and decodes it (skipping undecodable
// ones via a zero Outbound with no error — data frames here are
// always JSON envelopes).
func readOutbound(c *ws.Conn) (Outbound, error) {
	_, data, err := c.ReadMessage()
	if err != nil {
		return Outbound{}, err
	}
	var out Outbound
	if json.Unmarshal(data, &out) != nil {
		return Outbound{}, nil
	}
	return out, nil
}

// expectWire reads frames until one of type want arrives.
func expectWire(t *testing.T, c *ws.Conn, want string) Outbound {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 32; i++ {
		out, err := readOutbound(c)
		if err != nil {
			t.Fatalf("expect %s: %v", want, err)
		}
		if out.Type == want {
			return out
		}
	}
	t.Fatalf("no %s frame within 32 messages", want)
	return Outbound{}
}

// TestResumeSurvivesRepeatedCycles: connect, join a room, then TWO
// full drop/resume cycles. Identity must be identical every time, no
// "could not be restored" notice may ever arrive, and the registry
// must hold exactly one live token for the identity after each
// cycle (both the first-generation presented token and the fresh
// session's connect-mint retire on each restore).
func TestResumeSurvivesRepeatedCycles(t *testing.T) {
	store, err := OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &Server{Hub: NewHub(), Store: store}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeWS(w, r)
	}))
	t.Cleanup(ts.Close)
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	c, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	first := expectWire(t, c, MsgResume)
	name := first.Data["Name"]

	sendLine(t, c, "/connect general")
	expectWire(t, c, MsgJoined)

	// Two consecutive resume cycles using the token the previous
	// restore reissued (the LAST resume frame seen, mirroring the
	// client's store-the-latest semantics).
	tok := first.Data["Token"]
	for cycle := 1; cycle <= 2; cycle++ {
		c.Close() // drop the connection (e.g. F5)

		c2, err := ws.ClientDial(url, 3*time.Second)
		if err != nil {
			t.Fatalf("cycle %d dial: %v", cycle, err)
		}
		defer c2.Close()
		// Consume the fresh session's connect-mint frame, then present
		// the previous token.
		connectMint := expectWire(t, c2, MsgResume)
		sendResumeToken(t, c2, tok)

		login := expectWire(t, c2, MsgLogin)
		if login.Data["Name"] != name {
			t.Fatalf("cycle %d identity = %q, want %q", cycle, login.Data["Name"], name)
		}
		// Read the rest of the restore flow (resumed line, joined,
		// reissue) with a grace deadline; the LAST resume frame is the
		// valid reissued token.
		c2.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
		var reissued Outbound
		sawNotice := false
		for {
			out, err := readOutbound(c2)
			if err != nil {
				break // grace deadline: restore flow drained
			}
			switch out.Type {
			case MsgResume:
				reissued = out
			case MsgError:
				if strings.Contains(out.Data["Text"], "could not be restored") {
					sawNotice = true
				}
			}
		}
		if sawNotice {
			t.Fatalf("cycle %d: rejection notice after successful restore", cycle)
		}
		if reissued.Type != MsgResume || reissued.Data["Token"] == "" ||
			reissued.Data["Token"] == tok || reissued.Data["Token"] == connectMint.Data["Token"] {
			t.Fatalf("cycle %d: no reissued token distinct from presented/connect-mint: %+v", cycle, reissued.Data)
		}
		if n := liveTokenCount(srv, name); n != 1 {
			t.Fatalf("cycle %d: %d live tokens for %s, want 1", cycle, n, name)
		}
		tok = reissued.Data["Token"]
		c = c2
	}
}
