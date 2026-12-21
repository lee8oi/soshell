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

// --- Chat abuse floor (task 084; design/feature-gaps §4 FG-A) ---

// bucket is a token bucket: it starts full at burst tokens and
// refills one token per `every`. noticed marks a throttle episode —
// set on the first drop, cleared by the next accepted line, so the
// sender sees exactly one throttle error per episode.
type bucket struct {
	tokens  float64
	last    time.Time
	noticed bool
}

// refill tops the bucket up for elapsed time, capped at burst. The
// first call fills a fresh bucket.
func (b *bucket) refill(now time.Time, burst int, every time.Duration) {
	if b.last.IsZero() {
		b.tokens = float64(burst)
		b.last = now
		return
	}
	if d := now.Sub(b.last); d > 0 {
		b.tokens += float64(d) / float64(every)
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.last = now
	}
}

// ChatLimiter is the chat abuse floor: a token bucket per session
// plus one per remote IP, so a flood is stopped both within a
// session and across fresh sessions from the same address (task 084;
// design §4 FG-A, owner-adopted 19 Dec).
//
// Like Limiter, state is in-memory only — a restart clears it, and
// the IP map grows with distinct addresses (no eviction; same stance
// as the login Limiter). IP-hopping is accepted as unstoppable (no
// accounts required to chat); no blocklists, no fingerprinting.
type ChatLimiter struct {
	mu    sync.Mutex
	burst int
	every time.Duration
	ips   map[string]*bucket
	now   func() time.Time // injectable for tests
}

// NewChatLimiter builds a limiter granting burst tokens per key,
// refilling one token per every.
func NewChatLimiter(burst int, every time.Duration) *ChatLimiter {
	return &ChatLimiter{
		burst: burst,
		every: every,
		ips:   map[string]*bucket{},
		now:   time.Now,
	}
}

// defaultChatLimiter is the production chat policy when a Server does
// not configure one: burst 5, one token per 2 seconds (the
// designer's proposal, owner-adopted 19 Dec).
var defaultChatLimiter = NewChatLimiter(5, 2*time.Second)

// Allow applies the floor to one chat line: sess is the sending
// session's own bucket (owned by its Ctx, touched only from the
// handler goroutine), ip the bucket shared by every session from that
// address. Both must hold a token, and both consume only when both
// allow. Returns (ok, notice): ok=false drops the line;
// notice=true means show the one-per-episode throttle error (the
// first drop after an accepted line — later drops stay silent, so a
// flood cannot amplify into an error storm).
func (cl *ChatLimiter) Allow(sess *bucket, ip string) (ok, notice bool) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	now := cl.now()
	sess.refill(now, cl.burst, cl.every)
	ib, exists := cl.ips[ip]
	if !exists {
		ib = &bucket{}
		cl.ips[ip] = ib
	}
	ib.refill(now, cl.burst, cl.every)
	if sess.tokens >= 1 && ib.tokens >= 1 {
		sess.tokens--
		ib.tokens--
		sess.noticed = false
		return true, false
	}
	if !sess.noticed {
		sess.noticed = true
		return false, true
	}
	return false, false
}

// chatLimiter returns the server's configured chat limiter or the
// package default.
func (srv *Server) chatLimiter() *ChatLimiter {
	if srv.ChatLimiter != nil {
		return srv.ChatLimiter
	}
	return defaultChatLimiter
}

// defaultCommandLimiter is the production COMMAND floor (sweep B1)
// when a Server does not configure one: burst 8 — one full
// MaxRooms multi-join fits a single bucket — refilling one token per
// second. Chosen numbers (084 precedent: record them): tighter
// cadence than chat's 2s because every gated command can trigger a
// full persistLocked (marshal + temp file + rename under store.mu)
// where a chat line is memory-only broadcast; the per-IP bucket
// bounds aggregate write amplification per address. Same burst for
// the session and IP buckets (ChatLimiter's single-parameter shape;
// NAT households share the IP allowance — the same accepted stance
// as the chat floor). TestMain swaps this for an effectively
// unlimited instance so the wire suite (every session from
// 127.0.0.1) is not throttled by one shared address bucket; the
// floor's behavior is pinned by direct-ctx tests that inject their
// own instance.
var defaultCommandLimiter = NewChatLimiter(8, time.Second)

// commandLimiter returns the server's configured command limiter or
// the package default.
func (srv *Server) commandLimiter() *ChatLimiter {
	if srv.CommandLimiter != nil {
		return srv.CommandLimiter
	}
	return defaultCommandLimiter
}

// --- Connection floor (sweep B2) ---

// ConnectLimiter bounds WebSocket upgrades per remote IP (sweep B2):
// every connect mints a resume token and persists the whole store,
// so socket-level churn is the persist-amplification source. Per-IP
// only — no session exists yet at the gate — using the same `bucket`
// refill machinery as the chat/command floors. In-memory like every
// other limiter here (a restart clears the state — accepted stance,
// same trade as the login Limiter).
type ConnectLimiter struct {
	mu    sync.Mutex
	burst int
	every time.Duration
	ips   map[string]*bucket
	now   func() time.Time // injectable for tests
}

// NewConnectLimiter builds a limiter granting burst connects per IP,
// refilling one token per every.
func NewConnectLimiter(burst int, every time.Duration) *ConnectLimiter {
	return &ConnectLimiter{
		burst: burst,
		every: every,
		ips:   map[string]*bucket{},
		now:   time.Now,
	}
}

// Allow consumes one connect token for ip, reporting whether the
// upgrade may proceed. No episode flag: the rejection is an HTTP
// 429 at the gate, not a chat-line error that could storm.
func (cl *ConnectLimiter) Allow(ip string) bool {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	now := cl.now()
	b, exists := cl.ips[ip]
	if !exists {
		b = &bucket{}
		cl.ips[ip] = b
	}
	b.refill(now, cl.burst, cl.every)
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// defaultConnectLimiter is the production connect policy when a
// Server does not configure one: burst 10, refill 1 per 5s. Numbers
// (084 precedent — record them): burst 10 absorbs a household-behind-
// one-NAT reconnecting together (every browser is one socket) and a
// post-deploy reconnect of a whole page set; 1 per 5s (12/min
// sustained) still bounds an attacker's mint+persist rate per
// address to something tiny while staying far above any legitimate
// refresh cadence. Reconnect storms after a server blip are the
// main legit burst — 10 covers them without lockout. TestMain swaps
// this for an effectively unlimited instance so the wire suite
// (every dial from 127.0.0.1) is not throttled by one shared
// address bucket; the floor's behavior is pinned by an in-package
// test that injects its own instance.
var defaultConnectLimiter = NewConnectLimiter(10, 5*time.Second)

// connectLimiter returns the server's configured connect limiter or
// the package default.
func (srv *Server) connectLimiter() *ConnectLimiter {
	if srv.ConnectLimiter != nil {
		return srv.ConnectLimiter
	}
	return defaultConnectLimiter
}
