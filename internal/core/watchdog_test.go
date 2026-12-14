/* Integration tests for the client-liveness watchdog wire protocol:
 * inbound {"Type":"ping"} is echoed as {"Type":"pong"} to the sender
 * only, ahead of command dispatch, with no room broadcast and no
 * effect on the prompt flow.
 */
package core_test

import (
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/core"
	"github.com/lee8oi/soshell/ws"
)

// nowPlus and timeMillisecond keep drainQuiet readable below.
var timeMillisecond = time.Millisecond

func nowPlus(d time.Duration) time.Time { return time.Now().Add(d) }

// sendPing sends one watchdog ping frame.
func (c *tclient) sendPing() {
	c.sendRaw(`{"Type":"ping","Data":{}}`)
}

// drainQuiet asserts no further outbound message arrives within a
// short window — a ping must not trigger any room traffic (broadcast,
// join/leave echoes, error/status noise) beyond the pong itself.
// The window is deliberately shorter than the test-binary reap
// window (testReadWait = 200ms, server_keepalive_test.go TestMain):
// session-teardown frames from OTHER connections reaped mid-test must
// not be mistaken for ping-caused traffic. A misdelivered pong is a
// loopback round trip — single-digit milliseconds.
func drainQuiet(c *tclient) bool {
	c.ws.SetReadDeadline(nowPlus(60 * timeMillisecond))
	_, _, err := c.ws.ReadMessage()
	return err != nil // timed out = quiet, as intended
}

// drainNoData asserts no further DATA frame arrives while tolerating
// control pings (auto-answered by the ws layer, invisible above it).
// Used on the non-pinging room member: its session is silent unless
// the ping wrongly broadcast.
func drainNoData(c *tclient) bool {
	for i := 0; i < 8; i++ {
		c.ws.SetReadDeadline(nowPlus(60 * timeMillisecond))
		mt, _, err := c.ws.ReadMessage()
		if err != nil {
			return true // timed out = quiet, as intended
		}
		if mt == ws.TextMessage {
			return false // data frame where none may arrive
		}
	}
	return false // frame flood: fail conservatively
}

// TestPingEchoesPong: a ping is answered with a pong on the same
// session and nothing else arrives afterwards.
func TestPingEchoesPong(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	c.firstResume()

	c.sendPing()
	out := c.expect(core.MsgPong)
	if out.Data["Text"] != "" {
		t.Fatalf("pong data = %v, want empty", out.Data)
	}
	if !drainQuiet(c) {
		t.Fatal("unexpected extra outbound traffic after pong")
	}
}

// TestPingDoesNotBroadcast: with two sessions in a room, the other
// member receives NOTHING when one session pings.
func TestPingDoesNotBroadcast(t *testing.T) {
	h := newHarness(t)
	a := h.dial(t)
	a.firstResume()
	b := h.dial(t)
	b.firstResume()

	a.send("/connect general")
	if out := a.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("a joined = %v", out.Data)
	}
	b.send("/connect general")
	if out := b.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("b joined = %v", out.Data)
	}
	// Joins skip nil (sender included): a holds its own join
	// announcement plus b's; b holds its own. Drain all three.
	for i := 0; i < 2; i++ {
		if out := a.expect(core.MsgUserJoin); out.Data["Room"] != "general" {
			t.Fatalf("a userjoin[%d] = %v", i, out.Data)
		}
	}
	if out := b.expect(core.MsgUserJoin); out.Data["Room"] != "general" {
		t.Fatalf("b userjoin = %v", out.Data)
	}

	// Keep BOTH reap clocks fed through the assertion phase: in the
	// shrunken test timings an inbound-quiet session is reaped after
	// 200ms (production: 85s), which would tear the sessions down
	// mid-assertion and pollute the streams with teardown frames for
	// reasons unrelated to the ping. Watchdog pings themselves feed
	// the clock — the exact liveness mechanism under test.
	a.sendPing()
	b.sendPing()
	// Consume the checkpoint pongs (expect scans past any other
	// frames still queued from the join drain phase).
	if out := a.expect(core.MsgPong); out.Data["Text"] != "" {
		t.Fatalf("a checkpoint pong data = %v", out.Data)
	}
	if out := b.expect(core.MsgPong); out.Data["Text"] != "" {
		t.Fatalf("b checkpoint pong data = %v", out.Data)
	}

	// The assertion pings. b pings too (multi-tab: independent
	// watchdogs) — each session must earn exactly its own pongs and
	// NOTHING else: no room broadcast of either ping.
	pingCountA, pingCountB := 1, 1
	a.sendPing()
	b.sendPing()

	// a's stream: the assertion pong; a leftover join announcement
	// racing the earlier drains is tolerated, anything else is a leak.
	pongs := 0
	joins := 0
	for i := 0; i < 4 && pongs < pingCountA; i++ {
		out := a.recv()
		switch out.Type {
		case core.MsgPong:
			pongs++
		case core.MsgUserJoin:
			joins++
		default:
			t.Fatalf("unexpected outbound on a after ping: %+v", out)
		}
	}
	if pongs != pingCountA {
		t.Fatalf("a received %d pongs, want %d", pongs, pingCountA)
	}
	_ = joins

	// b's stream: only its own assertion pong — a's ping must not have leaked.
	pongs = 0
	for i := 0; i < 4 && pongs < pingCountB; i++ {
		out := b.recv()
		if out.Type != core.MsgPong {
			t.Fatalf("unexpected outbound on b after ping: %+v", out)
		}
		pongs++
	}
	if pongs != pingCountB {
		t.Fatalf("b received %d pongs, want %d", pongs, pingCountB)
	}

	// Final silence on both: no delayed broadcast of either ping.
	if !drainQuiet(a) {
		t.Fatal("unexpected extra traffic on a after pong")
	}
	if !drainNoData(b) {
		t.Fatal("ping leaked a broadcast to room member b")
	}
}

// TestPingLeavesPromptFlowUnaffected: an interleaved ping neither
// answers nor corrupts an in-flight multi-step prompt exchange.
func TestPingLeavesPromptFlowUnaffected(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	c.firstResume()

	c.send("/register dave")
	c.sendPing() // ping races the prompt exchange; must be inert
	c.replyToPrompt("dave@example.com")
	c.replyToPrompt("hunter2-pass")
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); out.Data["Text"] == "" {
		t.Fatal("registration confirmation missing")
	}
}
