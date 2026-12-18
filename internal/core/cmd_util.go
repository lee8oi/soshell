package core

import "strings"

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
			c.Session.SendInfo(map[string]string{"Rooms": strings.Join(c.Hub.Rooms(), ", ")})
		},
	})
}
