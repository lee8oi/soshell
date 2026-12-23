package core

import (
	"strings"
	"unicode/utf8"
)

// Room metadata family: /topic. Self-registers at init — see the
// drop-in pattern in commands.go. Origin: design/feature-gaps FG-D
// (single line, ≤160, clear token); MUTATION is op-gated since task
// 093 in rooms that have an owner (design/channel-ops §3 + owner
// ruling 19 Dec) — reading stays universal, roleless rooms keep
// any-member behavior. Topics are durable (task 092: Store, v3).

// maxTopicRunes bounds a topic in Unicode code points.
const maxTopicRunes = 160

func init() {
	RegisterChat("topic", Command{
		desc: "show or set the room topic: /topic [<text>]",
		handler: func(c *Ctx, room string, args []string) {
			// Resolve the target room: honor the envelope tag only
			// for a room this session belongs to (E1 spirit — a
			// crafted tag never acts on a foreign room); otherwise
			// sole-room fallback, else a usage listing (the /part
			// shape). Reachable only via the chat table, so the
			// zero-room branch is defensive.
			target := room
			if target == "" || !c.Session.hasRoom(target) {
				target = c.Session.soleRoom()
				if target == "" {
					if c.Session.RoomCount() == 0 {
						c.Session.SendError("Not connected to a room.")
						return
					}
					c.Session.SendError("Usage: /topic [<text>] (rooms: " +
						strings.Join(c.Session.Rooms(), ", ") + ")")
					return
				}
			}

			// Bare: show the topic (or the explicit empty state).
			// Durable (task 092): topics ride the atomic-JSON store
			// and outlive room emptiness + restart. VIEW IS NEVER
			// GATED — reading the topic is universal (093).
			// Wire (design/topic-header §3, task 120): the info
			// frame gains Room ALWAYS (080 routing — the answer
			// lands in the asking room's tab; the client skips
			// Room as a line key) plus Topic when set. The
			// no-topic answer keeps its Text form and gains Room
			// too; Topic stays absent when unset (absence-means-
			// nothing, Reason 094 / Sev 090 discipline).
			if len(args) == 0 {
				if t := c.Store.GetTopic(target); t != "" {
					c.Session.SendInfo(map[string]string{"Room": target, "Topic": t})
				} else {
					c.Session.SendInfo(map[string]string{"Room": target, "Text": "No topic set."})
				}
				return
			}

			// Op gate (task 093, design/channel-ops §3): set AND
			// clear require op-or-better ONLY when the room has an
			// owner — the durable founder record, not member
			// presence (records outlive membership now). No owner =
			// today's any-member behavior, byte-identical. The only
			// failing tier is a non-op member/guest (founder and op
			// pass; global admin folds in via isOpOrBetter — never
			// refuses), hence the op-status refusal copy. Sev absent
			// = alert (default).
			if c.Store.Founder(target) != "" && !c.isOpOrBetter(target) {
				c.Session.SendError("You need op status in this room.")
				return
			}

			// Clear token (FG-D leaves the spelling to the spec):
			// the sole word "clear" clears. Any other text sets —
			// so a topic that is literally "clear" is unreachable;
			// accepted and documented.
			text := strings.Join(args, " ")
			if text == "clear" {
				c.Store.SetTopic(target, "")
				c.Hub.BroadcastTyped(target, Outbound{Type: MsgMessage,
					Data: map[string]string{"Kind": "system", "Room": target,
						"Text": "Topic cleared — set by " + c.Session.Name()}}, nil)
				return
			}

			// Single line: SplitArgs splits only space/tab, so a
			// newline inside a token is normalized to a space.
			text = strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
			if utf8.RuneCountInString(text) > maxTopicRunes {
				c.Session.SendError("Topic too long (max 160 characters).")
				return // unchanged state
			}
			c.Store.SetTopic(target, text)
			c.Hub.BroadcastTyped(target, Outbound{Type: MsgMessage,
				Data: map[string]string{"Kind": "system", "Room": target,
					"Text": "Topic: " + text + " — set by " + c.Session.Name()}}, nil)
		},
	})
}
