/* Tests for audit F1 (deploy gate): TokenRegistry Rooms mutators are
 * copy-on-write. The production-reachable race this closes —
 * persistLocked snapshots Rooms slice HEADERS under st.mu, then
 * json.MarshalIndent reads the shared backing AFTER snapshot()
 * releases r.mu, while RemoveRoom/AddRoom mutated that same backing
 * under r.mu only (no shared mutex across the mutate+marshal
 * window). The stress below hammers exactly that interleaving; with
 * the old in-place RemoveRoom the race detector fires, with COW it
 * stays clean.
 */
package core

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRoomsMutatorsRacePersist: one goroutine rotates RemoveRoom +
// AddRoom over a multi-room token (the /part | kick-eject | 096
// post-loop drop shapes) while another forces store persists (any
// Register/AddOp/SetBan/Persist call — the marshal side). Under
// -race this fails on in-place shifts and passes on copy-on-write.
// Determinism note: the auditor's bar is race-detector-clean under
// stress, not a guaranteed race repro — the window is a marshal
// read vs a shift write, so the test runs a tight loop for a fixed
// beat rather than asserting a specific interleaving.
func TestRoomsMutatorsRacePersist(t *testing.T) {
	st, err := OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	reg := st.Tokens
	rooms := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tok, err := reg.Mint("alice", true, rooms)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Mutator side: rotating drops and re-adds on the same token.
	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			r := rooms[i%len(rooms)]
			reg.RemoveRoom(tok, r)
			reg.AddRoom(tok, r)
			i++
		}
	}()

	// Persist side: full-store persists — persistLocked snapshots
	// token Rooms headers then marshals them (the read half of the
	// race). A persisting store mutator (st.Persist) is the same
	// window as Register/AddOp/SetBan.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := st.Persist(); err != nil {
				t.Errorf("persist: %v", err)
				return
			}
		}
	}()

	time.Sleep(400 * time.Millisecond)
	close(stop)
	wg.Wait()

	// Consistency after the storm: the entry survived and every
	// room is re-addable (idempotent), so the final set is whole —
	// no lost/corrupted entry from the concurrent swaps.
	for _, r := range rooms {
		reg.AddRoom(tok, r)
	}
	e, ok := reg.Verify(tok)
	if !ok {
		t.Fatal("token lost during stress")
	}
	if len(e.Rooms) != len(rooms) {
		t.Fatalf("rooms after stress = %v, want all %d", e.Rooms, len(rooms))
	}
	seen := map[string]bool{}
	for _, r := range e.Rooms {
		seen[r] = true
	}
	for _, r := range rooms {
		if !seen[r] {
			t.Fatalf("room %q missing after stress: %v", r, e.Rooms)
		}
	}
}

// TestRemoveRoomNeverTouchesSharedBacking: a Verify copy taken
// before the removal must keep its exact contents afterwards — the
// mutator swapped in a fresh slice instead of shifting the array
// the copy references (the unit-level COW proof; the stress test
// covers the detector).
func TestRemoveRoomNeverTouchesSharedBacking(t *testing.T) {
	st, err := OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	reg := st.Tokens
	tok, err := reg.Mint("alice", true, []string{"alpha", "beta", "gamma"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	before, ok := reg.Verify(tok)
	if !ok {
		t.Fatal("verify before: missing")
	}

	reg.RemoveRoom(tok, "alpha")

	// The pre-removal Verify copy is unchanged (old backing never
	// written)...
	if len(before.Rooms) != 3 || before.Rooms[0] != "alpha" ||
		before.Rooms[1] != "beta" || before.Rooms[2] != "gamma" {
		t.Fatalf("Verify copy mutated by RemoveRoom: %v", before.Rooms)
	}
	// ...and a fresh Verify sees the removal.
	after, ok := reg.Verify(tok)
	if !ok {
		t.Fatal("verify after: missing")
	}
	if len(after.Rooms) != 2 || after.Rooms[0] != "beta" || after.Rooms[1] != "gamma" {
		t.Fatalf("rooms after removal = %v, want [beta gamma]", after.Rooms)
	}
	// The two views are distinct arrays (COW swap, not aliasing).
	if len(before.Rooms) == len(after.Rooms) && &before.Rooms[0] == &after.Rooms[0] {
		t.Fatal("Verify copy still aliases the live entry (no COW swap)")
	}
}
