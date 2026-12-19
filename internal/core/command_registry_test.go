package core

import "testing"

// TestCommandRegistryMembership pins task 081's refactor invariant:
// the registration seam must preserve table membership and help
// descriptions exactly — same command names in both tables, same
// descs, no extras, none missing. This doubles as the help-output
// diff proof (bare /help lists these names; /help <name> shows these
// descs; the names-string walk order is map-randomized by design and
// intentionally not pinned).
func TestCommandRegistryMembership(t *testing.T) {
	wantChat := map[string]string{
		"ban":     "ban a member; bare lists bans: /ban [<name>]",
		"deop":    "revoke op status: /deop <name>",
		"help":    "show available commands",
		"join":    "join a room: /join <room>",
		"kick":    "remove a member: /kick <name>",
		"nick":    "change your display name: /nick <name>",
		"op":      "grant op status: /op <name>",
		"part":    "leave a room: /part <room>",
		"topic":   "show or set the room topic: /topic [<text>]",
		"version": "show the soshell version",
		"who":     "list who is in a room: /who <room>",
	}
	wantLobby := map[string]string{
		"ban":      "ban a member; bare lists bans: /ban [<name>]",
		"clear":    "clear the message view",
		"deop":     "revoke op status: /deop <name>",
		"help":     "show available commands",
		"join":     "join a room: /join <room>",
		"kick":     "remove a member: /kick <name>",
		"login":    "log into a registered account: /login <name>",
		"logout":   "log out of the account",
		"nick":     "change your display name: /nick <name>",
		"op":       "grant op status: /op <name>",
		"register": "create an account: /register <name>",
		"rooms":    "list active rooms",
		"version":  "show the soshell version",
	}
	check := func(label string, table map[string]Command, want map[string]string) {
		t.Helper()
		for name, desc := range want {
			got, ok := table[name]
			if !ok {
				t.Errorf("%s: missing /%s", label, name)
				continue
			}
			if got.desc != desc {
				t.Errorf("%s: /%s desc = %q, want %q", label, name, got.desc, desc)
			}
			if got.handler == nil {
				t.Errorf("%s: /%s has nil handler", label, name)
			}
		}
		for name := range table {
			if _, ok := want[name]; !ok {
				t.Errorf("%s: unexpected /%s (not in pinned set)", label, name)
			}
		}
	}
	check("chat", chatCommands, wantChat)
	check("lobby", lobbyCommands, wantLobby)
}
