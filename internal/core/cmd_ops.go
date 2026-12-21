package core

import "strings"

// Room role commands: /op, /deop (task 092; design/channel-ops §2
// as amended by the owner 19 Dec — two room tiers + a config-
// assigned global admin above them, durable records). Self-registers
// at init — see the drop-in pattern in commands.go.
//
// Role keys are ACCOUNT login names (User.login), never display
// names nor session pointers: /nick is cosmetic and can neither
// shed nor assume a role — the audited account-name guard is the
// impersonation defense. Guests hold no roles; roleless rooms keep
// today's any-member culture (no gate reads a record that is absent).

// isGlobalAdmin: the session is authenticated and its login name is
// a configured server operator (-admin flag — a server-config act,
// never chat-mutable). Supersedes room powers in any room.
func (c *Ctx) isGlobalAdmin() bool {
	if !c.Session.User().Authenticated() {
		return false
	}
	login := c.Session.LoginName()
	return login != "" && c.GlobalAdmins[login]
}

// isFounder: the session's ACCOUNT founded room (durable record).
// Founder power is inherent in the record — never list-stored ops.
func (c *Ctx) isFounder(room string) bool {
	if !c.Session.User().Authenticated() {
		return false
	}
	login := c.Session.LoginName()
	return login != "" && c.Store.Founder(room) == login
}

// isOp: the session's ACCOUNT holds op in room.
func (c *Ctx) isOp(room string) bool {
	if !c.Session.User().Authenticated() {
		return false
	}
	login := c.Session.LoginName()
	return login != "" && c.Store.IsOp(room, login)
}

// isOpOrBetter: founder, op, or global admin — the gate 093/094
// consume for op-tier commands (global admin supersedes everywhere,
// including foreign/founderless rooms).
func (c *Ctx) isOpOrBetter(room string) bool {
	return c.isFounder(room) || c.isOp(room) || c.isGlobalAdmin()
}

// resolveRoleRoom picks the room a role command acts on: the
// envelope tag when this session is a member of it — or when the
// caller is a global admin (foreign rooms are in scope for
// supersession) — else the sole room, else a usage refusal.
// Non-admins never act on a foreign tag (E1 discipline: the tag is
// ignored, not honored).
func resolveRoleRoom(c *Ctx, room, usage string) (string, bool) {
	if room != "" && (c.Session.hasRoom(room) || c.isGlobalAdmin()) {
		return room, true
	}
	if sole := c.Session.soleRoom(); sole != "" {
		return sole, true
	}
	if c.Session.RoomCount() == 0 {
		c.Session.SendError("Not connected to a room.")
		return "", false
	}
	c.Session.SendError("Usage: " + usage + " (rooms: " +
		strings.Join(c.Session.Rooms(), ", ") + ")")
	return "", false
}

// findMember resolves an /op /deop /kick /ban target to a live
// member of room (case-insensitive): exact account login first,
// then a single display match. ambiguous=true (with a nil session)
// means several display matches compete and no login matched — the
// caller sends the refusal (security sweep A1).
func findMember(c *Ctx, room, name string) (*Session, bool) {
	return c.Hub.MemberByAny(room, name)
}

func init() {
	RegisterBoth("op", Command{
		desc: "grant op status: /op <name>",
		handler: func(c *Ctx, room string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/op <name>"})
				return
			}
			target, ok := resolveRoleRoom(c, room, "/op <name>")
			if !ok {
				return
			}
			// Permission: founder or global admin (ops cannot op —
			// flat two-tier; §3's uniform refusal copy).
			if !c.isFounder(target) && !c.isGlobalAdmin() {
				c.Session.SendError("You need to be the room owner.")
				return
			}
			member, ambiguous := findMember(c, target, args[0])
			if ambiguous {
				c.Session.SendError("Ambiguous name. Use the account name.")
				return
			}
			if member == nil {
				c.Session.SendError("No such member.")
				return
			}
			if !member.User().Authenticated() {
				c.Session.SendError("Ops must be logged in.")
				return
			}
			login := member.LoginName()
			// The founder's power is inherent — already op-or-better.
			if c.Store.Founder(target) == login {
				c.Session.SendInfo(map[string]string{
					"Text": member.Name() + " is already an op."})
				return
			}
			if !c.Store.AddOp(target, login) {
				c.Session.SendInfo(map[string]string{
					"Text": member.Name() + " is already an op."})
				return
			}
			c.Session.SendInfo(map[string]string{
				"Text": member.Name() + " is now an op."})
		},
	})

	RegisterBoth("deop", Command{
		desc: "revoke op status: /deop <name>",
		handler: func(c *Ctx, room string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/deop <name>"})
				return
			}
			target, ok := resolveRoleRoom(c, room, "/deop <name>")
			if !ok {
				return
			}
			if !c.isFounder(target) && !c.isGlobalAdmin() {
				c.Session.SendError("You need to be the room owner.")
				return
			}

			// Resolve the target's ACCOUNT: the durable founder
			// record (present or absent — deop must reach a stale
			// founder), else a live member's login, else the op
			// record itself (deop an absent op by account name —
			// account-keyed paths run regardless of any display
			// ambiguity in the room; A1 changes live-member
			// resolution only).
			m, ambiguous := findMember(c, target, args[0])
			var login string
			if f := c.Store.Founder(target); f != "" &&
				strings.EqualFold(f, args[0]) {
				login = f
			} else if m != nil && m.User().Authenticated() {
				login = m.LoginName()
			} else {
				for _, op := range c.Store.OpList(target) {
					if strings.EqualFold(op, args[0]) {
						login = op
						break
					}
				}
			}
			if login == "" {
				if ambiguous {
					c.Session.SendError("Ambiguous name. Use the account name.")
					return
				}
				if m != nil {
					// Present but not role-bearing: plain notice.
					c.Session.SendInfo(map[string]string{
						"Text": m.Name() + " is not an op."})
					return
				}
				c.Session.SendError("No op by that name.")
				return
			}

			// Founder guard: cannot deop the founder — EXCEPT the
			// global admin, whose supersession is the sole
			// exception to founder immutability (clears the record;
			// /transfer-style re-assignment stays deferred, §7).
			if f := c.Store.Founder(target); f != "" &&
				strings.EqualFold(f, login) {
				if !c.isGlobalAdmin() {
					c.Session.SendError("The founder cannot be deopped.")
					return
				}
				c.Store.ClearFounder(target)
				c.Session.SendInfo(map[string]string{
					"Text": args[0] + " is no longer the founder."})
				return
			}

			if !c.Store.IsOp(target, login) {
				c.Session.SendInfo(map[string]string{
					"Text": args[0] + " is not an op."})
				return
			}
			c.Store.RemoveOp(target, login)
			c.Session.SendInfo(map[string]string{
				"Text": args[0] + " is no longer an op."})
		},
	})
}
