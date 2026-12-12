package core

import (
	"reflect"
	"testing"
)

// namedSession builds a bare session carrying just a display name,
// enough for membership listing (RoomMembers only reads Name()).
func namedSession(name string) *Session {
	return &Session{user: &User{Name: name}}
}

func TestRoomMembersSorted(t *testing.T) {
	h := NewHub()
	names := []string{
		"zoe",         // plain lowercase
		"Guest-x",     // guest-style
		"Alice",       // account, uppercase first
		"bob",         // lowercase account
		"guest-alpha", // sorts before "Guest-x" (byte order: 'a'(0x61) < 'x')
		"Zed",         // uppercase Z, byte order puts it before lowercase
	}
	for _, n := range names {
		h.Join("lobby", namedSession(n))
	}
	want := []string{"Alice", "Guest-x", "Zed", "bob", "guest-alpha", "zoe"}
	got := h.RoomMembers("lobby")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("RoomMembers not sorted: got %v, want %v", got, want)
	}
}

func TestRoomMembersEmptyRoom(t *testing.T) {
	h := NewHub()
	if got := h.RoomMembers("nowhere"); len(got) != 0 {
		t.Errorf("expected empty slice for unknown room, got %v", got)
	}
}
