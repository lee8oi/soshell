package core

import (
	"sync"
	"time"
)

// Limiter is a small in-memory failed-attempt tracker with
// escalating temporary blocks. It is intended for login throttling:
// keyed twice per attempt (account name and remote IP), so neither a
// distributed attack on one account nor account-hopping from one IP
// slips past the threshold.
//
// State is not persisted; a restart clears blocks, which is an
// acceptable trade at this stage (blocks are short and the goal is
// slowing online guessing, not durable punishment).
type Limiter struct {
	mu       sync.Mutex
	entries  map[string]*limEntry
	maxFails int
	base     time.Duration    // first block duration
	maxBlock time.Duration    // block ceiling
	now      func() time.Time // injectable for tests
}

// limEntry tracks consecutive failures for one key.
type limEntry struct {
	fails        int
	lastBlock    time.Duration
	blockedUntil time.Time
}

// NewLimiter builds a limiter allowing maxFails consecutive failures
// per key before a block; the first block lasts base and doubles on
// each subsequent lockout up to maxBlock.
func NewLimiter(maxFails int, base, maxBlock time.Duration) *Limiter {
	return &Limiter{
		entries:  map[string]*limEntry{},
		maxFails: maxFails,
		base:     base,
		maxBlock: maxBlock,
		now:      time.Now,
	}
}

// defaultLoginLimiter is the login throttling policy used when a
// Server does not configure one: 5 strikes, 30s first block,
// doubling to a 15-minute ceiling.
var defaultLoginLimiter = NewLimiter(5, 30*time.Second, 15*time.Minute)

// Allow reports whether an attempt on key is permitted right now.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return true
	}
	return l.now().After(e.blockedUntil)
}

// Fail records a failed attempt on key, blocking the key when the
// failure count reaches the threshold. Blocks escalate: base doubled
// per lockout cycle, capped at maxBlock.
func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		e = &limEntry{}
		l.entries[key] = e
	}
	e.fails++
	if e.fails >= l.maxFails {
		if e.lastBlock == 0 {
			e.lastBlock = l.base
		} else if e.lastBlock < l.maxBlock {
			e.lastBlock *= 2
		}
		if e.lastBlock > l.maxBlock {
			e.lastBlock = l.maxBlock
		}
		e.blockedUntil = l.now().Add(e.lastBlock)
		e.fails = 0
	}
}

// Success clears the failure history for key (a legitimate login
// should not be punished for old, expired mistakes).
func (l *Limiter) Success(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

// loginLimiter returns the server's configured limiter or the
// package default.
func (srv *Server) loginLimiter() *Limiter {
	if srv.LoginLimiter != nil {
		return srv.LoginLimiter
	}
	return defaultLoginLimiter
}
