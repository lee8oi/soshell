/* Pins for implementation-audit findings on the ws read path
 * (task 117):
 *
 * F3 — a frame header whose 64-bit length has the top bit set casts
 * NEGATIVE (BigEndian.Uint64 -> int64). Before the fix it sailed past
 * the `length > c.maxRead` comparison and panicked at make([]byte,
 * length) inside the handler goroutine (net/http recovers — attacker
 * kills only their own conn, but for free). The pin sends the crafted
 * header and requires a ProtocolError on the 1002 path — a panic can
 * never satisfy it.
 *
 * F6(a) — fragment reassembly overflow: each continuation frame is
 * individually under the per-frame cap, but the reassembled total is
 * not; conn.go's post-append check must refuse it (logic correct on
 * read, unpinned until now).
 */
package ws

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// startEchoServer runs the b11 harness: one handler echoing either a
// delivered payload length or the ReadMessage error into results.
func startEchoServer(t *testing.T) (srv *httptest.Server, results chan any) {
	t.Helper()
	results = make(chan any, 4)
	h := func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				results <- err
				return
			}
			results <- len(data)
		}
	}
	srv = httptest.NewServer(http.HandlerFunc(h))
	t.Cleanup(srv.Close)
	return srv, results
}

// expectViolation waits for the handler's read error and requires it
// to be a ProtocolError (the 1002 close path).
func expectViolation(t *testing.T, results chan any) {
	t.Helper()
	select {
	case v := <-results:
		err, ok := v.(error)
		if !ok {
			t.Fatalf("violation frame DELIVERED (%v) instead of an error", v)
		}
		var pe ProtocolError
		if !errors.As(err, &pe) {
			t.Fatalf("error = %v, want ProtocolError (1002 path)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never refused the crafted frame (no ProtocolError)")
	}
}

// TestNegativeLengthFrameRefused (F3): a masked text frame carrying an
// 8-byte extended length with the top bit set is refused on the
// ProtocolError/1002 path, with no panic — the negative cast is
// rejected alongside the over-limit check, BEFORE any allocation.
func TestNegativeLengthFrameRefused(t *testing.T) {
	srv, results := startEchoServer(t)
	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// FIN+text, masked|127, extended length 0x8000000000000000
	// (int64: math.MinInt64 — negative, passes a bare
	// `length > maxRead` check pre-fix), then a 4-byte mask key so
	// the pre-fix path reaches the allocation instead of blocking
	// on the mask read.
	frame := []byte{0x81, 0xFF, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := cc.conn.Write(frame); err != nil {
		t.Fatalf("write crafted frame: %v", err)
	}
	expectViolation(t, results)

	// Teardown identical to the over-limit case (114's pin): the
	// socket closes — EOF/RST or the 1002 close frame, never a
	// data frame.
	cc.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		mt, _, err := cc.readMessage()
		if err != nil {
			return
		}
		if mt != MessageType(opClose) {
			t.Fatalf("data frame (%d) after the violation — connection survived", mt)
		}
	}
}

// TestFragmentReassemblyOverflowRefused (F6a): a first frame at
// exactly the per-frame cap plus a one-byte continuation totals
// maxRead+1 — refused by the reassembly check, never delivered.
func TestFragmentReassemblyOverflowRefused(t *testing.T) {
	srv, results := startEchoServer(t)
	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// First fragment: FIN off, exactly defaultMaxRead (passes the
	// per-frame header check — the cap is inclusive at the
	// boundary), not final, so nothing is delivered yet.
	if err := cc.writeRawFrame(false, opText, make([]byte, defaultMaxRead)); err != nil {
		t.Fatalf("write first fragment: %v", err)
	}
	// Continuation: one byte over the reassembled total.
	if err := cc.writeRawFrame(true, opContinuation, []byte("x")); err != nil {
		t.Fatalf("write continuation: %v", err)
	}
	expectViolation(t, results)

	// Same clean teardown as the per-frame cap (connection does not
	// survive the violation).
	cc.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		mt, _, err := cc.readMessage()
		if err != nil {
			return
		}
		if mt != MessageType(opClose) {
			t.Fatalf("data frame (%d) after the violation — connection survived", mt)
		}
	}
}
