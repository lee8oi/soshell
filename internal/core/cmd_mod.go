package core

import (
	"strconv"
	"strings"
)

// Moderation commands (task 094; design/channel-ops §4–§6 as amended
// by the owner 19 Dec): /kick, /ban (+ the bare any-member banlist
// view), and the join-path ban check. Self-registers at init — see
// the drop-in pattern in commands.go.
//
// Ban records are DURABLE (owner amendment 2 — the doc §4
// room-lifetime model is superseded on persistence; its account+IP
// resolution rules STAND): names and IPs live in the store's
// roomRecords beside roles/topics, survive restart and room-empty
// GC, and die only when an admin clears them (no /unban in scope).
// Resolution records BOTH the account name (authenticated target or
// known account) and the target's RemoteIP — the IP closes the /nick
// rename evasion hole (rename keeps the IP). Residual accepted on
// record: shared-NAT collision can exclude innocents; mobile IPs
// churn; the spine refuses durable identity.
//
// Kick is an ATTENTION tool composing with ban: instant rejoin is an
// honest caveat (no rejoin cooldowns — out of scope). Severity:
// zero vocabulary growth — cautions stay reserved/unpopulated; the
// kicked target gets NO error frame (flag-(b) applied prospectively);
// ban-at-join IS alert (Sev absent, default).

// containsFold reports whether list holds s case-insensitively.
func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// isBanned reports whether sess matches room's durable ban set.
// Account-name path: the authenticated login, or the display name
// (a guest presenting a banned account's name is the impersonation
// the record exists to refuse). IP path: the connection captured at
// upgrade — checked regardless of the name presented, which is what
// keeps a renamed evader out. An empty IP (harness sessions built
// outside ServeWS) never matches. Takes store+session (not Ctx) so
// the resume rejoin path (096, server.go handleResume) shares the
// exact same check as /join.
func isBanned(store *UserStore, sess *Session, room string) bool {
	b := store.Ban(room)
	if len(b.Names) == 0 && len(b.IPs) == 0 {
		return false
	}
	if sess.User().Authenticated() {
		if login := sess.LoginName(); login != "" &&
			containsFold(b.Names, login) {
			return true
		}
	}
	if name := sess.Name(); name != "" &&
		containsFold(b.Names, name) {
		return true
	}
	if ip := sess.RemoteIP(); ip != "" &&
		containsFold(b.IPs, ip) {
		return true
	}
	return false
}

// ejectMember removes member from room through the existing 094
// left machinery: the token's stored room set drops first (F4 — a
// later resume never resurrects an ejected membership), then the
// leaver-only left frame carries the optional Reason key (072
// delivery — every left the client sees is its own), then a polite
// system line lands in Status (system-info, NO dot, no error frame:
// the removal is done TO the user, not a failure of their intent).
// Co-members learn via the userleave broadcast; the departed target
// gets neither broadcast (already out of the member set). Reports
// false when the member had already raced out (no frames sent).
func ejectMember(c *Ctx, room string, member *Session, reason string) bool {
	c.Store.Tokens.RemoveRoom(member.resumeTokenOf(), room)
	if !c.Hub.Leave(room, member) {
		return false
	}
	member.sendEnqueue(Outbound{Type: MsgLeft, Data: map[string]string{
		"Room": room, "Reason": reason}})
	member.SendMessage("system",
		"You were removed from "+room+" by "+c.Session.Name()+".")
	c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserLeave, Data: map[string]string{
		"Room": room, "User": member.Name()}}, nil)
	return true
}

// systemEvent broadcasts a room-scoped system line (086 routing —
// Kind:"system" + Room tag; zero client changes).
func systemEvent(c *Ctx, room, text string) {
	c.Hub.BroadcastTyped(room, Outbound{Type: MsgMessage, Data: map[string]string{
		"Kind": "system", "Room": room, "Text": text}}, nil)
}

func init() {
	RegisterBoth("kick", Command{
		desc: "remove a member: /kick <name>",
		handler: func(c *Ctx, room string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/kick <name>"})
				return
			}
			target, ok := resolveRoleRoom(c, room, "/kick <name>")
			if !ok {
				return
			}
			if !c.isOpOrBetter(target) {
				c.Session.SendError("You need op status in this room.")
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
			// Founder protection (sweep A3): mirror /deop's guard
			// — an op cannot kick the room founder; the global
			// admin's supersession is the sole exception. The
			// durable record decides; a founderless room's empty
			// record never matches. Guests hold no login, so they
			// can never be the founder.
			if f := c.Store.Founder(target); f != "" &&
				member.LoginName() != "" &&
				strings.EqualFold(f, member.LoginName()) &&
				!c.isGlobalAdmin() {
				c.Session.SendError("The founder cannot be kicked.")
				return
			}
			// Op-vs-op protection (owner ruling 21 Dec): ops are
			// peers — an op cannot kick a peer op holding the same
			// room's op record; only the founder or a global admin
			// may act on an op (the founder guard's exception
			// precedent above). The durable record decides; a
			// roleless room's empty record never matches. Guests
			// hold no login, so they can never be an op.
			if member.LoginName() != "" &&
				c.Store.IsOp(target, member.LoginName()) &&
				!c.isFounder(target) && !c.isGlobalAdmin() {
				c.Session.SendError("The op cannot be kicked.")
				return
			}
			if !ejectMember(c, target, member,
				"kicked by "+c.Session.Name()) {
				c.Session.SendError("No such member.")
				return
			}
			systemEvent(c, target,
				member.Name()+" was removed by "+c.Session.Name()+".")
		},
	})

	RegisterBoth("ban", Command{
		desc: "ban a member; bare lists bans: /ban [<name>]",
		handler: func(c *Ctx, room string, args []string) {
			// Bare form: ANY-MEMBER banlist view (owner ruling
			// 19 Dec — transparency, no new verb; guests too).
			if len(args) == 0 {
				target, ok := resolveRoleRoom(c, room, "/ban [<name>]")
				if !ok {
					return
				}
				b := c.Store.Ban(target)
				if len(b.Names) == 0 && len(b.IPs) == 0 {
					c.Session.SendInfo(map[string]string{"Text": "No bans."})
					return
				}
				// F4 (owner ruling 20 Dec: MASK): the any-member
				// view shows account names verbatim — names were
				// the transparency concern — but full IPs are
				// op-or-better detail; non-op callers get the
				// count form "IP-banned (n)" only. View shaping
				// alone: the durable record, the /ban mutation
				// path, and isBanned are untouched. Op-or-better
				// view line shape unchanged (full detail for
				// those who can act on it).
				parts := make([]string, 0, len(b.Names)+1)
				parts = append(parts, b.Names...)
				if len(b.IPs) > 0 {
					if c.isOpOrBetter(target) {
						parts = append(parts, b.IPs...)
					} else {
						parts = append(parts,
							"IP-banned ("+strconv.Itoa(len(b.IPs))+")")
					}
				}
				c.Session.SendInfo(map[string]string{
					"Text": "Banned: " + strings.Join(parts, ", ")})
				return
			}
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/ban <name>"})
				return
			}
			target, ok := resolveRoleRoom(c, room, "/ban <name>")
			if !ok {
				return
			}
			// Same op-or-better gate shape as 093's /topic — the
			// only failing tier is non-op, so the owner-tier copy
			// ("You need to be the room owner.") stays reserved
			// vocabulary for a future founder-only gate.
			if !c.isOpOrBetter(target) {
				c.Session.SendError("You need op status in this room.")
				return
			}
			member, ambiguous := findMember(c, target, args[0])
			if ambiguous {
				c.Session.SendError("Ambiguous name. Use the account name.")
				return
			}
			var name, ip string
			if member != nil {
				if member.User().Authenticated() {
					name = strings.ToLower(member.LoginName())
				}
				ip = member.RemoteIP()
			} else if c.Store.HasAccount(args[0]) {
				// Offline known account: name-only record (no
				// live connection to read an IP from).
				name = strings.ToLower(args[0])
			}
			if name == "" && ip == "" {
				c.Session.SendError("No such member.")
				return
			}
			// Founder protection (sweep A3): same guard as /kick,
			// covering BOTH target shapes — the live member's
			// login (name carries it above) and the offline
			// known-account branch (name = args[0]). Global
			// admin may still ban the founder.
			if f := c.Store.Founder(target); f != "" && name != "" &&
				strings.EqualFold(f, name) && !c.isGlobalAdmin() {
				c.Session.SendError("The founder cannot be banned.")
				return
			}
			// Op-vs-op protection (owner ruling 21 Dec): same
			// guard as /kick, covering BOTH target shapes — the
			// single `name` carries the account identity in each
			// (the live member's lowercased login; the offline
			// known-account args[0]), so durably banning an
			// absent op is refused too. Founder/GA may still
			// ban an op; a guest target leaves name empty and
			// can never be an op.
			if name != "" && c.Store.IsOp(target, name) &&
				!c.isFounder(target) && !c.isGlobalAdmin() {
				c.Session.SendError("The op cannot be banned.")
				return
			}
			// Durable record in ONE lock scope (audit F2): the
			// old read-modify-write over Ban/SetBan lost a writer
			// when two /ban ran concurrently (whole-value replace).
			// Dedup: re-adding an existing name or ip is a no-op
			// (same name twice = one entry).
			c.Store.AddBanEntry(target, name, ip)

			who := args[0]
			if member != nil {
				who = member.Name()
				ejectMember(c, target, member,
					"banned by "+c.Session.Name())
			}
			systemEvent(c, target,
				who+" was banned by "+c.Session.Name()+".")
		},
	})
}
