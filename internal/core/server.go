// Package core implements soshell's application logic: the chat hub,
// per-client sessions, the command system, and the stdlib-only user
// store that replaces Tiedot.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// Protocol messages are deliberately semantic (typed fields, no raw
// HTML/CSS/DOM instructions) per the audit: the old DOM-remote-control
// design was a standing XSS hazard.

// Inbound is a decoded client -> server message.
type Inbound struct {
	Type string            `json:"Type"`
	Data map[string]string `json:"Data"`
}

// Outbound is a server -> client message. Data values must be treated
// as text and never injected as markup by the client.
type Outbound struct {
	Type string            `json:"Type"`
	Data map[string]string `json:"Data"`
}

// Outbound message types.
const (
	MsgMessage   = "message"   // Data: {"Kind": ..., "Text": ...}
	MsgStatus    = "status"    // Data: {"Text": ...} — connection/login state line
	MsgPrompt    = "prompt"    // Data: {"Kind": "line"|"secure", "Text": ...}
	MsgInfo      = "info"      // Data: key/value pairs, e.g. command output
	MsgError     = "error"     // Data: {"Text": ...}
	MsgClear     = "clear"     // clear the message list
	MsgFocus     = "focus"     // Data: {"Enabled": "true"|"false"}
	MsgLogin     = "login"     // Data: {"Name": ...}
	MsgLogout    = "logout"    // Data: {"Name": ...}
	MsgJoined    = "joined"    // Data: {"Room": ...}
	MsgLeft      = "left"      // Data: {"Room": ..., "Reason"?: ...} — Reason optional (094 kick/ban)
	MsgUserJoin  = "userjoin"  // Data: {"Room": ..., "User": ...}
	MsgUserLeave = "userleave" // Data: {"Room": ..., "User": ...}
	MsgResume    = "resume"    // Data: {"Token": ..., "Name": ...} — session-resume handshake
	MsgPong      = "pong"      // Data: empty — liveness echo of an inbound ping
)

// writeTimeout bounds a single outbound frame write; sized against
// the gateway's 10s proxy WriteTimeout while still guaranteeing that
// a stalled consumer cannot wedge the writer goroutine.
const writeTimeout = 8 * time.Second

// sendBuf is the per-session outbound queue depth. Bumped 64 -> 128
// alongside MaxRooms (item 66 folded into 62): a slow consumer's
// shared FIFO absorbs a room-cap worth of fan-in bursts before
// drop-on-full discards — head-of-line crowding between rooms is an
// accepted residual (monitor, don't engineer further).
const sendBuf = 128

// Keepalive cadence, sized against the leeforest gateway's 120s idle
// timeout (gateway docs mandate heartbeats every 20-30s) and a
// generous pong grace window. Package vars (not consts) so tests can
// shrink the reap window; production values are set here.
var (
	pingEvery  = 25 * time.Second
	pongWindow = 60 * time.Second
	readWait   = pingEvery + pongWindow
)

// Session couples a websocket connection to per-user state and owns
// the single-writer discipline: all outbound traffic flows through
// send, consumed by one writer goroutine.
type Session struct {
	// send carries outbound messages; writer() is the only consumer,
	// guaranteeing one concurrent write per connection as required by
	// both RFC 6455 and the ws module.
	send chan Outbound
	// control asks the writer goroutine to tear down the connection.
	control chan uint16
	conn    *ws.Conn

	// user is the session identity. Guarded by mu; mutated by the
	// reader goroutine (resume handshake) and command handlers
	// (login/logout).
	user *User

	// remoteIP is the client address captured once at upgrade via
	// the abuse floor's extraction path (remoteIP(r, TrustProxy),
	// task 084) — /ban records it and the /join ban check reads it
	// (094). Written before the session's goroutines start (and
	// before any Hub membership that cross-session readers order
	// through); never mutated after — no lock needed.
	remoteIP string

	// mu guards the fields below. Lock order: Hub.mu -> Session.mu
	// (Hub.Join/Leave hold Hub.mu while mutating the room list) —
	// never reversed.
	mu      sync.Mutex
	closed  bool
	rooms   []string // join-ordered room list (cap MaxRooms); empty = lobby
	onClose func()   // teardown callback, invoked once

	// resumeToken is the raw session-resume token bound to this
	// session ("" when issuance failed). Guarded by mu.
	resumeToken string
}

// NewSession builds a session around a live connection.
func NewSession(conn *ws.Conn, u *User) *Session {
	return &Session{
		send:    make(chan Outbound, sendBuf),
		control: make(chan uint16, 1),
		conn:    conn,
		user:    u,
	}
}

// Rooms returns a snapshot of the rooms this session belongs to, in
// join order (the stored resume order, task 065).
func (s *Session) Rooms() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.rooms))
	copy(out, s.rooms)
	return out
}

// RoomCount returns how many rooms this session belongs to (0 = lobby).
func (s *Session) RoomCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rooms)
}

// SetRoom replaces the room list with a single room ("" clears it).
// Single-room belief setter — production membership changes go
// through Hub.Join/Leave (per-room add/remove); tests construct
// session state directly with this.
func (s *Session) SetRoom(name string) {
	s.mu.Lock()
	if name == "" {
		s.rooms = nil
	} else {
		s.rooms = []string{name}
	}
	s.mu.Unlock()
}

// addRoom appends one room membership (idempotent — membership is a
// set, order is join order). Called by Hub.Join while Hub.mu is held
// (lock order Hub.mu -> Session.mu).
func (s *Session) addRoom(name string) {
	s.mu.Lock()
	for _, r := range s.rooms {
		if r == name {
			s.mu.Unlock()
			return
		}
	}
	s.rooms = append(s.rooms, name)
	s.mu.Unlock()
}

// removeRoom drops one room membership, preserving the join order of
// the rest; the list empties into the lobby.
func (s *Session) removeRoom(name string) {
	s.mu.Lock()
	for i, r := range s.rooms {
		if r == name {
			s.rooms = append(s.rooms[:i], s.rooms[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

// hasRoom reports whether the session is a member of room.
func (s *Session) hasRoom(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rooms {
		if r == name {
			return true
		}
	}
	return false
}

// soleRoom returns the session's only room, or "" when it is in none
// or in several (there is no primary room to fall back on).
func (s *Session) soleRoom() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.rooms) == 1 {
		return s.rooms[0]
	}
	return ""
}

// sendEnqueue delivers m to the outbound queue without blocking the
// caller. It reports false when the session is closed or its queue is
// full (a slow consumer whose writer has already hit a write error
// will be reaped by its reader's next read failure).
func (s *Session) sendEnqueue(m Outbound) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.send <- m:
		return true
	default:
		return false
	}
}

// Convenience senders.

func (s *Session) SendMessage(kind, text string) bool {
	return s.sendEnqueue(Outbound{Type: MsgMessage, Data: map[string]string{
		"Kind": kind, "Text": text}})
}

// Error-frame severity vocabulary (design/frame-classification §2;
// owner-approved 19 Dec). Data["Sev"] rides ERROR frames only —
// everything else derives its alert profile from the frame type in
// the client policy table (091):
//
//	"alert"   — FAILURE of user intent/connection. The DEFAULT when
//	            the key is ABSENT: SendError stamps nothing, so every
//	            pre-existing emission stays alert byte-identically.
//	"notice"  — a handled, expected outcome the user is informed
//	            about, not warned (sevNotice below).
//	"caution" — RESERVED SLOT ONLY: documented, unassigned, emitted
//	            by nothing. Exists so a later re-tier is a one-word
//	            change, not a redesign (owner ruling 19 Dec).
const sevNotice = "notice"

func (s *Session) SendStatus(text string) bool {
	return s.sendEnqueue(Outbound{Type: MsgStatus, Data: map[string]string{"Text": text}})
}

// SendError sends an alert-severity error (Sev absent = alert
// default; see the vocabulary above).
func (s *Session) SendError(text string) bool {
	return s.sendEnqueue(Outbound{Type: MsgError, Data: map[string]string{"Text": text}})
}

// SendNotice sends a notice-severity error: handled, expected
// outcome, informed not warned. The one conversion in this model is
// the resume rejoin-failure loop; nothing else may stamp Sev without
// a ruling (abuse-floor "Slow down." stays alert — owner 19 Dec).
func (s *Session) SendNotice(text string) bool {
	return s.sendEnqueue(Outbound{Type: MsgError, Data: map[string]string{
		"Text": text, "Sev": sevNotice}})
}

func (s *Session) SendInfo(lines map[string]string) bool {
	return s.sendEnqueue(Outbound{Type: MsgInfo, Data: lines})
}

func (s *Session) SendPrompt(kind, text string) bool {
	return s.sendEnqueue(Outbound{Type: MsgPrompt, Data: map[string]string{
		"Kind": kind, "Text": text}})
}

// SendFocus asks the client to grab (or release) input focus.
func (s *Session) SendFocus(enabled bool) bool {
	return s.sendEnqueue(Outbound{Type: MsgFocus, Data: map[string]string{
		"Enabled": strconv.FormatBool(enabled)}})
}

// writer drains the outbound queue and writes frames to the
// connection. Exactly one such goroutine exists per session, making
// it the sole writer on the socket (the audit's fatal flaw: the old
// hub and the listener both wrote).
func (s *Session) writer() {
	defer s.finish()
	for {
		select {
		case m := <-s.send:
			b, err := json.Marshal(m)
			if err != nil {
				log.Printf("core: marshal: %v", err)
				continue
			}
			if err := s.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
				return
			}
			if err := s.conn.WriteMessage(ws.TextMessage, b); err != nil {
				return
			}
		case code := <-s.control:
			_ = s.conn.CloseWithCode(code)
			return
		}
	}
}

// Close requests connection teardown: the writer sends a close frame
// and stops, then finish() releases hub membership. Safe from any
// goroutine; only the first call proceeds.
func (s *Session) Close(code uint16) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	select {
	case s.control <- code:
	default:
	}
}

// finish runs once when the writer goroutine exits, releasing hub
// membership and closing the socket as a belt-and-braces measure.
func (s *Session) finish() {
	s.mu.Lock()
	cb := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	_ = s.conn.Close()
	if cb != nil {
		cb()
	}
}

// Name returns the display name of the session's user.
func (s *Session) Name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.user.Name
}

// LoginName returns the ACCOUNT name this session is bound to ("" for
// guests). Role checks (task 092) key on THIS, never the display
// name — /nick changes Name only.
func (s *Session) LoginName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.user.login
}

// RemoteIP returns the client address captured at upgrade ("" when
// the session was built outside ServeWS — test harnesses).
func (s *Session) RemoteIP() string {
	return s.remoteIP
}

// setUser replaces the session identity (login/logout/resume).
func (s *Session) setUser(u *User) {
	s.mu.Lock()
	s.user = u
	s.mu.Unlock()
}

// User returns the session's current identity.
func (s *Session) User() *User {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.user
}

// setResumeToken binds a fresh resume token to this session.
func (s *Session) setResumeToken(tok string) {
	s.mu.Lock()
	s.resumeToken = tok
	s.mu.Unlock()
}

// resumeTokenOf returns the session's current resume token ("": none).
func (s *Session) resumeTokenOf() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeToken
}

// mintResumeToken mints a replacement token for the session's current
// identity and join-ordered room set and binds it, returning the
// reissue frame WITHOUT enqueueing it. Callers that must complete
// token retirement before any client-visible frame goes out (item 47:
// handleResume) enqueue the frame themselves once retirement
// finishes. Best-effort: on persistence failure the session continues
// without a new token and nil is returned (a live token beats a dead
// one).
func (s *Session) mintResumeToken(reg *TokenRegistry) *Outbound {
	if reg == nil {
		return nil
	}
	tok, err := reg.Mint(s.Name(), s.User().Authenticated(), s.Rooms())
	if err != nil {
		log.Printf("core: mint resume token: %v", err)
		return nil
	}
	s.setResumeToken(tok)
	return &Outbound{Type: MsgResume, Data: map[string]string{
		"Token": tok, "Name": s.Name()}}
}

// issueResumeToken mints a token for the session's current identity and
// room, retires the session's PREVIOUS token, binds the new one, and
// sends the outbound resume frame. Sweep B7: retirement keeps ONE live
// token per session — without it the connect mint outlives a /login
// reissue (both resumable on the sliding 7-day TTL) and /logout's
// delete of the current token leaves the predecessor orphaned.
// Retirement runs only after a SUCCESSFUL mint and BEFORE the frame
// goes out (item-47 discipline, same as handleResume): on persistence
// failure the old token stays bound and live (a live token beats a
// dead one — mintResumeToken's fallback). The registry itself still
// replaces nothing (resume.go Mint): deletion is the caller's job,
// and this is the caller for connect and /login. handleResume keeps
// its own retirement and does not come through here.
// Best-effort: on failure the session simply continues without a token.
func (s *Session) issueResumeToken(reg *TokenRegistry) {
	old := s.resumeTokenOf()
	f := s.mintResumeToken(reg)
	if f == nil {
		return
	}
	if after := s.resumeTokenOf(); old != "" && old != after {
		reg.Delete(old)
	}
	s.sendEnqueue(*f)
}

// Server owns the shared infrastructure and exposes the HTTP
// handler that upgrades and serves websocket sessions.
type Server struct {
	Hub   *Hub
	Store *UserStore

	// AllowOrigin, when non-empty, is the single permitted Origin for
	// websocket upgrades (e.g. "https://soshell.leeforest.dev"). Empty
	// allows any Origin — suitable only for local development.
	AllowOrigin string

	// TrustProxy enables trusting X-Forwarded-For from any client.
	// Enable ONLY when running behind a trusted reverse proxy (the
	// leeforest gateway) which sanitizes inbound XFF chains. When
	// true, the client IP for rate limiting is taken from the
	// rightmost XFF entry — the address the proxy actually observed.
	// When false (direct exposure / local dev), XFF is ignored.
	TrustProxy bool

	// LoginLimiter throttles failed logins per account and per IP.
	// Nil selects the package default (5 fails, 30s first block,
	// doubling to 15m).
	LoginLimiter *Limiter

	// ChatLimiter throttles chat lines per session and per remote IP
	// (abuse floor, task 084). Nil selects the package default
	// (burst 5, refill 1 per 2s).
	ChatLimiter *ChatLimiter

	// CommandLimiter throttles COMMANDS per session and per remote
	// IP (sweep B1 — bounds the mutator/persist amplification).
	// Nil selects the package default (burst 8, refill 1 per 1s).
	CommandLimiter *ChatLimiter

	// ConnectLimiter bounds WebSocket upgrades per remote IP (sweep
	// B2 — the connect path mints a token and persists the store).
	// Nil selects the package default (burst 10, refill 1 per 5s).
	ConnectLimiter *ConnectLimiter

	// GlobalAdmins is the set of server-operator account names
	// (lowercase; task 092, owner amendment 1): configured at
	// startup from the -admin flag — a server-config act, never
	// chat-mutable. Supersedes room powers in any room. Nil/empty
	// = no operators.
	GlobalAdmins map[string]bool

	// Live-session registry (item 34, incident G7): the Hub only knows
	// room members, so lobby sessions are invisible to it and the hub
	// cannot enumerate every live websocket. This registry tracks every
	// ServeWS session from upgrade to onClose so shutdown can close
	// them all. Guarded by regMu.
	regMu    sync.Mutex
	sessions map[*Session]struct{}
}

// track registers a live session; called once at ServeWS entry.
func (srv *Server) track(sess *Session) {
	srv.regMu.Lock()
	defer srv.regMu.Unlock()
	if srv.sessions == nil {
		srv.sessions = map[*Session]struct{}{}
	}
	srv.sessions[sess] = struct{}{}
}

// untrack removes a session; called once from the onClose/finish path.
func (srv *Server) untrack(sess *Session) {
	srv.regMu.Lock()
	defer srv.regMu.Unlock()
	delete(srv.sessions, sess)
}

// liveSessions snapshots the registered sessions under the lock.
func (srv *Server) liveSessions() []*Session {
	srv.regMu.Lock()
	defer srv.regMu.Unlock()
	out := make([]*Session, 0, len(srv.sessions))
	for s := range srv.sessions {
		out = append(out, s)
	}
	return out
}

// CloseAllWebsockets requests teardown of every live session with the
// given close code (1001 GoingAway on shutdown). Safe from any
// goroutine: Session.Close is a non-blocking enqueue onto each
// writer's control channel, and post-item-32 the writer sends the
// close frame and tears down. Sessions that are mid-handshake race
// benignly: their ServeWS registers before the first read, so a
// close enqueued after registration is honored; one that upgrades
// after the snapshot is missed — acceptable, the kernel FIN covers
// it, and Drain's http.Server.Shutdown has already stopped accepts.
func (srv *Server) CloseAllWebsockets(code uint16) {
	for _, s := range srv.liveSessions() {
		s.Close(code)
	}
}

// Drain performs the ordered shutdown sequence (item 34, incident
// G7): close frames first so they hit the wire immediately, THEN the
// HTTP drain — http.Server.Shutdown does not touch hijacked
// (websocket) connections, so without the explicit close-all every
// restart FIN'd live clients with no close frame (item 32 proof c).
//
// After Shutdown, Drain WAITS (within the ctx budget) for the
// session registry to empty: untracking happens in each writer's
// finish()/onClose path, so an empty registry proves every close
// frame was written and flushed before we return — process exit can
// then never truncate the last frames (the first prod attempt raced
// exactly that: CloseAll enqueued, Shutdown returned instantly, main
// exited mid-flush, clients saw bare EOF).
// This is the exact sequence main.go's SIGTERM/SIGINT handler runs,
// factored callable for the in-package shutdown test.
func (srv *Server) Drain(ctx context.Context, httpSrv *http.Server) error {
	srv.CloseAllWebsockets(1001) // GoingAway: server shutting down
	err := httpSrv.Shutdown(ctx)
	if err == nil || ctx.Err() == nil {
		// Bounded wait for writer flushes; ctx may already be expired
		// (Shutdown "forced" case) in which case skip — exiting now
		// matches the previous best-effort behavior.
		for len(srv.liveSessions()) > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	return err
}

// ServeWS upgrades the request and runs one session to completion.
// It returns when the session ends; disconnection cleanup is handled
// by finish() callbacks.
func (srv *Server) ServeWS(w http.ResponseWriter, r *http.Request) {
	if srv.AllowOrigin != "" && r.Header.Get("Origin") != srv.AllowOrigin {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	// Connection floor (sweep B2): keyed on the SAME remoteIP the
	// session and every other limiter use (the trust-proxy question
	// B9 is unchanged — whatever remoteIP returns is the key).
	// Rejected at the HTTP layer BEFORE ws.Upgrade: no session, no
	// token mint, no store persist — the stronger stop (a client
	// that passes this gate and then floods commands is already
	// bounded by 108's floor).
	ip := remoteIP(r, srv.TrustProxy)
	if !srv.connectLimiter().Allow(ip) {
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		if he, ok := err.(ws.HandshakeError); ok {
			log.Printf("core: websocket handshake from %s: %v", r.RemoteAddr, he)
		}
		return
	}

	sess := NewSession(conn, NewGuest())
	ctx := NewCtx(sess, srv.Hub, srv.Store)
	sess.remoteIP = ip // 094: ban record + join check read the session's copy
	ctx.RemoteIP = ip
	ctx.LoginLimiter = srv.loginLimiter()
	ctx.ChatLimiter = srv.chatLimiter()
	ctx.CommandLimiter = srv.commandLimiter()
	ctx.GlobalAdmins = srv.GlobalAdmins

	srv.track(sess)
	var done sync.WaitGroup
	done.Add(1)
	sess.onClose = func() {
		srv.untrack(sess)
		// Leave ALL rooms the session belongs to, one userleave
		// per room (skip = sess: leaves exclude the sender).
		for _, room := range sess.Rooms() {
			if srv.Hub.Leave(room, sess) {
				srv.Hub.BroadcastTyped(room, Outbound{Type: MsgUserLeave, Data: map[string]string{
					"Room": room, "User": sess.Name()}}, sess)
			}
		}
		done.Done()
	}

	go sess.writer()
	go ctx.Handle()
	sess.SendFocus(true)
	// Issue the session's first resume token (guests at connect;
	// accounts reissue on /login).
	sess.issueResumeToken(srv.Store.Tokens)

	defer log.Printf("core: %s disconnected", conn.RemoteAddr())
	defer sess.Close(1000)
	defer ctx.CloseDrain()
	log.Printf("core: %s connected", conn.RemoteAddr())

	// Reader loop: all state mutation for this session happens here
	// (plus in its command handlers), giving every field a single
	// owning goroutine.
	err = srv.readLoop(ctx, sess, conn)
	if err != nil && !isNormalClose(err) {
		log.Println("core: session end:", err)
	}
	// Unconditional close, NOT deferred: the deferred Close at the top
	// never ran — defres fire after this body completes, and the body is
	// parked in done.Wait() below, which only unblocks when onClose
	// fires, which only happens when the writer exits, which only
	// happens once a control message (or send failure) wakes it. A peer
	// disconnect produces neither, so the writer parked forever and the
	// session never tore down (socket leak, no close frame, no
	// "disconnected" log). Closing here enqueues 1000 on s.control, the
	// writer wakes, and teardown completes. When the PEER initiated the
	// close, readLoop has already echoed a close frame and marked the
	// conn closed, so the writer's CloseWithCode fails harmlessly and
	// it still exits; do not dedupe the two paths.
	sess.Close(1000)
	done.Wait()
}

// readLoop is the single reader goroutine: it processes inbound
// frames, maintains keepalive deadlines, and drives the prompt
// multiplexing that Dispatch performs.
//
// Inbound frames are legacy-protocol text lines (the current client
// sends bare strings); the JSON envelope below is the semantic
// protocol the rewritten client will speak. Both are accepted here.
func (srv *Server) readLoop(ctx *Ctx, sess *Session, conn *ws.Conn) error {
	// Control frames (ping/pong) consumed inside ReadMessage count as
	// liveness: arm the idle refresh so a ponging-but-data-idle client
	// is not reaped (auditor finding F1). A silent client — nothing on
	// the wire at all — still hits the deadline and is reaped.
	conn.SetIdleRefresh(readWait)
	if err := conn.SetReadDeadline(time.Now().Add(readWait)); err != nil {
		return err
	}

	stop := make(chan struct{})
	defer close(stop)
	go srv.keepalive(sess, conn, stop)

	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		// Any successfully processed data message refreshes the
		// deadline (non-text too — it is still proof of liveness).
		if err := conn.SetReadDeadline(time.Now().Add(readWait)); err != nil {
			return err
		}
		if mt != ws.TextMessage {
			continue
		}
		if json.Valid(data) {
			var in Inbound
			if err := json.Unmarshal(data, &in); err == nil && in.Type != "" {
				// Client liveness watchdog: echo a ping as a pong, on
				// the reader goroutine but through the single-writer
				// send queue. Handled ahead of Route — an explicit
				// guard, not a reliance on passthrough accident —
				// and never broadcast to the room.
				if in.Type == "ping" {
					sess.sendEnqueue(Outbound{Type: MsgPong, Data: map[string]string{}})
					continue
				}
				// Resume handshake: handled here on the reader goroutine,
				// ahead of command dispatch, so identity binding is
				// atomic with connect.
				if in.Type == "resume" {
					srv.handleResume(sess, in.Data["Token"])
					continue
				}
				ctx.Route(in.Data["Text"], in.Data["Room"])
				continue
			}
		}
		// Legacy raw-line protocol: bare text frames (untagged).
		ctx.Route(string(data), "")
	}
}

// keepalive pings the client every pingEvery so the leeforest
// gateway's 120s idle timeout never fires, and enforces the read
// deadline window (browser clients answer pings automatically; a
// client that stops answering gets its session reaped by the read
// deadline in readLoop).
//
// A failed Ping means the socket is unwritable (dead peer, wedged
// TCP): the session is torn down via sess.Close (auditor finding
// F2 — a bare return here previously left reader/writer alive,
// accumulating ghost sessions in CLOSE_WAIT). Close is safe from any
// goroutine; the close frame is written by the writer goroutine via
// the control channel, per the single-writer discipline.
func (srv *Server) keepalive(sess *Session, conn *ws.Conn, stop <-chan struct{}) {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := conn.Ping(); err != nil {
				log.Printf("core: keepalive ping failed for %s: %v; closing session", sess.Name(), err)
				sess.Close(1011)
				return
			}
		}
	}
}

// handleResume applies an inbound resume token on the reader
// goroutine (atomic with connect, ahead of command dispatch). A valid,
// unexpired token binds identity and rejoins the last room. With NO
// token presented (fresh visitor, private mode) the fresh-guest
// session stays untouched and fully silent. With a token presented
// but rejected (bad signature, unknown hash, expired), the client
// still falls back to a fresh guest but is told so explicitly — a
// silent fallback left phantom-logged-in UI state behind (auditor
// finding F3, amends the original "silent" design).
//
// On success a REPLACEMENT token is minted after the rejoin (so its
// room set reflects the rejoined state) and the reissue frame is
// enqueued: the client stores the last resume frame it sees, which
// without the reissue would be the connect-time mint that this
// handler retires — leaving the client holding a dead token and
// turning every later resume into reject-churn. On mint failure
// the presented token stays bound, nothing is deleted, and the
// sweep-B6 claim is released (issueResumeToken's best-effort
// semantics: a live token beats a dead one).
//
// ORDERING (item 47): token retirement (mint + Delete + persist)
// completes BEFORE any client-visible frame (login/status/message/
// joined/reissue) is enqueued. The wire order of those frames is
// unchanged; only the server-side timing moves, closing the brief
// dual-live-token window (item 30) and keeping test t.TempDir
// cleanup from racing persistLocked's CreateTemp.
// restoreFail is one skipped room in handleResume's per-failure
// emission (065 wire position: after the joined acks, before the
// reissue) — an invalid stored name (notice), a ban refusal (alert,
// task 096), or an over-cap refusal (notice, sweep B5). The two
// bools are mutually exclusive by construction: the ban gate runs
// first and continues.
type restoreFail struct {
	room    string
	banned  bool
	overCap bool
}

func (srv *Server) handleResume(sess *Session, token string) {
	reg := srv.Store.Tokens
	if token == "" || reg == nil {
		return
	}
	// Verify-and-claim (sweep B6): the claim lands in the same
	// critical section as the verify, so a concurrent second
	// presenter of this token fails outright — one identity, one
	// binding. The claim is released by the retirement Delete below
	// (success) or Unclaim on the mint-failure path; there is no
	// early return between here and that release.
	e, ok := reg.VerifyAndClaim(token)
	if !ok {
		// Presented but rejected (unknown, expired, or claimed by a
		// concurrent resume): notify (sendEnqueue routes via the
		// writer goroutine; single-writer discipline intact), then
		// fall back to the fresh-guest session as before.
		sess.SendError("Session could not be restored; connecting as guest.")
		return
	}
	old := sess.resumeTokenOf() // the session's connect-time mint
	// Restore identity: authenticated accounts regain their account;
	// otherwise the stored (guest) name is restored as a non-auth
	// identity so guest continuity works.
	var u *User
	if e.Auth {
		u = &User{Name: e.Name, auth: true}
		// Role keying (092): retain the ACCOUNT name when the
		// restored display name still IS one — a renamed authed
		// user (088 edge) resumes without a login name and
		// regains roles only by re-login (documented).
		if srv.Store.HasAccount(e.Name) {
			u.login = e.Name
		}
	} else {
		u = &User{Name: e.Name}
	}
	sess.setUser(u)
	sess.setResumeToken(token)
	// REJOIN-ALL-EAGER (task 065, owner decision 4): every stored
	// room is rejoined BEFORE minting the replacement (item 47 — the
	// mint reflects the restored set). Hub.Join is total: rooms that
	// died (empty-GC/restart) are recreated; only a stored name that
	// fails ValidRoom is a true restore failure (targeted notice
	// after retirement, below). Ban-checked rooms are skipped too
	// (096, gate at the call site — never inside Hub.Join), and the
	// MaxRooms cap is enforced here as well (sweep B5 — same
	// call-site discipline; Hub.Join stays total).
	var rejoined []string
	var failed []restoreFail
	var tokenDropped []string
	for _, room := range e.Rooms {
		if room == "" {
			continue // defensive: never stored; no notice
		}
		if !ValidRoom(room) {
			failed = append(failed, restoreFail{room: room})
			continue
		}
		// Ban gate (096): the durable account+IP record decides,
		// same check and semantics as /join — an offline ban
		// (recorded after disconnect) no longer walks back in on
		// reconnect. Runs BEFORE the cap gate so a room that is
		// both banned and over-cap keeps the honest ban refusal.
		// Skip the Join (Hub.Join stays total for everyone else)
		// and surface in the per-failure position below.
		if isBanned(srv.Store, sess, room) {
			tokenDropped = append(tokenDropped, room)
			failed = append(failed, restoreFail{room: room, banned: true})
			continue
		}
		// Cap gate (sweep B5): the LIVE count decides — a fresh
		// resume starts at 0 and grows as the loop joins; a
		// session that presented a resume AFTER joining rooms
		// (server.go's resume path is reachable any time) starts
		// wherever it is. Re-joins of rooms already held are
		// idempotent (count does not grow) and MUST pass the
		// gate — skipping them would drop a legitimately-held
		// room listed in the token. Token-set drops happen AFTER
		// the loop (shared with the ban gate): RemoveRoom shifts
		// the stored slice in place and e.Rooms (from Verify)
		// shares that backing array — mutating it mid-iteration
		// would corrupt the remaining rooms.
		if !sess.hasRoom(room) && sess.RoomCount() >= MaxRooms {
			tokenDropped = append(tokenDropped, room)
			failed = append(failed, restoreFail{room: room, overCap: true})
			continue
		}
		srv.Hub.Join(room, sess)
		rejoined = append(rejoined, room)
	}
	// Resume-entry hygiene (096 F4 mirror + sweep B5): drop the
	// refused rooms (banned or over-cap) from the presented token's
	// stored set so a mint-failure fallback (presented token stays
	// bound) does not re-attempt every reconnect. Deferred past the
	// iteration — see the aliasing note in the cap-gate comment.
	for _, room := range tokenDropped {
		reg.RemoveRoom(token, room)
	}
	// Retire tokens FIRST (item 47): mint the replacement, retire the
	// presented token and the connect-mint, persist — all complete
	// before any client-visible frame is enqueued. Mint-failure path
	// unchanged: on failure the presented token stays bound, nothing
	// is deleted (after == token skips the Deletes), and the sweep-B6
	// claim is released via Unclaim — the entry stays live and
	// unconsumed (mint failure beats claim), only the single-flight
	// lock drops.
	var reissue *Outbound
	if f := sess.mintResumeToken(reg); f != nil {
		reissue = f
	}
	if after := sess.resumeTokenOf(); after != "" && after != token {
		reg.Delete(token)
		if old != "" && old != token && old != after {
			reg.Delete(old)
		}
	} else {
		reg.Unclaim(token)
	}
	// Client-visible frames AFTER retirement. Wire order: login /
	// status / "resumed" once, then per-room joined + userjoin in
	// stored order, restore-failure notices, reissue last (task 065;
	// repeated joined frames are fine — the client's ensureRoomTab
	// is idempotent and the last activates).
	sess.sendEnqueue(Outbound{Type: MsgLogin, Data: map[string]string{"Name": u.Name}})
	sess.SendStatus(u.Name)
	sess.SendMessage("system", "Session resumed. Welcome back, "+u.Name)
	for _, room := range rejoined {
		// Topic hydration on resume (design/topic-header §3):
		// the joined Data gains Topic iff a topic is set —
		// absence-means-nothing, same discipline as Reason 094 /
		// Sev 090. The LIVE /join ack deliberately does NOT carry
		// this key (§8.3: greeting-only there, no double-fire).
		joined := map[string]string{"Room": room}
		if tp := srv.Store.GetTopic(room); tp != "" {
			joined["Topic"] = tp
		}
		sess.sendEnqueue(Outbound{Type: MsgJoined, Data: joined})
		srv.Hub.BroadcastTyped(room, Outbound{Type: MsgUserJoin, Data: map[string]string{
			"Room": room, "User": u.Name}}, nil)
	}
	for _, f := range failed {
		if f.banned {
			// 096 copy decision: honest refusal, byte-identical
			// to /join's ban line — one vocabulary, and the
			// banned user learns the true reason instead of a
			// vague retry-forever notice. Sev ABSENT = alert
			// (flag-(b): restoring membership IS user intent;
			// the refusal is its failure) — riding resume
			// machinery does NOT demote it to notice.
			sess.SendError("You are banned from " + f.room + ".")
			continue
		}
		if f.overCap {
			// B5 copy choice (recorded): "Could not rejoin <room>
			// (room limit)." — the generic line alone would hide
			// the cause; a standalone /connect-style "You may join
			// at most N rooms." would repeat N times. Notice
			// severity per 090 (handled restore outcome, never
			// alert). Period is explicit — endSentence would leave
			// a ")"-final string unpunctuated.
			sess.SendNotice("Could not rejoin " + f.room + " (room limit).")
			continue
		}
		// Task 074: punctuation absorption — registry names are
		// NOT ValidRoom-checked, so "bad name!" must not compose
		// to "!." (endSentence lives in commands.go).
		// Sev notice (090): a handled per-room restore outcome the
		// user is informed about, not warned — the verdict set
		// (joined acks / eviction / reissue) already landed.
		sess.SendNotice(endSentence("Could not rejoin " + f.room))
	}
	if reissue != nil {
		sess.sendEnqueue(*reissue)
	}
}

// isNormalClose reports whether err is a routine end-of-session
// condition (peer close or a read deadline expiry), not worth logging
// as an error.
func isNormalClose(err error) bool {
	var ce ws.CloseError
	if errors.As(err, &ce) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return errors.Is(err, io.EOF)
}

// remoteIP extracts the client IP for rate limiting. When
// trustProxy is true, the rightmost X-Forwarded-For entry wins — a
// trusted reverse proxy appends the address it actually saw, so
// client-supplied spoof entries to its left are ignored. Otherwise
// the socket address is used and XFF is unconditionally ignored.
func remoteIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			// Rightmost, trimmed of whitespace and optional port.
			entry := strings.TrimSpace(parts[len(parts)-1])
			if entry != "" {
				return entry
			}
		}
	}
	addr := r.RemoteAddr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// ensure interfaces used above remain satisfied across refactors.
var (
	_ = strings.TrimSpace
	_ = ws.TextMessage
)
