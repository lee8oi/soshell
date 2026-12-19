package core

import (
	"strings"
	"unicode/utf8"
)

// Room metadata family: /topic. Self-registers at init — see the
// drop-in pattern in commands.go. Design §4 FG-D (owner-approved
// 19 Dec): any member may set (no roles model), single line,
// ≤160 characters; the topic is in-memory and room-lifetime (hub
// GC drops it with the empty room).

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
			// and outlive room emptiness + restart.
			if len(args) == 0 {
				if t := c.Store.GetTopic(target); t != "" {
					c.Session.SendInfo(map[string]string{"Topic": t})
				} else {
					c.Session.SendInfo(map[string]string{"Text": "No topic set."})
				}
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
