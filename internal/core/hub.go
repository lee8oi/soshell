package core

import (
	"sort"
	"sync"
)

// Hub owns the room registry and mediates membership. All state is
// guarded by mu, eliminating the unsynchronized map races from the
// audit (servers, connections, users, guestlist).
type Hub struct {
	mu    sync.Mutex
	rooms map[string]map[*Session]struct{}
}

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{rooms: map[string]map[*Session]struct{}{}}
}

// Join adds sess to room. It reports the member count prior to the
// join, so the caller can announce "<user> has connected" when the
// room was previously empty or notify existing members.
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
	sess.SetRoom(room)
	return existing
}

// Leave removes sess from its current room and reports whether it was
// a member. The room is deleted when it empties (the old hub leaked
// empty servers, and worse, deleted while clients still held sends
// directed at them).
func (h *Hub) Leave(sess *Session) (room string, wasMember bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room = sess.Room()
	if room == "" {
		return "", false
	}
	set, ok := h.rooms[room]
	if !ok {
		return room, false
	}
	if _, member := set[sess]; !member {
		return room, false
	}
	delete(set, sess)
	sess.SetRoom("")
	if len(set) == 0 {
		delete(h.rooms, room)
	}
	return room, true
}

// Broadcast delivers msg to every member of room except skip (the
// sender). Delivery is non-blocking: slow sessions drop messages
// rather than wedging the room (see Session.sendEnqueue). Membership
// snapshot is taken under the lock; delivery happens after release so
// a stalled socket can never block the lock holder.
func (h *Hub) Broadcast(room, fromName, text string, skip *Session) {
	h.mu.Lock()
	members := h.memberSnapshot(room, skip)
	h.mu.Unlock()
	m := Outbound{Type: MsgMessage, Data: map[string]string{
		"Kind": "chat", "From": fromName, "Text": text}}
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
