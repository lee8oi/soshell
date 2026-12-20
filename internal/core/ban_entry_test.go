/* Tests for audit F2+F3 (same ship window as 097's F1): ban record
 * writes are one lock scope (AddBanEntry — no read-modify-write
 * split where two concurrent /ban could lose a writer through
 * SetBan's whole-value replace), and Ban() returns copy-on-return
 * values that never share backing with the map.
 */
package core

import (
	"path/filepath"
	"sync"
	"testing"
)

// TestConcurrentDoubleBanKeepsBothEntries: two op sessions dispatch
// /ban at the same instant (barrier-synced) against one room's
// record — the 094 lost-update shape. Every round must retain BOTH
// entries; on the old Ban-copy/SetBan-replace RMW one writer can
// vanish (logical race — scheduling-dependent, hence rounds).
// Accounts are registered before any session exists so bcrypt never
// parks a live client through TestMain's 200ms reap window.
func TestConcurrentDoubleBanKeepsBothEntries(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	for _, name := range []string{"eve", "mallory"} {
		if err := srv.Store.Register(name, "hunter2-pass", name+"@example.com"); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}

	const rounds = 30
	for i := 0; i < rounds; i++ {
		srv.Store.SetBan("alpha", roomBan{}) // zero value clears the record
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ctxA.Dispatch("/ban eve", "alpha")
		}()
		go func() {
			defer wg.Done()
			<-start
			ctxB.Dispatch("/ban mallory", "alpha")
		}()
		close(start)
		wg.Wait()

		b := srv.Store.Ban("alpha")
		if !containsFold(b.Names, "eve") || !containsFold(b.Names, "mallory") {
			t.Fatalf("round %d: lost update — names=%v ips=%v", i, b.Names, b.IPs)
		}
	}
}

// TestBanCopyOnReturn: the value Ban returns never shares backing
// with the stored map — writing through a returned copy (and
// growing it) cannot reach the record. Deterministic unit proof of
// F3; the old header-sharing return fails this every time.
func TestBanCopyOnReturn(t *testing.T) {
	st, err := OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	st.SetBan("alpha", roomBan{Names: []string{"eve"}, IPs: []string{"10.0.0.1"}})

	got := st.Ban("alpha")
	if len(got.Names) != 1 || len(got.IPs) != 1 {
		t.Fatalf("Ban() = %+v, want one name and one ip", got)
	}
	// Tamper through the returned value: in-place write + grow.
	got.Names[0] = "TAMPERED"
	got.IPs[0] = "1.2.3.4"
	got.Names = append(got.Names, "extra")

	again := st.Ban("alpha")
	if len(again.Names) != 1 || again.Names[0] != "eve" {
		t.Fatalf("stored names leaked through returned copy: %v", again.Names)
	}
	if len(again.IPs) != 1 || again.IPs[0] != "10.0.0.1" {
		t.Fatalf("stored ips leaked through returned copy: %v", again.IPs)
	}
}
