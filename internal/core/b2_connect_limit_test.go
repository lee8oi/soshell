/* Tests for security sweep B2 (connect/mint storm): (1) a per-IP
 * connect floor rejects socket churn BEFORE ws.Upgrade — no session,
 * no token mint, no store persist; (2) the token registry is
 * bounded — Mint evicts the soonest-expiring entry at the cap so
 * the 7-day-TTL map cannot grow without bound.
 */
package core

import (
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// tokenCount reads the registry's live entry count under its lock.
func tokenCount(reg *TokenRegistry) int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.entries)
}

// waitForTokens polls until the registry holds exactly n entries
// (connect mints run asynchronously after the handshake).
func waitForTokens(t *testing.T, reg *TokenRegistry, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if tokenCount(reg) == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("token count = %d, never reached %d", tokenCount(reg), n)
}

// TestConnectFloorRejectsChurn: with burst 2 from one address, the
// first two upgrades succeed (two tokens minted), the third is
// rejected at the HTTP layer — and the rejection mints NOTHING
// (count stays at 2): the gate sits before ws.Upgrade, so a refused
// churn attempt never reaches the session/mint/persist path.
func TestConnectFloorRejectsChurn(t *testing.T) {
	srv, url := keepaliveServer(t)
	// Explicit instance (own address bucket, no refill in-test) —
	// set before the first dial.
	srv.ConnectLimiter = NewConnectLimiter(2, time.Hour)

	c1, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	defer c1.Close()
	c2, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	waitForTokens(t, srv.Store.Tokens, 2)

	// Third dial from the same address: rejected at the gate.
	if c3, err := ws.ClientDial(url, 3*time.Second); err == nil {
		c3.Close()
		t.Fatal("3rd connect from the same IP was not limited")
	}
	// The rejection never reached the mint path: still two tokens.
	time.Sleep(100 * time.Millisecond)
	if got := tokenCount(srv.Store.Tokens); got != 2 {
		t.Fatalf("token count after rejection = %d, want 2 (no mint on refuse)", got)
	}
}

// TestMintBoundsRegistry: at the entry cap Mint evicts the
// SOONEST-EXPIRING entry in the same critical section as the insert
// — a fresh token survives, the stalest one is gone, and the map
// never exceeds the cap. Direct unit test on a store-less registry
// with an injected tiny cap and a controlled clock.
func TestMintBoundsRegistry(t *testing.T) {
	r := newTokenRegistry(nil) // no store: persist is a no-op
	r.entryCap = 4

	now := time.Now()
	r.setClock(func() time.Time { return now })

	toks := make([]string, 5)
	for i := 0; i < 5; i++ {
		tok, err := r.Mint("user", false, nil)
		if err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
		toks[i] = tok
		now = now.Add(time.Minute) // strictly ordered expiries
	}

	if got := tokenCount(r); got != 4 {
		t.Fatalf("registry size = %d, want capped at 4", got)
	}
	// The soonest-expiring token (first minted) was evicted...
	if _, ok := r.Verify(toks[0]); ok {
		t.Fatal("soonest-expiring token survived the cap eviction")
	}
	// ...while the fresh mint and an intermediate one remain.
	if _, ok := r.Verify(toks[4]); !ok {
		t.Fatal("freshly minted token was evicted")
	}
	if _, ok := r.Verify(toks[2]); !ok {
		t.Fatal("mid-life token was evicted")
	}
}

// TestEvictionProtectsVerifySlidExpiry (implementation audit F6):
// Verify's expiry slide must protect a token from soonest-expiry
// eviction — a slid token is no longer the victim even though it was
// minted FIRST. Pin-only: the eviction logic is correct on read; this
// fails if a regression ever evicts against pre-slide expiries (or
// drops the slide). Same clock-injection shape as
// TestMintBoundsRegistry above.
func TestEvictionProtectsVerifySlidExpiry(t *testing.T) {
	r := newTokenRegistry(nil) // no store: persist is a no-op
	r.entryCap = 2

	now := time.Now()
	r.setClock(func() time.Time { return now })

	a, err := r.Mint("user", false, nil)
	if err != nil {
		t.Fatalf("mint a: %v", err)
	}
	now = now.Add(time.Minute)
	b, err := r.Mint("user", false, nil)
	if err != nil {
		t.Fatalf("mint b: %v", err)
	}
	now = now.Add(time.Minute)

	// Slide A: its expiry jumps to now+TTL — strictly LATER than
	// B's (B was last touched at mint). Without the slide A is the
	// soonest-expiring entry and the next Mint evicts it.
	if _, ok := r.Verify(a); !ok {
		t.Fatal("token A vanished before the eviction")
	}

	// At cap: the insert must evict B (now soonest), never the
	// verify-slid A.
	if _, err := r.Mint("user", false, nil); err != nil {
		t.Fatalf("mint c: %v", err)
	}
	if got := tokenCount(r); got != 2 {
		t.Fatalf("registry size = %d, want capped at 2", got)
	}
	if _, ok := r.Verify(a); !ok {
		t.Fatal("verify-slid token was the eviction victim")
	}
	if _, ok := r.Verify(b); ok {
		t.Fatal("stale (never-slid) token survived the eviction")
	}
}
