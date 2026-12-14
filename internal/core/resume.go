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

// ResumeEntry is the identity a resume token restores.
type ResumeEntry struct {
	Name     string    `json:"name"`
	Auth     bool      `json:"auth"`
	LastRoom string    `json:"last_room,omitempty"`
	Expiry   time.Time `json:"expiry"`
}

// tokenDiskEntry is the persisted form: the sha256 hex of the token is
// the map key; the raw token itself never touches disk.
type tokenDiskEntry struct {
	Hash     string    `json:"hash"`
	Name     string    `json:"name"`
	Auth     bool      `json:"auth"`
	LastRoom string    `json:"last_room,omitempty"`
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
}

// newTokenRegistry builds a registry over store (nil allowed for tests
// that exercise pure logic).
func newTokenRegistry(store *UserStore) *TokenRegistry {
	return &TokenRegistry{
		entries: map[string]ResumeEntry{},
		store:   store,
		now:     time.Now,
	}
}

// hashToken derives the registry key from a raw token: sha256 hex.
// The raw token never rests in the registry or on disk.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Mint issues a fresh resume token binding the given identity, stores
// it hashed, persists the registry, and returns the raw b64url token.
// Minting replaces nothing: callers wanting single-active-token
// semantics must Delete the previous token first.
func (r *TokenRegistry) Mint(name string, auth bool, lastRoom string) (string, error) {
	raw := make([]byte, tokenEntropy)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	e := ResumeEntry{
		Name:     name,
		Auth:     auth,
		LastRoom: lastRoom,
		Expiry:   r.now().Add(tokenTTL),
	}
	r.mu.Lock()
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

// UpdateRoom refreshes the room associated with the token bound to
// this registry entry, if present. Called by /connect and /disconnect
// so a later resume rejoins the right room. The token is identified by
// its hash.
func (r *TokenRegistry) updateRoomByToken(token, room string) {
	key := hashToken(token)
	r.mu.Lock()
	e, ok := r.entries[key]
	if !ok {
		r.mu.Unlock()
		return
	}
	e.LastRoom = room
	r.entries[key] = e
	r.mu.Unlock()
}

// TouchRoom updates the LastRoom of token ("" clears it).
func (r *TokenRegistry) TouchRoom(token, room string) {
	if token == "" || r == nil {
		return
	}
	r.updateRoomByToken(token, room)
}

// Delete removes the token if present and persists.
func (r *TokenRegistry) Delete(token string) {
	key := hashToken(token)
	r.mu.Lock()
	_, ok := r.entries[key]
	if ok {
		delete(r.entries, key)
	}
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
			LastRoom: e.LastRoom, Expiry: e.Expiry,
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
			LastRoom: d.LastRoom, Expiry: d.Expiry,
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
