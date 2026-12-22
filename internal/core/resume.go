package core

import (
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sync"
	"time"
)

// tokenTTL is the sliding validity window for resume tokens: every
// successful verify refreshes it (agreed design: 7 days).
const tokenTTL = 7 * 24 * time.Hour

// tokenEntropy is 256 bits of crypto/rand per token.
const tokenEntropy = 32

// defaultTokenCap bounds the registry's entry map (sweep B2):
// 4,096 tokens is an order of magnitude above any realistic live
// count for this deployment (each live connection holds one token,
// resumed sessions one — hundreds of concurrent users = hundreds of
// entries) while capping the unbounded 7-day-TTL growth from orphan
// connect-mints. Unexported registry field carries the value so
// tests can inject a tiny cap directly (no exported API); zero
// falls back to this default.
const defaultTokenCap = 4096

// ResumeEntry is the identity a resume token restores.
type ResumeEntry struct {
	Name   string    `json:"name"`
	Auth   bool      `json:"auth"`
	Rooms  []string  `json:"rooms,omitempty"` // join-ordered; capped at MaxRooms by handleResume's resume gate (sweep B5)
	Expiry time.Time `json:"expiry"`
}

// tokenDiskEntry is the persisted form: the sha256 hex of the token is
// the map key; the raw token itself never touches disk. LastRoom is
// the v1 field — parsed for migration only (diskFormat Version 1 ->
// 2 turns it into a one-element Rooms); v2 writes omit it.
type tokenDiskEntry struct {
	Hash     string    `json:"hash"`
	Name     string    `json:"name"`
	Auth     bool      `json:"auth"`
	LastRoom string    `json:"last_room,omitempty"` // v1 legacy
	Rooms    []string  `json:"rooms,omitempty"`
	Expiry   time.Time `json:"expiry"`
}

// TokenRegistry maps sha256(token) -> resume identity. It is guarded by
// its own mutex and persisted through the owning UserStore's atomic
// persist machinery (store.persistLocked snapshots the registry under
// store.mu first, then registry.mu — one direction only, no cycles).
type TokenRegistry struct {
	mu      sync.Mutex
	entries map[string]ResumeEntry
	store   *UserStore // persistence owner; may be nil in unit tests
	now     func() time.Time
	// entryCap bounds entries (sweep B2): Mint evicts the
	// soonest-expiring entry when full. Zero = defaultTokenCap.
	// Tests set a small value directly (same package).
	entryCap int
	// claims is the single-flight side map (sweep B6): token hash ->
	// claimed, set by VerifyAndClaim while a resume is in flight and
	// released by Delete (success) or Unclaim (mint failure). Memory
	// only — never persisted; a restart clears it along with every
	// in-flight claim (the process that held them is gone). Entries
	// themselves are untouched by a claim, so RemoveRoom/Rename keep
	// working mid-resume and the 097 copy-on-write Rooms discipline
	// is unchanged.
	claims map[string]bool
}

// newTokenRegistry builds a registry over store (nil allowed for tests
// that exercise pure logic).
func newTokenRegistry(store *UserStore) *TokenRegistry {
	return &TokenRegistry{
		entries:  map[string]ResumeEntry{},
		claims:   map[string]bool{},
		store:    store,
		now:      time.Now,
		entryCap: defaultTokenCap,
	}
}

// hashToken derives the registry key from a raw token: sha256 hex.
// The raw token never rests in the registry or on disk.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Mint issues a fresh resume token binding the given identity and
// room list (join-ordered), stores it hashed, persists the registry,
// and returns the raw b64url token. Minting replaces nothing: callers
// wanting single-active-token semantics must Delete the previous token
// first. The rooms slice is copied (callers pass session snapshots).
//
// Registry bound (sweep B2): at entryCap the insert evicts the
// SOONEST-EXPIRING entry first — a truly stale token loses nothing
// (it would die on the next sweep anyway) and soonest-expiry keeps a
// freshly-minted, actively-used token from being the victim (the map
// has no insertion order to lean on). Eviction happens in the SAME
// critical section as the insert; the existing single persist then
// captures the post-eviction state (no second write). Eviction drops
// the token: that user just loses resume and reconnects as guest —
// the accepted posture for an over-cap registry.
func (r *TokenRegistry) Mint(name string, auth bool, rooms []string) (string, error) {
	raw := make([]byte, tokenEntropy)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	stored := make([]string, len(rooms))
	copy(stored, rooms)
	e := ResumeEntry{
		Name:   name,
		Auth:   auth,
		Rooms:  stored,
		Expiry: r.now().Add(tokenTTL),
	}
	r.mu.Lock()
	limit := r.entryCap
	if limit <= 0 {
		limit = defaultTokenCap
	}
	if len(r.entries) >= limit {
		var victim string
		var victimExpiry time.Time
		first := true
		for k, ent := range r.entries {
			if first || ent.Expiry.Before(victimExpiry) {
				victim, victimExpiry, first = k, ent.Expiry, false
			}
		}
		if victim != "" {
			delete(r.entries, victim)
		}
	}
	r.entries[hashToken(token)] = e
	r.mu.Unlock()
	if err := r.persist(); err != nil {
		return "", err
	}
	return token, nil
}

// Verify looks up token. On success it slides the expiry window and
// returns the entry. Expired entries are evicted (and persisted) and
// reported as absent.
//
// The returned entry's Rooms slice SHARES the registry's backing
// array (struct copy, header only). That is safe ONLY because every
// Rooms mutator is copy-on-write (audit F1): the shared array is
// never written after entry creation — Mint deep-copies its input,
// load() adopts fresh unmarshal slices, AddRoom/RemoveRoom swap in
// fresh slices. Do NOT add an in-place Rooms mutator; a persistLocked
// marshal reads this backing under st.mu alone after snapshot()
// releases r.mu.
func (r *TokenRegistry) Verify(token string) (ResumeEntry, bool) {
	key := hashToken(token)
	r.mu.Lock()
	e, ok := r.entries[key]
	expired := ok && r.now().After(e.Expiry)
	if ok && !expired {
		e.Expiry = r.now().Add(tokenTTL)
		r.entries[key] = e
	}
	if expired {
		delete(r.entries, key)
	}
	r.mu.Unlock()
	if expired {
		_ = r.persist()
	}
	return e, ok && !expired
}

// VerifyAndClaim is Verify's single-flight sibling (sweep B6): on a
// successful verify it ALSO claims the token in the SAME critical
// section, so a concurrent second presenter of the same token fails
// outright instead of binding the identity twice (the double-Verify
// race: both connections pass Verify before either retires). The
// claim is the memory-only side map — the ENTRY is untouched, so the
// 097 copy-on-write Rooms discipline is unchanged, RemoveRoom's
// mint-failure drop pass keeps working mid-resume, and expiry
// sliding matches Verify (a mint failure leaves the token exactly as
// a plain Verify would have). handleResume pairs every claim with
// Delete (success) or Unclaim (failure) before returning. Verify
// itself stays a pure read — assertion callers must never consume
// what they check.
func (r *TokenRegistry) VerifyAndClaim(token string) (ResumeEntry, bool) {
	key := hashToken(token)
	r.mu.Lock()
	if r.claims[key] {
		// Another resume is mid-flight on this token: refuse the
		// duplicate presenter (same guest-fallback path as an
		// unknown token — no oracle difference).
		r.mu.Unlock()
		return ResumeEntry{}, false
	}
	e, ok := r.entries[key]
	expired := ok && r.now().After(e.Expiry)
	if ok && !expired {
		e.Expiry = r.now().Add(tokenTTL)
		r.entries[key] = e
		r.claims[key] = true
	}
	if expired {
		delete(r.entries, key)
	}
	r.mu.Unlock()
	if expired {
		_ = r.persist()
	}
	return e, ok && !expired
}

// Unclaim releases a VerifyAndClaim claim WITHOUT touching the entry
// — the mint-failure path: the token stays live and unconsumed (a
// live token beats a dead one), only the single-flight lock drops, so
// a later reconnect can still present it. No persist: nothing
// durable changed.
func (r *TokenRegistry) Unclaim(token string) {
	key := hashToken(token)
	r.mu.Lock()
	delete(r.claims, key)
	r.mu.Unlock()
}

// AddRoom appends room to the token's stored room set (join order,
// idempotent). Called by /connect so a later resume rejoins it. No
// cap here: writes derive from session membership, which /connect
// caps at MaxRooms (task 065 open-question note — no silent
// truncation at the registry layer); resume-side membership is
// capped by handleResume's gate (sweep B5), so stored sets fed by
// either writer stay within MaxRooms.
func (r *TokenRegistry) AddRoom(token, room string) {
	if token == "" || r == nil || room == "" {
		return
	}
	key := hashToken(token)
	r.mu.Lock()
	e, ok := r.entries[key]
	if !ok {
		r.mu.Unlock()
		return
	}
	for _, rm := range e.Rooms {
		if rm == room {
			r.mu.Unlock()
			return
		}
	}
	// Copy-on-write (audit F1): append into a FRESH slice — never
	// extend the live shared backing, which Verify copies and an
	// in-flight persistLocked marshal (snapshot headers released
	// r.mu before json.Marshal reads them) may still reference.
	rooms := make([]string, 0, len(e.Rooms)+1)
	rooms = append(rooms, e.Rooms...)
	rooms = append(rooms, room)
	e.Rooms = rooms
	r.entries[key] = e
	r.mu.Unlock()
	// Task 075 (fresh-eyes F1): membership mutations are durable.
	// Persist AFTER releasing r.mu — the canonical lock order is
	// store.mu -> registry.mu (persistLocked snapshots under
	// store.mu), so holding r.mu here would deadlock. Best-effort
	// like Delete: the in-memory set stays correct if the write
	// fails; only restart durability is lost. Concurrent join/leave
	// converges because Persist holds store.mu across snapshot+rename
	// — the last persist in that order snapshots every mutation that
	// preceded its acquisition.
	_ = r.persist()
}

// RemoveRoom drops room from the token's stored room set. Called by
// /disconnect for the room being left (member or orphan — F4's
// every-invocation clear, now at room granularity); the set empties
// only as its last room leaves.
func (r *TokenRegistry) RemoveRoom(token, room string) {
	if token == "" || r == nil {
		return
	}
	key := hashToken(token)
	r.mu.Lock()
	e, ok := r.entries[key]
	if !ok {
		r.mu.Unlock()
		return
	}
	removed := false
	for i, rm := range e.Rooms {
		if rm == room {
			// Copy-on-write (audit F1): build a FRESH slice
			// excluding i — never shift the live backing array
			// in place. The old backing stays read-only for any
			// Verify copy and for a persistLocked marshal whose
			// snapshot already released r.mu (the production-
			// reachable race this closes: mutate under r.mu vs
			// marshal under st.mu, no shared mutex across the
			// window).
			rooms := make([]string, 0, len(e.Rooms)-1)
			rooms = append(rooms, e.Rooms[:i]...)
			rooms = append(rooms, e.Rooms[i+1:]...)
			e.Rooms = rooms
			r.entries[key] = e
			removed = true
			break
		}
	}
	r.mu.Unlock()
	// Task 075 (fresh-eyes F1): persist only an actual mutation —
	// a miss must not rewrite the store. Lock order note: AddRoom.
	if removed {
		_ = r.persist()
	}
}

// Rename updates the stored display name for token (task 088, FG-E:
// a /nick must follow into the resume entry or resume restores the
// old name). Auth and rooms are untouched. Empty token / no-op
// names return without a write. Persist after releasing r.mu — the
// lock-order and best-effort-durability notes on AddRoom apply
// verbatim.
func (r *TokenRegistry) Rename(token, name string) {
	if token == "" || r == nil || name == "" {
		return
	}
	key := hashToken(token)
	r.mu.Lock()
	e, ok := r.entries[key]
	if !ok || e.Name == name {
		r.mu.Unlock()
		return
	}
	e.Name = name
	r.entries[key] = e
	r.mu.Unlock()
	_ = r.persist()
}

// Delete removes the token if present and persists. The single-flight
// claim (sweep B6) is cleared in the same critical section whether or
// not the entry was present; persistence still runs only for an
// actual removal — an absent-key Delete remains a true no-op (which
// is exactly what handleResume's post-claim retirement Delete is on
// paths where the entry is already gone).
func (r *TokenRegistry) Delete(token string) {
	key := hashToken(token)
	r.mu.Lock()
	_, ok := r.entries[key]
	if ok {
		delete(r.entries, key)
	}
	delete(r.claims, key)
	r.mu.Unlock()
	if ok {
		_ = r.persist()
	}
}

// sweepExpired evicts entries whose CURRENT expiry has passed. Each
// entry's expiry is read from the live map at evict time under r.mu —
// never from a cached snapshot — so a Verify touch racing the sweep is
// never undone. Called by UserStore.persistLocked before snapshot, so
// the in-memory map and diskFormat.Tokens are cleaned in the same
// persist pass.
func (r *TokenRegistry) sweepExpired() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for hash, e := range r.entries {
		if now.After(e.Expiry) {
			delete(r.entries, hash)
		}
	}
}

// snapshot returns the persisted form of all live entries. Called by
// UserStore.persistLocked, which already holds store.mu.
func (r *TokenRegistry) snapshot() []tokenDiskEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]tokenDiskEntry, 0, len(r.entries))
	for hash, e := range r.entries {
		out = append(out, tokenDiskEntry{
			Hash: hash, Name: e.Name, Auth: e.Auth,
			Rooms: e.Rooms, Expiry: e.Expiry,
		})
	}
	return out
}

// load adopts persisted entries (called by OpenUserStore).
func (r *TokenRegistry) load(entries []tokenDiskEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range entries {
		r.entries[d.Hash] = ResumeEntry{
			Name: d.Name, Auth: d.Auth,
			Rooms: d.Rooms, Expiry: d.Expiry,
		}
	}
}

// persist pushes the registry state through the owning store's atomic
// persist. With no store attached (unit tests) it is a no-op success.
func (r *TokenRegistry) persist() error {
	if r.store == nil {
		return nil
	}
	return r.store.Persist()
}

// setClock overrides the time source (tests only).
func (r *TokenRegistry) setClock(now func() time.Time) {
	r.mu.Lock()
	r.now = now
	r.mu.Unlock()
}
