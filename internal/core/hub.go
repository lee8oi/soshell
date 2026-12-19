package core

import (
	"sort"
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
	// topics maps room name -> topic text (FG-D). Entries live
	// exactly as long as the room: created only for existing rooms,
	// deleted with the room in Leave — room-lifetime, in-memory,
	// no persistence. Guarded by mu.
	topics map[string]string
}

// MaxRooms caps how many rooms one session may belong to at once
// (owner-decided 8, 16 Dec; folded in from item 66): bounds resume
// rejoin cost, registry size, and per-session fan-in. Enforced by
// /connect — Hub.Join itself stays total (resume relies on that).
const MaxRooms = 8

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{
		rooms:  map[string]map[*Session]struct{}{},
		topics: map[string]string{},
	}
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
		delete(h.rooms, room)
		delete(h.topics, room) // FG-D: topic dies with the empty room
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

// RoomCount returns the number of members in room.
func (h *Hub) RoomCount(room string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms[room])
}

// SetTopic sets room's topic (empty text clears it). It refuses
// rooms that do not exist, so no orphan topic entry can outlive the
// room GC. Returns false when the room is unknown.
func (h *Hub) SetTopic(room, text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.rooms[room]; !ok {
		return false
	}
	if text == "" {
		delete(h.topics, room)
	} else {
		h.topics[room] = text
	}
	return true
}

// Topic returns room's topic ("" when unset).
func (h *Hub) Topic(room string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.topics[room]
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
