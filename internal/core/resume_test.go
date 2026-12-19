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
	tok, err := r.Mint("Guest-abc", false, nil)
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

	tok, err := r.Mint("alice", true, []string{"lobby"})
	if err != nil {
		t.Fatal(err)
	}

	e, ok := r.Verify(tok)
	if !ok {
		t.Fatal("fresh token failed to verify")
	}
	if e.Name != "alice" || !e.Auth || len(e.Rooms) != 1 || e.Rooms[0] != "lobby" {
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
	tok, err := r.Mint("bob", false, nil)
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
	tok, err := st.Tokens.Mint("carol", true, []string{"general"})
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
	if e.Name != "carol" || !e.Auth || len(e.Rooms) != 1 || e.Rooms[0] != "general" {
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

// TestMembershipMutationsSurviveRestart (task 075, fresh-eyes F1):
// AddRoom and RemoveRoom persist per-mutation — a join-after-mint and
// a leave-after-mint each round-trip through a store reopen as the
// MUTATED set, not the last-Mint set. Without per-mutation persist
// the first reopen below would show the Mint-only set [alpha].
func TestMembershipMutationsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	st, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}

	// Join-after-mint: mint [alpha], join beta, restart -> [alpha beta].
	tokJoin, err := st.Tokens.Mint("guest-j", false, []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	st.Tokens.AddRoom(tokJoin, "beta")
	st2, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := st2.Tokens.Verify(tokJoin)
	if !ok {
		t.Fatal("join token lost across restart")
	}
	if len(e.Rooms) != 2 || e.Rooms[0] != "alpha" || e.Rooms[1] != "beta" {
		t.Fatalf("join-after-mint rooms = %v, want [alpha beta]", e.Rooms)
	}

	// Leave-after-mint: mint [alpha beta], leave beta, restart ->
	// [alpha]. The first token must still carry its own mutated set
	// (each persist snapshots the whole registry, not one entry).
	tokLeave, err := st2.Tokens.Mint("guest-l", false, []string{"alpha", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	st2.Tokens.RemoveRoom(tokLeave, "beta")
	st3, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e2, ok := st3.Tokens.Verify(tokLeave)
	if !ok {
		t.Fatal("leave token lost across restart")
	}
	if len(e2.Rooms) != 1 || e2.Rooms[0] != "alpha" {
		t.Fatalf("leave-after-mint rooms = %v, want [alpha]", e2.Rooms)
	}
	if e3, ok := st3.Tokens.Verify(tokJoin); !ok ||
		len(e3.Rooms) != 2 || e3.Rooms[0] != "alpha" || e3.Rooms[1] != "beta" {
		t.Fatalf("join token clobbered by later persist: ok=%v rooms=%v, want [alpha beta]", ok, e3.Rooms)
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

// TestSweepOnPersistEvictsExpired verifies item 43: persist sweeps
// expired tokens from BOTH the in-memory map and diskFormat.Tokens in
// the same pass, while a live token (slid forward by Verify) survives
// persist+Verify intact.
func TestSweepOnPersistEvictsExpired(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	st, err := OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	now := base
	st.Tokens.setClock(func() time.Time { return now })

	// Two tokens minted at base (both expiry base+7d): one will lapse,
	// one gets its window slid forward by Verify.
	expiredTok, err := st.Tokens.Mint("ghost", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	liveTok, err := st.Tokens.Mint("alice", true, []string{"lobby"})
	if err != nil {
		t.Fatal(err)
	}

	// Slide the live token: at base+3d its expiry becomes base+10d.
	now = now.Add(3 * 24 * time.Hour)
	if _, ok := st.Tokens.Verify(liveTok); !ok {
		t.Fatal("setup: live token must verify")
	}

	// At base+8d the ghost is past base+7d (expired); alice is still
	// within base+10d (live). Persist triggers the sweep hook.
	now = now.Add(5 * 24 * time.Hour)
	if err := st.Persist(); err != nil {
		t.Fatal(err)
	}

	// Memory: expired gone, live present (same pass as the write).
	st.Tokens.mu.Lock()
	_, expiredInMem := st.Tokens.entries[hashToken(expiredTok)]
	_, liveInMem := st.Tokens.entries[hashToken(liveTok)]
	st.Tokens.mu.Unlock()
	if expiredInMem {
		t.Fatal("expired token still in memory after persist")
	}
	if !liveInMem {
		t.Fatal("live token evicted from memory by sweep")
	}

	// Disk: diskFormat.Tokens must match the memory outcome.
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk diskFormat
	if err := json.Unmarshal(blob, &disk); err != nil {
		t.Fatal(err)
	}
	onDisk := make(map[string]bool, len(disk.Tokens))
	for _, te := range disk.Tokens {
		onDisk[te.Hash] = true
	}
	if onDisk[hashToken(expiredTok)] {
		t.Fatal("expired token still on disk after persist")
	}
	if !onDisk[hashToken(liveTok)] {
		t.Fatal("live token missing from disk after persist")
	}

	// Verify cycle: live survives, expired stays dead.
	if _, ok := st.Tokens.Verify(liveTok); !ok {
		t.Fatal("live token must survive persist+Verify cycle")
	}
	if _, ok := st.Tokens.Verify(expiredTok); ok {
		t.Fatal("expired token resurrected after sweep")
	}
}

// TestLegacyV1DiskMigratesToV2: a v1 store file (last_room, no
// rooms) loads under the v2 binary — the legacy room becomes a
// one-element set — and the next persist writes version 2 with the
// rooms field and no last_room; a reopen keeps the set intact
// (task 065; the primary migration test).
func TestLegacyV1DiskMigratesToV2(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	raw := "legacy-raw-token-value" // arbitrary; only its hash rests on disk
	v1 := diskFormat{
		Version: 1,
		Tokens: []tokenDiskEntry{{
			Hash:     hashToken(raw),
			Name:     "oldguest",
			LastRoom: "general",
			Expiry:   time.Now().Add(time.Hour),
		}},
	}
	blob, err := json.MarshalIndent(v1, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("open v1 file: %v", err)
	}
	e, ok := st.Tokens.Verify(raw)
	if !ok {
		t.Fatal("v1 token failed to verify after migration")
	}
	if len(e.Rooms) != 1 || e.Rooms[0] != "general" {
		t.Fatalf("migrated rooms = %v, want [general]", e.Rooms)
	}

	// Round-trip: the next persist writes the current envelope
	// version (v3 since task 092) with the rooms field and no
	// last_room; a reopen keeps the set intact.
	if err := st.Persist(); err != nil {
		t.Fatal(err)
	}
	blob, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d diskFormat
	if err := json.Unmarshal(blob, &d); err != nil {
		t.Fatal(err)
	}
	// v3 since task 092 (v2->v3 added the rooms-records field);
	// the legacy-token migration behavior is unchanged.
	if d.Version != 3 {
		t.Fatalf("persisted version = %d, want 3", d.Version)
	}
	if len(d.Tokens) != 1 || len(d.Tokens[0].Rooms) != 1 || d.Tokens[0].Rooms[0] != "general" {
		t.Fatalf("persisted tokens = %+v, want one entry with rooms [general]", d.Tokens)
	}
	if d.Tokens[0].LastRoom != "" {
		t.Fatalf("v1 last_room leaked into the v3 write: %q", d.Tokens[0].LastRoom)
	}

	st2, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("reopen v3 file: %v", err)
	}
	e2, ok := st2.Tokens.Verify(raw)
	if !ok || len(e2.Rooms) != 1 || e2.Rooms[0] != "general" {
		t.Fatalf("after v2 reopen: ok=%v rooms=%v, want [general]", ok, e2.Rooms)
	}
}
