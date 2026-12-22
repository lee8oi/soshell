/* Tests for sweep B6 (task 115): the resume verify-and-claim race —
 * two connections presenting the same token concurrently could both
 * pass Verify before either retired it, binding one identity twice.
 * VerifyAndClaim closes the window under one lock. Pins all three
 * directions: the deterministic single-flight unit (two goroutines,
 * exactly one claim), the wire contract (concurrent double-present ->
 * exactly one restore + one guest fallback), and the serial control
 * (reconnect-after-reissue still restores; the original stays dead).
 * The mint-failure release (Unclaim) is pinned by 107's
 * TestResumeCapDropsPresentedToken, which stays green unedited.
 */
package core

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// TestVerifyAndClaimSingleFlight: the deterministic core — two
// goroutines race one claim; exactly one wins, a third claim is
// refused while held, the ENTRY stays readable (claim != delete),
// and Unclaim (the mint-failure release) makes it claimable again.
func TestVerifyAndClaimSingleFlight(t *testing.T) {
	r := newTokenRegistry(nil) // no store: persist is a no-op
	tok, err := r.Mint("alice", true, []string{"alpha"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, ok := r.VerifyAndClaim(tok)
			results <- ok
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	wins := 0
	for ok := range results {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d claimers won, want exactly 1", wins)
	}

	// While claimed: a further claim fails...
	if _, ok := r.VerifyAndClaim(tok); ok {
		t.Fatal("third claim succeeded while held")
	}
	// ...but the ENTRY is untouched (claim != delete — RemoveRoom's
	// mint-failure drop pass and assertions keep working)...
	if _, ok := r.Verify(tok); !ok {
		t.Fatal("claim consumed the entry — must stay readable")
	}
	// ...and Unclaim (mint-failure path) releases the single-flight
	// lock without touching the entry: claimable again, still live.
	r.Unclaim(tok)
	if _, ok := r.VerifyAndClaim(tok); !ok {
		t.Fatal("claim after Unclaim failed")
	}
}

// resumeVerdict drains a connection that just presented a token until
// its verdict: refused (the guest-fallback error — returned first,
// the only frame) or restored (MsgLogin, then drained on to the
// trailing reissue frame). Returns verdict, refusal text, reissue.
func resumeVerdict(t *testing.T, c *ws.Conn) (verdict, text, reissue string) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 32; i++ {
		out, err := readOutbound(c)
		if err != nil {
			t.Fatalf("verdict read: %v", err)
		}
		switch out.Type {
		case MsgLogin:
			verdict = "restored"
		case MsgError:
			if strings.Contains(out.Data["Text"], "could not be restored") {
				return "refused", out.Data["Text"], ""
			}
		case MsgResume:
			if verdict == "restored" && reissue == "" {
				reissue = out.Data["Token"]
			}
		}
		if verdict == "restored" && reissue != "" {
			return verdict, "", reissue
		}
	}
	t.Fatal("no restore verdict")
	return
}

// TestConcurrentDoublePresentSingleWinner: the wire contract — two
// fresh connections present the SAME token simultaneously; exactly
// one binds the identity (and captures its reissue), the other gets
// the byte-identical guest-fallback refusal. The original token is
// dead afterwards; the winner's reissue verifies.
func TestConcurrentDoublePresentSingleWinner(t *testing.T) {
	srv, url := keepaliveServer(t)

	// Session 1 mints the contested token, then drops (session death
	// never deletes tokens).
	c1, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	first := expectWire(t, c1, MsgResume)
	tok, guest := first.Data["Token"], first.Data["Name"]
	c1.Close()

	c2, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	c3, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 3: %v", err)
	}
	defer c3.Close()
	expectWire(t, c2, MsgResume) // each rival's own connect mint
	expectWire(t, c3, MsgResume)

	// Present simultaneously (pre-marshaled payload; no t.Fatal from
	// goroutines).
	payload, err := json.Marshal(Inbound{Type: "resume",
		Data: map[string]string{"Token": tok}})
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, cc := range []*ws.Conn{c2, c3} {
		cc := cc
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- ws.ClientSendMessage(cc, string(payload))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent send: %v", err)
		}
	}

	v2, text2, reissue2 := resumeVerdict(t, c2)
	v3, text3, reissue3 := resumeVerdict(t, c3)
	restored, refused := 0, 0
	var loserText, reissue string
	for _, v := range []string{v2, v3} {
		if v == "restored" {
			restored++
		} else {
			refused++
		}
	}
	if restored != 1 || refused != 1 {
		t.Fatalf("verdicts = %s/%s, want exactly one restored + one refused", v2, v3)
	}
	if text2 != "" {
		loserText = text2
	} else {
		loserText = text3
	}
	if loserText != "Session could not be restored; connecting as guest." {
		t.Fatalf("loser refusal = %q", loserText)
	}
	if reissue2 != "" {
		reissue = reissue2
	} else {
		reissue = reissue3
	}
	if reissue == "" {
		t.Fatal("winner never captured its reissue")
	}

	// Original token dead (retired by the winner), reissue live,
	// exactly one live token under the contested identity.
	if _, ok := srv.Store.Tokens.Verify(tok); ok {
		t.Fatal("contested token survived the winning resume")
	}
	if _, ok := srv.Store.Tokens.Verify(reissue); !ok {
		t.Fatal("winner's reissue does not verify")
	}
	if n := liveTokenCount(srv, guest); n != 1 {
		t.Fatalf("live tokens for %s = %d, want 1 (the reissue)", guest, n)
	}
}

// TestSerialReconnectAfterReissueControl: the control the task asks
// for — after a resume reissues, a LATER connection presenting the
// reissue restores normally (the claim never leaks into sequential
// flows), while the original token stays dead and unclaimable-as-live.
func TestSerialReconnectAfterReissueControl(t *testing.T) {
	srv, url := keepaliveServer(t)

	c1, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	tok := expectWire(t, c1, MsgResume).Data["Token"]
	c1.Close()

	// Serial resume #1: restore + reissue.
	c2, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	expectWire(t, c2, MsgResume)
	sendResumeToken(t, c2, tok)
	login := expectWire(t, c2, MsgLogin)
	name := login.Data["Name"]
	expectWire(t, c2, MsgStatus)
	res := expectWire(t, c2, MsgMessage)
	if !strings.Contains(res.Data["Text"], "resumed") {
		t.Fatalf("resumed line = %v", res.Data)
	}
	tok2 := expectWire(t, c2, MsgResume).Data["Token"]
	c2.Close()

	// Control: a fresh connection presents the REISSUE — restores.
	c3, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 3: %v", err)
	}
	defer c3.Close()
	expectWire(t, c3, MsgResume)
	sendResumeToken(t, c3, tok2)
	if out := expectWire(t, c3, MsgLogin); out.Data["Name"] != name {
		t.Fatalf("reissue resume name = %q, want %q", out.Data["Name"], name)
	}

	// The ORIGINAL token stays dead (retired by resume #1).
	c4, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 4: %v", err)
	}
	defer c4.Close()
	expectWire(t, c4, MsgResume)
	sendResumeToken(t, c4, tok)
	out := expectWire(t, c4, MsgError)
	if !strings.Contains(out.Data["Text"], "could not be restored") {
		t.Fatalf("original-token present = %v, want the guest fallback", out.Data)
	}

	if _, ok := srv.Store.Tokens.Verify(tok); ok {
		t.Fatal("original token live after retirement")
	}
	if n := liveTokenCount(srv, name); n != 1 {
		t.Fatalf("live tokens for %s = %d, want 1", name, n)
	}
}
