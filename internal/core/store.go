package core

import (
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

// userRecord is the persisted representation of a registered user.
type userRecord struct {
	Name  string `json:"name"`
	Pass  []byte `json:"pass"` // bcrypt hash
	Email string `json:"email"`
}

// diskFormat is the on-disk envelope, versioned for future migration.
// v1 -> v2 (task 065): legacy token last_room becomes Rooms.
// v2 -> v3 (task 092, owner amendment 2): durable per-room ops
// records (founders, ops, topics, bans) ride as Rooms — loaded on
// open, written by the next persist; a v2 file without the field
// loads as empty records (nothing is re-founded or wiped).
type diskFormat struct {
	Version int              `json:"version"`
	Users   []userRecord     `json:"users"`
	Tokens  []tokenDiskEntry `json:"tokens,omitempty"`
	Rooms   *roomRecords     `json:"rooms,omitempty"`
}

// roomRecords is the durable per-room ops state (diskFormat v3).
// Lifecycle (owner amendment 2): written on every change through the
// store's atomic persist, loaded at startup, keyed by room name;
// records MAY outlive room emptiness (GC never touches them —
// slow accumulation is owner-accepted, sizes are tiny) and survive
// restart; clearing is an explicit admin action, never automatic.
type roomRecords struct {
	Founders map[string]string      `json:"founders,omitempty"` // room -> founder account
	Ops      map[string]map[string]bool `json:"ops,omitempty"`  // room -> op account set
	Topics   map[string]string      `json:"topics,omitempty"`   // room -> topic text
	Bans     map[string]roomBan     `json:"bans,omitempty"`     // room -> bans (consumed by 094)
}

// roomBan is one room's durable ban set (account names + IPs).
// The container exists from v3 on; 094 builds the commands.
type roomBan struct {
	Names []string `json:"names,omitempty"`
	IPs   []string `json:"ips,omitempty"`
}

// UserStore is the stdlib-only replacement for Tiedot: an in-memory
// map guarded by an RWMutex, persisted atomically to a JSON file.
// The old system performed exactly three operations (insert, lookup
// by name, read) — a map with atomic file persistence covers them
// with zero external database machinery.
type UserStore struct {
	mu     sync.RWMutex
	byName map[string]*userRecord
	path   string

	// Durable per-room ops records (task 092, diskFormat v3) —
	// guarded by mu, persisted with every mutation, never pruned
	// automatically (records outlive room emptiness by owner rule).
	founders map[string]string
	ops      map[string]map[string]bool
	topics   map[string]string
	bans     map[string]roomBan

	// Tokens is the resume-token registry persisted alongside the
	// user records (same file, same atomic rename).
	Tokens *TokenRegistry
}

// nameRe is the single package-level compiled validation regexp
// (the old code recompiled on every call).
var nameRe = regexp.MustCompile(`^\w+$`)

// emailRe approximates a usable email shape; it is deliberately not
// fully RFC 5322 — validation is confirmed by the verification flow,
// not the regexp.
var emailRe = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// ValidName reports whether name is acceptable as a username.
func ValidName(name string) bool {
	return len(name) >= 2 && len(name) <= 32 && nameRe.MatchString(name)
}

// ValidEmail reports whether email looks like an email address.
func ValidEmail(email string) bool {
	return emailRe.MatchString(email)
}

// HasAccount reports whether name is held by a registered account.
// Lookup is case-insensitive — accounts are keyed lowercase, exactly
// like Register's uniqueness check (task 088, /nick's guard).
func (st *UserStore) HasAccount(name string) bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	_, ok := st.byName[strings.ToLower(name)]
	return ok
}

// OpenUserStore loads (or initializes) the store backed by path.
func OpenUserStore(path string) (*UserStore, error) {
	st := &UserStore{
		byName:   map[string]*userRecord{},
		path:     path,
		founders: map[string]string{},
		ops:      map[string]map[string]bool{},
		topics:   map[string]string{},
		bans:     map[string]roomBan{},
	}
	st.Tokens = newTokenRegistry(st)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var disk diskFormat
		if err := json.Unmarshal(data, &disk); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if disk.Version != 1 && disk.Version != 2 && disk.Version != 3 {
			return nil, fmt.Errorf("%s: unsupported store version %d", path, disk.Version)
		}
		if disk.Version == 1 {
			// v1 -> v2 migration (task 065): legacy last_room becomes
			// a one-element room set; the next persist writes the
			// current version (v3).
			for i := range disk.Tokens {
				if disk.Tokens[i].LastRoom != "" && len(disk.Tokens[i].Rooms) == 0 {
					disk.Tokens[i].Rooms = []string{disk.Tokens[i].LastRoom}
				}
			}
		}
		// v2 -> v3 (task 092): the rooms field is simply absent on
		// v2 files — records stay empty until an admin change writes
		// them; nothing is re-founded, no existing state is wiped.
		if disk.Rooms != nil {
			if disk.Rooms.Founders != nil {
				st.founders = disk.Rooms.Founders
			}
			if disk.Rooms.Ops != nil {
				st.ops = disk.Rooms.Ops
			}
			if disk.Rooms.Topics != nil {
				st.topics = disk.Rooms.Topics
			}
			if disk.Rooms.Bans != nil {
				st.bans = disk.Rooms.Bans
			}
		}
		for i := range disk.Users {
			u := disk.Users[i]
			st.byName[strings.ToLower(u.Name)] = &u
		}
		st.Tokens.load(disk.Tokens)
	case errors.Is(err, os.ErrNotExist):
		if err := st.persistLocked(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	return st, nil
}

// persistLocked writes the store to disk atomically (temp file +
// rename). Caller must hold st.mu (either mode).
func (st *UserStore) persistLocked() error {
	users := make([]userRecord, 0, len(st.byName))
	for _, u := range st.byName {
		users = append(users, *u)
	}
	var tokens []tokenDiskEntry
	if st.Tokens != nil {
		st.Tokens.sweepExpired()
		tokens = st.Tokens.snapshot()
	}
	blob, err := json.MarshalIndent(diskFormat{
		Version: 3,
		Users:   users,
		Tokens:  tokens,
		Rooms:   st.roomSnapshotLocked(),
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(st.path), ".users-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(blob); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, st.path); err != nil {
		return err
	}
	return nil
}

// Persist writes the store (users + resume tokens) to disk atomically.
// It is exported for the TokenRegistry, which shares this machinery.
func (st *UserStore) Persist() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.persistLocked()
}

// --- Durable room records (task 092, owner amendment 2) ---
// Every mutator persists atomically under st.mu (the Register
// pattern: lock, mutate, persistLocked, unlock); readers are plain
// locked reads. NOTHING here ever prunes automatically — records
// outlive room emptiness and restart; clearing is explicit (a
// mutator call, today only ClearFounder / SetTopic("") / RemoveOp;
// 094 adds the ban clear). Keys are normalized lowercase — account
// names are canonical-lowercase (Register), so role checks compare
// like with like.

// roomSnapshotLocked builds the v3 rooms payload; nil when every
// collection is empty so small files stay small. Caller holds st.mu.
func (st *UserStore) roomSnapshotLocked() *roomRecords {
	if len(st.founders) == 0 && len(st.ops) == 0 &&
		len(st.topics) == 0 && len(st.bans) == 0 {
		return nil
	}
	return &roomRecords{
		Founders: st.founders,
		Ops:      st.ops,
		Topics:   st.topics,
		Bans:     st.bans,
	}
}

// Founder returns room's durable founder account ("" = roleless or
// guest-created). Read once per role check — cheap.
func (st *UserStore) Founder(room string) string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.founders[room]
}

// SetFounder records room's founder. Callers guard against
// overwriting an existing durable record (founder immutability —
// /transfer deferred, global-admin supersession goes through
// ClearFounder).
func (st *UserStore) SetFounder(room, account string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.founders[room] = strings.ToLower(account)
	_ = st.persistLocked()
}

// ClearFounder removes the founder record — the global-admin
// supersession primitive (sole exception to founder immutability).
func (st *UserStore) ClearFounder(room string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.founders[room]; !ok {
		return
	}
	delete(st.founders, room)
	_ = st.persistLocked()
}

// IsOp reports whether account holds op in room.
func (st *UserStore) IsOp(room, account string) bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.ops[room][strings.ToLower(account)]
}

// AddOp grants op in room; reports false (and writes nothing) when
// already held.
func (st *UserStore) AddOp(room, account string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := strings.ToLower(account)
	set := st.ops[room]
	if set == nil {
		set = map[string]bool{}
		st.ops[room] = set
	}
	if set[key] {
		return false
	}
	set[key] = true
	_ = st.persistLocked()
	return true
}

// RemoveOp revokes op in room; reports false (and writes nothing)
// when not held.
func (st *UserStore) RemoveOp(room, account string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	set := st.ops[room]
	if set == nil || !set[strings.ToLower(account)] {
		return false
	}
	delete(set, strings.ToLower(account))
	if len(set) == 0 {
		delete(st.ops, room)
	}
	_ = st.persistLocked()
	return true
}

// OpList returns room's op accounts (map order — callers that need
// determinism sort).
func (st *UserStore) OpList(room string) []string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]string, 0, len(st.ops[room]))
	for a := range st.ops[room] {
		out = append(out, a)
	}
	return out
}

// GetTopic returns room's durable topic ("" = none). Replaces the
// old room-lifetime Hub.topics (owner amendment 2).
func (st *UserStore) GetTopic(room string) string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.topics[room]
}

// SetTopic sets room's topic; empty text clears the record (the
// durable equivalent of /topic clear — an explicit change, never
// automatic).
func (st *UserStore) SetTopic(room, text string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if text == "" {
		if _, ok := st.topics[room]; !ok {
			return
		}
		delete(st.topics, room)
	} else {
		st.topics[room] = text
	}
	_ = st.persistLocked()
}

// Ban returns room's durable ban set (zero value = none). The
// container ships in v3; 094 builds the commands on top.
//
// The returned Names/IPs are FRESH copies (audit F3, copy-on-
// return): the value never shares backing with the map, so callers
// may hold it across later mutations. That guarantee holds only
// while every mutator swaps in fresh slices — AddBanEntry does;
// do NOT add an in-place mutator on the stored roomBan (the same
// sharing class as audit F1, closed there by copy-on-write).
func (st *UserStore) Ban(room string) roomBan {
	st.mu.RLock()
	defer st.mu.RUnlock()
	b := st.bans[room]
	return roomBan{
		Names: append([]string(nil), b.Names...),
		IPs:   append([]string(nil), b.IPs...),
	}
}

// SetBan replaces room's durable ban set (zero value clears —
// explicit, never automatic). 094's mutator entry point; kept for
// clears and tests. Additive changes go through AddBanEntry (one
// lock scope — a whole-value replace cannot merge concurrent
// writers).
func (st *UserStore) SetBan(room string, b roomBan) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(b.Names) == 0 && len(b.IPs) == 0 {
		if _, ok := st.bans[room]; !ok {
			return
		}
		delete(st.bans, room)
	} else {
		st.bans[room] = b
	}
	_ = st.persistLocked()
}

// AddBanEntry appends name and/or ip to room's durable ban set in a
// SINGLE lock scope (audit F2): read, mutate with dedup, persistLocked.
// This replaces the read-modify-write split at the /ban call-site
// (Ban copy + SetBan whole-value replace), where two concurrent /ban
// could each read the old set and lose one writer. Empty name or ip
// is skipped (a guest ban records IP only; an offline account, name
// only — the same resolution rules as before). Dedup: re-adding an
// entry already present is a no-op — same name twice = one entry.
// Fresh slices in, fresh slices out (Ban's copy-on-return contract);
// persist only on an actual mutation.
func (st *UserStore) AddBanEntry(room, name, ip string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cur := st.bans[room]
	names := append([]string(nil), cur.Names...)
	ips := append([]string(nil), cur.IPs...)
	changed := false
	if name != "" && !containsFold(names, name) {
		names = append(names, name)
		changed = true
	}
	if ip != "" && !containsFold(ips, ip) {
		ips = append(ips, ip)
		changed = true
	}
	if !changed {
		return
	}
	st.bans[room] = roomBan{Names: names, IPs: ips}
	_ = st.persistLocked()
}

// Password policy: bcrypt hashes at most the first 72 input bytes, so
// longer passwords are rejected outright rather than silently
// truncated; shorter than minPassLen is too weak. Length dominates
// entropy, so complexity rules are deliberately skipped.
const (
	minPassLen     = 8
	maxPassByteLen = 72
)

// ErrWeakPassword is the uniform registration failure for passwords
// outside the length policy.
var ErrWeakPassword = errors.New("password must be 8 to 72 bytes long")

// ValidPassword reports whether pass meets the length policy.
func ValidPassword(pass string) bool {
	n := len(pass)
	return n >= minPassLen && n <= maxPassByteLen
}

// Register creates a new account. Names are unique case-insensitively.
func (st *UserStore) Register(name, pass, email string) error {
	if !ValidName(name) {
		return errors.New("invalid characters in name")
	}
	if !ValidPassword(pass) {
		return ErrWeakPassword
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	key := strings.ToLower(name)
	if _, exists := st.byName[key]; exists {
		return errors.New("user already exists")
	}
	st.byName[key] = &userRecord{Name: key, Pass: hash, Email: email}
	return st.persistLocked()
}

// Login verifies credentials, returning the canonical user on
// success. Failure is reported identically for unknown users and bad
// passwords (no user enumeration).
func (st *UserStore) Login(name, pass string) (*User, error) {
	st.mu.RLock()
	rec, ok := st.byName[strings.ToLower(name)]
	st.mu.RUnlock()
	if !ok {
		// Burn comparable time to a hash comparison so timing does
		// not reveal account existence.
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pass))
		return nil, ErrBadCredentials
	}
	if err := bcrypt.CompareHashAndPassword(rec.Pass, []byte(pass)); err != nil {
		return nil, ErrBadCredentials
	}
	return &User{Name: rec.Name, Email: rec.Email, auth: true, login: rec.Name}, nil
}

// dummyHash is compared against when the account does not exist.
var dummyHash = func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), bcrypt.DefaultCost)
	return h
}()

// ErrBadCredentials is the uniform login failure.
var ErrBadCredentials = errors.New("bad username or password")

// User is a runtime identity: a guest or an authenticated account.
type User struct {
	Name  string
	Email string
	auth  bool
	// login is the ACCOUNT name this identity is bound to ("" for
	// guests). Set at /login, carried through /nick (088's rename
	// must not shed or assume a role) and resume — role checks
	// (task 092) read THIS, never the display name.
	login string
}

// Authenticated reports whether this user has logged in.
func (u *User) Authenticated() bool { return u.auth }

// NewGuest mints a guest identity with a cryptographic-random suffix
// (the old Perm(5) scheme allowed exactly 120 names).
func NewGuest() *User {
	var b [6]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		panic("crypto/rand failure: " + err.Error())
	}
	suffix := base64.RawURLEncoding.EncodeToString(b[:])
	return &User{Name: "Guest-" + suffix}
}
