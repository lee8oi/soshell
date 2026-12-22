package core

import "strings"

// Display-name command: /nick. Self-registers at init — see the
// drop-in pattern in commands.go.
//
// FG-E (design §4, owner-approved 19 Dec with the Guest- prefix
// reservation): names are COSMETIC ONLY. Guest names are
// unauthenticated and guest impersonation of other guests is
// accepted — nothing in this file (or anywhere else) makes a display
// name authenticate; accounts stay protected by /login.

func init() {
	// RegisterBoth: a rename works from the lobby and from a room
	// (the spec's "in-room /nick" is the room half; the system
	// lines below fire for whatever rooms the session occupies,
	// zero rooms = lobby rename with no lines).
	RegisterBoth("nick", Command{
		desc: "change your display name: /nick <name>",
		handler: func(c *Ctx, _ string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/nick <name>"})
				return
			}
			name := args[0]

			// Owner ruling (19 Dec): the Guest- prefix is reserved
			// so minted random names keep their meaning. Checked
			// before ValidName for the clearer refusal (ValidName
			// rejects the hyphen today anyway — this guard is the
			// visible policy, not the mechanism).
			if strings.HasPrefix(strings.ToLower(name), "guest-") {
				c.Session.SendError("The Guest- prefix is reserved.")
				return
			}
			if !ValidName(name) {
				c.Session.SendError("Invalid name.")
				return
			}

			old := c.Session.Name()
			if name == old {
				c.Session.SendInfo(map[string]string{
					"Text": "You are already known as " + old + "."})
				return
			}

			// Account names are held by their owner: refused for
			// everyone else, fine for the caller's own account.
			// The own-account exception keys on the session's LOGIN
			// (sweep A2), never the display — a user who /nick'd
			// away from their account name can still reclaim a
			// case-variant of it, and only the genuinely
			// authenticated owner gets the exception (EqualFold
			// against the login is the identity test; guests carry
			// no login, so their side never matches).
			if c.Store.HasAccount(name) &&
				!(c.Session.User().Authenticated() &&
					strings.EqualFold(c.Session.LoginName(), name)) {
				c.Session.SendError("That name is held by an account.")
				return
			}

			// Swap the session identity. Login already hands the
			// session its own User copy (Store.Login returns a
			// fresh one), so building another copy here can never
			// alias the store's records. login is CARRIED, never
			// shed (task 092): /nick changes the display only —
			// roles key to the account name and follow it.
			u := c.Session.User()
			c.Session.setUser(&User{Name: name, Email: u.Email,
				auth: u.auth, login: u.login})

			// Tell THIS client so the identity chip and the
			// mention scan's own-name anchor (myName, 085) follow
			// the rename — future @newname tags resolve, @oldname
			// stops matching, own-line self-skip stays correct.
			c.Session.SendStatus(name)

			// Rooms the session occupies learn the rename. New name
			// applies to future lines and /who only — history is
			// parked, prior lines keep the old name.
			for _, rm := range c.Session.Rooms() {
				c.Hub.BroadcastTyped(rm, Outbound{Type: MsgMessage, Data: map[string]string{
					"Kind": "system", "Room": rm,
					"Text": old + " is now known as " + name}}, nil)
			}

			// Resume must restore the NEW name (FG-E): update the
			// token entry in place — the client keeps its raw token.
			if tok := c.Session.resumeTokenOf(); tok != "" {
				c.Store.Tokens.Rename(tok, name)
			}
		},
	})
}
