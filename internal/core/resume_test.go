package core

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// mintedTokenShape asserts the mint output: 32 raw bytes -> 43-char
// b64url string.
func TestMintTokenShape(t *testing.T) {
	r := newTokenRegistry(nil)
	tok, err := r.Mint("Guest-abc", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if base64.RawURLEncoding.DecodedLen(len(tok)) != 32+2 && len(tok) != 43 {
		t.Fatalf("token length: got %d want 43 (256-bit b64url)", len(tok))
	}
	if _, err := base64.RawURLEncoding.DecodeString(tok); err != nil {
		t.Fatalf("token not valid b64url: %v", err)
	}
}

// TestVerifyRoundTripAndSliding verifies a freshly minted token,
// checks the sliding expiry, and that unknown tokens fail.
func TestVerifyRoundTripAndSliding(t *testing.T) {
	r := newTokenRegistry(nil)
	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := base
	r.setClock(func() time.Time { return now })

	tok, err := r.Mint("alice", true, "lobby")
	if err != nil {
		t.Fatal(err)
	}

	e, ok := r.Verify(tok)
	if !ok {
		t.Fatal("fresh token failed to verify")
	}
	if e.Name != "alice" || !e.Auth || e.LastRoom != "lobby" {
		t.Fatalf("entry mismatch: %+v", e)
	}

	// Slide: 6 days later the verify succeeds and pushes expiry out.
	now = now.Add(6 * 24 * time.Hour)
	if _, ok := r.Verify(tok); !ok {
		t.Fatal("token should verify within sliding window")
	}

	// Beyond the refreshed window: expired, and evicted.
	now = now.Add(8 * 24 * time.Hour)
	if _, ok := r.Verify(tok); ok {
		t.Fatal("token should be expired")
	}
	if _, ok := r.Verify(tok); ok {
		t.Fatal("expired token must not resurrect")
	}

	if _, ok := r.Verify("not-a-real-token"); ok {
		t.Fatal("unknown token verified")
	}
}

// TestDeleteIsExhaustive ensures a deleted token is truly gone.
func TestDeleteIsExhaustive(t *testing.T) {
	r := newTokenRegistry(nil)
	tok, err := r.Mint("bob", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Verify(tok); !ok {
		t.Fatal("setup: token must verify pre-delete")
	}
	r.Delete(tok)
	if _, ok := r.Verify(tok); ok {
		t.Fatal("deleted token verified")
	}
	r.Delete(tok) // idempotent, must not panic
}

// TestRegistrySurvivesRestart persists via the real store machinery,
// reopens the store from disk, and verifies the token still resolves
// with its entry intact.
func TestRegistrySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	st, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Register("carol", "hunter2-pass", "c@example.com"); err != nil {
		t.Fatal(err)
	}
	tok, err := st.Tokens.Mint("carol", true, "general")
	if err != nil {
		t.Fatal(err)
	}

	// Sanity: raw token must NOT appear on disk (only its hash).
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(blob) == "" {
		t.Fatal("empty store file")
	}
	var disk map[string]any
	if err := json.Unmarshal(blob, &disk); err != nil {
		t.Fatal(err)
	}
	if idx := bytesIndex(blob, tok); idx != -1 {
		t.Fatalf("raw token leaked to disk at byte %d", idx)
	}

	// Simulate a deploy SIGHUP: reopen from the same file.
	st2, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := st2.Tokens.Verify(tok)
	if !ok {
		t.Fatal("token lost across restart")
	}
	if e.Name != "carol" || !e.Auth || e.LastRoom != "general" {
		t.Fatalf("entry mismatch after restart: %+v", e)
	}

	// Delete + restart: token must stay dead.
	st2.Tokens.Delete(tok)
	st3, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st3.Tokens.Verify(tok); ok {
		t.Fatal("deleted token resurrected after restart")
	}
}

func bytesIndex(haystack []byte, needle string) int {
	n := []byte(needle)
	for i := 0; i+len(n) <= len(haystack); i++ {
		match := true
		for j := range n {
			if haystack[i+j] != n[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}
