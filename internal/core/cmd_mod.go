package core

import "strings"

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
			member := findMember(c, target, args[0])
			if member == nil {
				c.Session.SendError("No such member.")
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
				parts := make([]string, 0, len(b.Names)+len(b.IPs))
				parts = append(parts, b.Names...)
				parts = append(parts, b.IPs...)
				if len(parts) == 0 {
					c.Session.SendInfo(map[string]string{"Text": "No bans."})
					return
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
			member := findMember(c, target, args[0])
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
			// Durable record: read-modify-write over copies so a
			// concurrent writer's slice backing is never shared
			// (Ban returns the stored slices by header).
			b := c.Store.Ban(target)
			names := append([]string(nil), b.Names...)
			ips := append([]string(nil), b.IPs...)
			if name != "" && !containsFold(names, name) {
				names = append(names, name)
			}
			if ip != "" && !containsFold(ips, ip) {
				ips = append(ips, ip)
			}
			c.Store.SetBan(target, roomBan{Names: names, IPs: ips})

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
