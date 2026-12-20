package core

import (
	"strconv"
	"strings"
)

// Room/membership commands (multi-room family): /join, /part, /who.
// Self-registers at init — see the drop-in pattern in commands.go.

func init() {
	// /join is ADD under multi-membership (task 62): reachable
	// from the chat table too, so a session can join another room
	// without leaving first. Duplicate-join notice: task 64.
	RegisterBoth("join", Command{
		desc: "join a room: /join <room>",
		handler: func(c *Ctx, _ string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/join <room>"})
				return
			}
			room := args[0]
			if !ValidRoom(room) {
				c.Session.SendError("Invalid room name.")
				return
			}
			// Idempotent duplicate-join: notice only — no re-Join
			// and no joined/userjoin re-broadcast (co-members must
			// not see a phantom rejoin). Not a cap violation.
			// Task 074: softened copy (room already passed
			// ValidRoom, so endSentence appends its "." here).
			if c.Session.hasRoom(room) {
				c.Session.SendInfo(map[string]string{"Text": endSentence("You're already in " + room)})
				return
			}
			// Cap on concurrent membership (owner-decided 8;
			// item 66 folded in); duplicate-join returned above.
			if c.Session.RoomCount() >= MaxRooms {
				c.Session.SendError("You may join at most " + strconv.Itoa(MaxRooms) + " rooms.")
				return
			}
			// Ban check (094): account-name + IP against the
			// durable set, regardless of the name presented (the
			// IP is what closes rename evasion). Refusal is an
			// alert — Sev absent, default: joining is user intent
			// and the refusal is its failure. Hub.Join itself
			// stays total (resume relies on that).
			if isBanned(c.Store, c.Session, room) {
				c.Session.SendError("You are banned from " + room + ".")
				return
			}
			existing := c.Hub.Join(room, c.Session)
			// Founder-on-create (task 092): the FIRST authenticated
			// creator of a brand-new room becomes its founder.
			// Guest creates stay roleless (any-member culture); an
			// existing durable founder record is never overwritten
			// (stale-op hazard owner-accepted — records outlive
			// room death); a guest who registers later does NOT
			// retro-found (the founding moment passed at Join).
			if existing == 0 && c.Session.User().Authenticated() &&
				c.Store.Founder(room) == "" {
				c.Store.SetFounder(room, c.Session.LoginName())
			}
			c.Store.Tokens.AddRoom(c.Session.resumeTokenOf(), room)
			c.Session.sendEnqueue(Outbound{Type: MsgJoined, Data: map[string]string{"Room": room}})
			// FG-D: a set topic greets the joiner right after the
			// ack (no topic -> nothing on join). Durable since 092 —
			// the greeting survives restarts and room-empty cycles.
			if t := c.Store.GetTopic(room); t != "" {
				c.Session.sendEnqueue(Outbound{Type: MsgMessage, Data: map[string]string{
					"Kind": "system", "Room": room, "Text": "Topic: " + t}})
			}
			c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserJoin, Data: map[string]string{
				"Room": room, "User": c.Session.Name()}}, nil)
		},
	})

	RegisterChat("part", Command{
		// Task 074: help quotes the flattened usage shape.
		desc: "leave a room: /part <room>",
		handler: func(c *Ctx, _ string, args []string) {
			if len(args) > 1 {
				c.Session.SendError("Usage: /part [<room>]")
				return
			}
			rooms := c.Session.Rooms()
			var room string
			switch {
			case len(args) == 1:
				room = args[0]
				if !c.Session.hasRoom(room) {
					// Task 074: refusal copy + absorption (the
					// arg is free-form user input).
					c.Session.SendError(endSentence("You're not in " + room))
					return
				}
			case len(rooms) == 1:
				room = rooms[0]
			case len(rooms) == 0:
				c.Session.SendError("Not connected to a room.")
				return
			default: // several rooms, no arg — usage lists them
				// Task 074: sentence shape, flattened from
				// "[<room>]" (owner-approved wording).
				c.Session.SendError("Usage: /part <room> (rooms: " + strings.Join(rooms, ", ") + ")")
				return
			}
			// F4 (task 065): remove the resolved room from the
			// token's stored set on EVERY /part that
			// resolves one, member or not (hub-lag/orphan paths
			// clear too — resume never resurrects a room the
			// session tried to leave); the set empties only as
			// its last room leaves.
			c.Store.Tokens.RemoveRoom(c.Session.resumeTokenOf(), room)
			if !c.Hub.Leave(room, c.Session) {
				c.Session.SendError("Not connected to a room.")
				return
			}
			// Typed `left` (F1 → 072 ruling): LEAVER-ONLY via
			// direct enqueue after the was-member check — every
			// left the client sees is its own. Co-members learn
			// of departures via the userleave below only; the
			// orphan/non-member path above never reaches this
			// emission (error-only).
			c.Session.sendEnqueue(Outbound{Type: MsgLeft, Data: map[string]string{
				"Room": room}})
			c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserLeave, Data: map[string]string{
				"Room": room, "User": c.Session.Name()}}, nil)
		},
	})

	RegisterChat("who", Command{
		// Task 074: help quotes the flattened usage shape.
		desc: "list who is in a room: /who <room>",
		handler: func(c *Ctx, tag string, args []string) {
			if len(args) > 1 {
				c.Session.SendError("Usage: /who [<room>]")
				return
			}
			// E1 (auditor ruling, task 080): honor the envelope
			// room tag ONLY for a bare /who in a room this
			// session belongs to; otherwise ignore the tag and
			// run the untagged logic (never error about a room,
			// never list a foreign one — a crafted envelope
			// must not leak foreign member lists).
			tagged := len(args) == 0 && c.Session.hasRoom(tag)
			room := tag
			if !tagged {
				rooms := c.Session.Rooms()
				switch {
				case len(args) == 1:
					room = args[0]
					if !c.Session.hasRoom(room) {
						// Task 074: refusal copy + absorption.
						c.Session.SendError(endSentence("You're not in " + room))
						return
					}
				case len(rooms) == 1:
					room = rooms[0]
				case len(rooms) == 0:
					room = "" // unreachable via the chat table; legacy empty listing
				default: // several rooms, no arg — usage lists them
					// Task 074: sentence shape, flattened from
					// "[<room>]" (owner-approved wording).
					c.Session.SendError("Usage: /who <room> (rooms: " + strings.Join(rooms, ", ") + ")")
					return
				}
			}
			// Role rider (095): map the snapshot — guest (no
			// login) and recordless members stay bare; the
			// founder's account reads "@"; an op's reads "+".
			// Keyed to STORE records only (never isOpOrBetter /
			// isGlobalAdmin): a global admin holding no room
			// record lists plain, powers invisible until
			// exercised (owner ruling 19 Dec). Founder wins "@"
			// if both records somehow apply. Sorted by display
			// name in the snapshot — IRC order preserved; the
			// prefix never reorders. Wire unchanged.
			founder := c.Store.Founder(room)
			sessions := c.Hub.RoomMemberSessions(room)
			names := make([]string, 0, len(sessions))
			for _, m := range sessions {
				name := m.Name()
				if login := m.LoginName(); login != "" {
					switch {
					case founder == login:
						name = "@" + name
					case c.Store.IsOp(room, login):
						name = "+" + name
					}
				}
				names = append(names, name)
			}
			joined := strings.Join(names, ", ")
			// Room rides the info frame ONLY at this bare-arg
			// emission when the tag was honored (ruling §1) —
			// never auto-attached inside SendInfo.
			if tagged {
				c.Session.SendInfo(map[string]string{"In room": joined, "Room": room})
			} else {
				c.Session.SendInfo(map[string]string{"In room": joined})
			}
		},
	})
}
