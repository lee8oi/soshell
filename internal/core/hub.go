package core

import (
	"sort"
	"strings"
	"sync"
)

// Hub owns the room registry and mediates membership. All state is
// guarded by mu, eliminating the unsynchronized map races from the
// audit (servers, connections, users, guestlist). Lock order:
// Hub.mu -> Session.mu (Join/Leave mutate the session's room set
// while holding mu) — never reversed.
type Hub struct {
	mu    sync.Mutex
	rooms map[string]map[*Session]struct{}
}

// MaxRooms caps how many rooms one session may belong to at once
// (owner-decided 8, 16 Dec; folded in from item 66): bounds resume
// rejoin cost, registry size, and per-session fan-in. Enforced by
// /connect — Hub.Join itself stays total (resume relies on that).
const MaxRooms = 8

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{rooms: map[string]map[*Session]struct{}{}}
}

// Join adds sess to room (per-room idempotent — membership is a set).
// It reports the member count prior to the join, so the caller can
// send a userjoin typed frame when the room was previously empty or
// notify existing members.
func (h *Hub) Join(room string, sess *Session) (existing int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.rooms[room]
	if !ok {
		set = map[*Session]struct{}{}
		h.rooms[room] = set
	}
	existing = len(set)
	set[sess] = struct{}{}
	sess.addRoom(room)
	return existing
}

// Leave removes sess from the given room and reports whether it was
// a member. The room is deleted when it empties (the old hub leaked
// empty servers, and worse, deleted while clients still held sends
// directed at them).
func (h *Hub) Leave(room string, sess *Session) (wasMember bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if room == "" {
		return false
	}
	set, ok := h.rooms[room]
	if !ok {
		return false
	}
	if _, member := set[sess]; !member {
		return false
	}
	delete(set, sess)
	sess.removeRoom(room)
	if len(set) == 0 {
		// Membership GC only. Durable room records (founders, ops,
		// topics, bans — task 092) live in the UserStore and are
		// NEVER pruned here: they outlive room emptiness by owner
		// rule (clearing is an explicit admin action).
		delete(h.rooms, room)
	}
	return true
}

// Broadcast delivers msg to every member of room except skip (the
// sender). Every chat frame carries the target Room so clients route
// per tab (task 63). Delivery is non-blocking: slow sessions drop
// messages rather than wedging the room (see Session.sendEnqueue).
// Membership snapshot is taken under the lock; delivery happens after
// release so a stalled socket can never block the lock holder.
func (h *Hub) Broadcast(room, fromName, text string, skip *Session) {
	h.mu.Lock()
	members := h.memberSnapshot(room, skip)
	h.mu.Unlock()
	m := Outbound{Type: MsgMessage, Data: map[string]string{
		"Kind": "chat", "From": fromName, "Text": text, "Room": room}}
	for _, s := range members {
		s.sendEnqueue(m)
	}
}

// BroadcastTyped delivers m to every member of room except skip,
// preserving the outbound type (userjoin/userleave/...). Same
// non-blocking discipline as Broadcast.
func (h *Hub) BroadcastTyped(room string, m Outbound, skip *Session) {
	h.mu.Lock()
	members := h.memberSnapshot(room, skip)
	h.mu.Unlock()
	for _, s := range members {
		s.sendEnqueue(m)
	}
}

// memberSnapshot returns the members of room (minus skip) under the
// lock. Caller must hold h.mu.
func (h *Hub) memberSnapshot(room string, skip *Session) []*Session {
	set := h.rooms[room]
	members := make([]*Session, 0, len(set))
	for s := range set {
		if s != skip {
			members = append(members, s)
		}
	}
	return members
}

// RoomMembers returns the names of members of room in sorted order
// (IRC /names convention).
func (h *Hub) RoomMembers(room string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.rooms[room]
	names := make([]string, 0, len(set))
	for s := range set {
		names = append(names, s.Name())
	}
	sort.Strings(names)
	return names
}

// RoomMemberSessions returns room's members as sessions sorted by
// display name — the same IRC alphabetical order as RoomMembers,
// kept as a single snapshot so callers can inspect each session
// (roles, task 095's /who rider) without per-name re-locking.
// RoomMembers' bare-names semantics stay pinned for its existing
// callers. Lock order: Hub.mu -> Session.mu (Name under the hub
// lock, as RoomMembers/MemberByAny already do).
func (h *Hub) RoomMemberSessions(room string) []*Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.rooms[room]
	out := make([]*Session, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// RoomCount returns the number of members in room.
func (h *Hub) RoomCount(room string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms[room])
}

// MemberByAny resolves name to a live member of room — the target
// resolver for /op, /deop, /kick and /ban (security sweep A1,
// EXPLOITABLE before this rewrite: first match in map iteration
// order let a guest display shadow an account login, so /ban could
// IP-ban the guest and leave the account unbanned, or any action
// could mis-target). Resolution: an EXACT account-login match wins
// outright — a guest display can never beat an authenticated login.
// With no login match, a SINGLE display match resolves as before
// (byte-identical); two or more display matches are AMBIGUOUS —
// reported as (nil, true) and never picked arbitrarily. Several
// sessions of the same account are one identity: the first login
// match returns. Lock order: Hub.mu -> Session.mu (Name/LoginName).
func (h *Hub) MemberByAny(room, name string) (*Session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var loginMatch, displayMatch *Session
	displayMatches := 0
	for s := range h.rooms[room] {
		if s.User().Authenticated() &&
			strings.EqualFold(s.LoginName(), name) {
			if loginMatch == nil {
				loginMatch = s
			}
			continue // same-account sessions: one identity
		}
		if strings.EqualFold(s.Name(), name) {
			displayMatches++
			if displayMatch == nil {
				displayMatch = s
			}
		}
	}
	if loginMatch != nil {
		return loginMatch, false
	}
	if displayMatches == 1 {
		return displayMatch, false
	}
	if displayMatches > 1 {
		return nil, true
	}
	return nil, false
}

// Rooms lists room names with non-zero membership.
func (h *Hub) Rooms() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, 0, len(h.rooms))
	for name, set := range h.rooms {
		if len(set) > 0 {
			names = append(names, name)
		}
	}
	return names
}
