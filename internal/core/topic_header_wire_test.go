/* Wire pins for task 120 (design/topic-header §3 + §7.1 + §8.3):
 * — resume joined frames carry Topic iff a topic is set (hydration
 *   key, absence-means-nothing like Reason 094 / Sev 090);
 * — the LIVE /join joined ack never carries Topic (greeting-only,
 *   owner-confirmed §8.3 — no double-fire);
 * — bare /topic info gains Room always (080 routing precedent) plus
 *   Topic when set; "No topic set." keeps its Text form and gains
 *   Room too.
 * Presence AND absence are both asserted; all other emissions are
 * covered by the untouched pre-existing tests (roommeta 086,
 * resume_wire).
 */
package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lee8oi/soshell/internal/core"
)

// sendTagged routes a chat line through the JSON envelope with an
// explicit room tag — readLoop: ctx.Route(in.Data["Text"],
// in.Data["Room"]) — the shape the real client sends.
func (c *tclient) sendTagged(text, room string) {
	c.t.Helper()
	b, _ := json.Marshal(core.Inbound{Type: "message", Data: map[string]string{
		"Text": text, "Room": room}})
	c.sendRaw(string(b))
}

// TestResumeJoinedCarriesTopicKey: a topic set before a live join
// must NOT appear on that join's ack (§8.3 — the greeting system
// line is the live-path hydrator), while the SAME room's joined ack
// on resume MUST carry Topic, and a topicless room's resumed ack
// must not.
func TestResumeJoinedCarriesTopicKey(t *testing.T) {
	h := newHarness(t)

	// Set BEFORE the live join so the §8.3 absence pin is
	// meaningful (topic exists, key still absent).
	h.srv.Store.SetTopic("alpha", "wire topic")

	c := h.dial(t)
	tok, name := c.firstResume()

	// LIVE join: greeting-only — joined carries Room, never Topic.
	c.send("/join alpha")
	out := c.expectStrict(core.MsgJoined)
	if out.Data["Room"] != "alpha" {
		t.Fatalf("live joined = %v, want Room=alpha", out.Data)
	}
	if tp, ok := out.Data["Topic"]; ok {
		t.Fatalf("live /join joined carries Topic %q — §8.3 greeting-only", tp)
	}
	// The greeting system line still carries the topic copy
	// (unchanged emission — the live path's hydrator).
	g := c.expectStrict(core.MsgMessage)
	if !strings.Contains(g.Data["Text"], "Topic: wire topic") {
		t.Fatalf("join greeting = %v, want Topic: wire topic line", g.Data)
	}
	// Self-userjoin from the join broadcast (skip=nil).
	c.expectStrict(core.MsgUserJoin)

	// Second room, no topic.
	c.send("/join beta")
	out = c.expectStrict(core.MsgJoined)
	if out.Data["Room"] != "beta" {
		t.Fatalf("live joined beta = %v", out.Data)
	}
	if tp, ok := out.Data["Topic"]; ok {
		t.Fatalf("live /join joined (no topic) carries Topic %q", tp)
	}
	c.expectStrict(core.MsgUserJoin)

	// Resume on a fresh connection: alpha hydrates via the key,
	// beta stays keyless.
	c2 := h.dial(t)
	c2.firstResume()
	c2.sendResume(tok)
	expectResumePreamble(c2, name)

	j1 := c2.expectStrict(core.MsgJoined)
	if j1.Data["Room"] != "alpha" || j1.Data["Topic"] != "wire topic" {
		t.Fatalf("resumed alpha joined = %v, want Room=alpha Topic=wire topic", j1.Data)
	}
	c2.expectStrict(core.MsgUserJoin) // own rejoin broadcast between joined frames
	j2 := c2.expectStrict(core.MsgJoined)
	if j2.Data["Room"] != "beta" {
		t.Fatalf("resumed beta joined = %v, want Room=beta", j2.Data)
	}
	if tp, ok := j2.Data["Topic"]; ok {
		t.Fatalf("resumed beta joined carries Topic %q — beta has no topic", tp)
	}
}

// TestBareTopicQueryCarriesRoomAndTopic: the bare query's info frame
// gains Room always (080 routing — the answer lands in the asking
// room's tab) and Topic when set; the no-topic answer keeps Text,
// gains Room, and never carries a Topic key.
func TestBareTopicQueryCarriesRoomAndTopic(t *testing.T) {
	h := newHarness(t)

	// Room WITH a topic.
	cA := h.dial(t)
	cA.firstResume()
	cA.send("/join alpha")
	cA.expectStrict(core.MsgJoined)
	cA.expectStrict(core.MsgUserJoin)
	h.srv.Store.SetTopic("alpha", "wire topic") // after join: store-only, no broadcast
	cA.send("/topic")
	out := cA.expectStrict(core.MsgInfo)
	if out.Data["Room"] != "alpha" || out.Data["Topic"] != "wire topic" {
		t.Fatalf("query info = %v, want Room=alpha Topic=wire topic", out.Data)
	}

	// Room WITHOUT a topic: Text form kept, Room added, Topic absent.
	cB := h.dial(t)
	cB.firstResume()
	cB.send("/join beta")
	cB.expectStrict(core.MsgJoined)
	cB.expectStrict(core.MsgUserJoin)
	cB.send("/topic")
	out = cB.expectStrict(core.MsgInfo)
	if out.Data["Text"] != "No topic set." {
		t.Fatalf("no-topic answer = %v, want Text=No topic set.", out.Data)
	}
	if out.Data["Room"] != "beta" {
		t.Fatalf("no-topic answer Room = %q, want beta", out.Data["Room"])
	}
	if tp, ok := out.Data["Topic"]; ok {
		t.Fatalf("no-topic answer carries Topic %q", tp)
	}
}

// TestTaggedTopicQueryCarriesRoom: the tagged path (the shape the
// real client sends — envelope Room) resolves the same handler and
// carries the same Room key.
func TestTaggedTopicQueryCarriesRoom(t *testing.T) {
	h := newHarness(t)

	c := h.dial(t)
	c.firstResume()
	c.send("/join alpha")
	c.expectStrict(core.MsgJoined)
	c.expectStrict(core.MsgUserJoin)
	h.srv.Store.SetTopic("alpha", "wire topic")

	c.sendTagged("/topic", "alpha")
	out := c.expectStrict(core.MsgInfo)
	if out.Data["Room"] != "alpha" || out.Data["Topic"] != "wire topic" {
		t.Fatalf("tagged query info = %v, want Room=alpha Topic=wire topic", out.Data)
	}
}
