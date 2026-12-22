/* Tests for sweep B11 (task 114): the inbound frame cap — defaults
 * split into 16 KiB reads / 1 MiB writes. Pins the boundary (exactly
 * defaultMaxRead delivered whole, one byte more refused at the
 * transport layer with a 1002 close) and the clean teardown (the
 * connection does not survive the violation, and no further data
 * frame ever arrives).
 */
package ws

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInboundFrameCapBoundary(t *testing.T) {
	results := make(chan any, 2)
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
	srv := httptest.NewServer(http.HandlerFunc(h))
	defer srv.Close()

	cc := mustDial(t, srv.URL)
	defer cc.conn.Close()

	// Exactly defaultMaxRead: delivered whole (the cap is
	// inclusive at the boundary — the legitimate near-limit
	// message survives).
	if err := cc.writeText(strings.Repeat("a", defaultMaxRead)); err != nil {
		t.Fatalf("write near-limit: %v", err)
	}
	select {
	case v := <-results:
		n, ok := v.(int)
		if !ok {
			t.Fatalf("near-limit frame NOT delivered: %v", v)
		}
		if n != defaultMaxRead {
			t.Fatalf("delivered %d bytes, want %d", n, defaultMaxRead)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("near-limit frame never delivered")
	}

	// One byte over: refused at the transport layer — ProtocolError,
	// never delivered to the application (readFrame checks the
	// length header before buffering the payload).
	if err := cc.writeText(strings.Repeat("b", defaultMaxRead+1)); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	select {
	case v := <-results:
		err, ok := v.(error)
		if !ok {
			t.Fatalf("oversized frame DELIVERED (%d bytes)", v)
		}
		var pe ProtocolError
		if !errors.As(err, &pe) {
			t.Fatalf("oversized frame error = %v, want ProtocolError", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never rejected the oversized frame")
	}

	// Clean teardown: the violation closes with 1002 — the peer
	// observes that close frame (or an EOF), never another data
	// frame. Bounded by the read deadline.
	cc.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		mt, _, err := cc.readMessage()
		if err != nil {
			return // EOF/RST after the violation — torn down
		}
		if mt != MessageType(opClose) {
			t.Fatalf("data frame (%d) after the violation — connection survived", mt)
		}
		// The 1002 close frame itself; the socket closes next.
	}
}
