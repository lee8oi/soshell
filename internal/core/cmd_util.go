package core

import (
	"sort"
	"strconv"
	"strings"
)

// Lobby utility commands: /clear, /rooms. Self-registers at init —
// see the drop-in pattern in commands.go.

func init() {
	RegisterLobby("clear", Command{
		desc: "clear the message view",
		handler: func(c *Ctx, _ string, _ []string) {
			c.Session.sendEnqueue(Outbound{Type: MsgClear})
		},
	})

	RegisterLobby("rooms", Command{
		desc: "list active rooms",
		handler: func(c *Ctx, _ string, _ []string) {
			names := c.Hub.Rooms()
			if len(names) == 0 {
				c.Session.SendInfo(map[string]string{"Text": "No active rooms."})
				return
			}
			// FG-D: deterministic order (Rooms() walks a map) and
			// per-room member counts via Hub.RoomCount.
			sort.Strings(names)
			parts := make([]string, 0, len(names))
			for _, n := range names {
				parts = append(parts, n+" ("+strconv.Itoa(c.Hub.RoomCount(n))+")")
			}
			c.Session.SendInfo(map[string]string{"Rooms": strings.Join(parts, ", ")})
		},
	})
}
