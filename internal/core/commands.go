package core

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// command couples a help description with a handler. Handlers run on
// the session's handler goroutine (distinct from the reader) and may
// use the prompt mechanism for interactive flows like registration.
type command struct {
	desc    string
	handler func(c *Ctx, room string, args []string)
}

// Ctx bundles what a command handler needs. Session exposes only
// send-methods; the hub and store are shared infrastructure.
type Ctx struct {
	Session *Session
	Hub     *Hub
	Store   *UserStore

	// RemoteIP identifies the connecting client for throttling.
	RemoteIP string

	// LoginLimiter throttles failed logins (per account and per IP).
	// May be nil in tests that don't care.
	LoginLimiter *Limiter

	// work receives inbound lines (with the envelope's Room tag,
	// "" when untagged) to be interpreted as commands/chat.
	work chan workItem

	mu       sync.Mutex // guards promptCh
	promptCh chan string
}

// workItem is one inbound line on its way to Dispatch. room carries
// the envelope's Data["Room"] tag ("" = untagged/legacy line);
// prompt-channel answers never carry it (room-agnostic by design).
type workItem struct {
	text string
	room string
}

// NewCtx builds a context with its work queue.
func NewCtx(sess *Session, hub *Hub, store *UserStore) *Ctx {
	return &Ctx{
		Session: sess,
		Hub:     hub,
		Store:   store,
		work:    make(chan workItem, 16),
	}
}

// Route delivers an inbound line: to an outstanding prompt if one is
// waiting, else to the handler queue. Called by the reader goroutine.
// The prompt channel is consumed on delivery — one prompt, one
// answer, and no stale prompts swallowing later lines. Prompt answers
// are room-agnostic: only the line crosses, never the envelope Data.
func (c *Ctx) Route(line, room string) {
	c.mu.Lock()
	ch := c.promptCh
	c.promptCh = nil
	c.mu.Unlock()
	if ch != nil {
		ch <- line
		return
	}
	c.work <- workItem{text: line, room: room}
}

// Handle executes inbound lines sequentially. It is the body of the
// session's handler goroutine, stopping when the work queue closes.
func (c *Ctx) Handle() {
	for it := range c.work {
		c.Dispatch(it.text, it.room)
	}
}

// CloseDrain releases prompt waiters and stops the handler goroutine.
func (c *Ctx) CloseDrain() {
	c.mu.Lock()
	ch := c.promptCh
	c.promptCh = nil
	c.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	close(c.work)
}

// Dispatch interprets one inbound line. Lines beginning with "/" are
// commands (room-agnostic — they resolve rooms from their own args);
// everything else is chat when in a room, targeted by the envelope's
// Room tag with a sole-room fallback for untagged legacy lines, or a
// hint when not in a room. room is "" for bare legacy lines. Called
// only from the handler goroutine.
func (c *Ctx) Dispatch(line, room string) {
	args := SplitArgs(line)
	if len(args) == 0 {
		return
	}
	inRoom := c.Session.RoomCount() > 0

	if !strings.HasPrefix(args[0], "/") {
		if inRoom {
			target := room
			if target == "" {
				// Untagged line (legacy client): the sole room —
				// byte-identical for single-room sessions; a session
				// in several rooms has no default target (accepted).
				target = c.Session.soleRoom()
				if target == "" {
					c.Session.SendError("Connected to multiple rooms; chat needs a target room.")
					return
				}
			} else if !c.Session.hasRoom(target) {
				// Server-accepted tag: chat only reaches rooms the
				// sender belongs to. Copy pass (task 074): "You're
				// not in ..." + punctuation absorption (the tag is
				// free-form client input).
				c.Session.SendError(endSentence("You're not in " + target))
				return
			}
			// Chat: broadcast to every room member including the
			// sender, so each client (sender included) sees the line
			// prefixed with the sender's display name.
			c.Hub.Broadcast(target, c.Session.Name(), line, nil)
		} else {
			c.Session.SendInfo(map[string]string{
				"Hint": "Type /help for available commands.",
			})
		}
		return
	}

	cmdName := strings.TrimPrefix(args[0], "/")
	table := lobbyCommands
	if inRoom {
		table = chatCommands
	}
	cmd, ok := table[strings.ToLower(cmdName)]
	if !ok {
		c.Session.SendError("Command not found: " + cmdName)
		return
	}
	cmd.handler(c, room, args[1:])
}

// SplitArgs tokenizes a command line, honoring double/single/backtick
// quoting. Unlike the old getArgs, quotes are stripped: "two words"
// is one argument equal to "two words" (the old regex kept the quote
// characters, breaking quoting entirely).
func SplitArgs(line string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'' || r == '`':
			quote = r
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return args
}

// helpCommand builds a help handler over a table.
func helpCommand(table map[string]command) func(c *Ctx, _ string, args []string) {
	return func(c *Ctx, _ string, args []string) {
		if len(args) == 0 {
			names := ""
			for name := range table {
				names += " /" + name
			}
			c.Session.SendInfo(map[string]string{"Commands": names})
			return
		}
		cmd, ok := table[strings.ToLower(args[0])]
		if !ok {
			c.Session.SendError("Command not available: " + args[0])
			return
		}
		c.Session.SendInfo(map[string]string{strings.ToLower(args[0]): cmd.desc})
	}
}

// chatCommands are available while connected to a room. help entries
// are wired in init since helpCommand(table) is self-referential.
var chatCommands map[string]command

// lobbyCommands are available before joining a room. Wired in init
// for the same reason.
var lobbyCommands map[string]command

func init() {
	chatCommands = map[string]command{
		"help": {desc: "show available commands"},
		"part": {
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
		},
		"who": {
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
				names := strings.Join(c.Hub.RoomMembers(room), ", ")
				// Room rides the info frame ONLY at this bare-arg
				// emission when the tag was honored (ruling §1) —
				// never auto-attached inside SendInfo.
				if tagged {
					c.Session.SendInfo(map[string]string{"In room": names, "Room": room})
				} else {
					c.Session.SendInfo(map[string]string{"In room": names})
				}
			},
		},
	}
	chatCommands["help"] = command{desc: "show available commands", handler: helpCommand(chatCommands)}
	chatCommands["version"] = versionCommand

	lobbyCommands = map[string]command{
		"help": {desc: "show available commands"},
		"clear": {
			desc: "clear the message view",
			handler: func(c *Ctx, _ string, _ []string) {
				c.Session.sendEnqueue(Outbound{Type: MsgClear})
			},
		},
		"login": {
			desc: "log into a registered account: /login <name>",
			handler: func(c *Ctx, _ string, args []string) {
				if len(args) != 1 {
					c.Session.SendInfo(map[string]string{"Usage": "/login <name>"})
					return
				}
				ip := c.RemoteIP
				acctKey := "acct:" + strings.ToLower(args[0])
				ipKey := "ip:" + ip
				lim := c.LoginLimiter
				if !lim.Allow(acctKey) || !lim.Allow(ipKey) {
					c.Session.SendError("Too many failed attempts. Try again later.")
					return
				}
				pass, ok := c.PromptSecure("Password for " + args[0] + ":")
				if !ok {
					return
				}
				u, err := c.Store.Login(args[0], pass)
				if err != nil {
					lim.Fail(acctKey)
					lim.Fail(ipKey)
					c.Session.SendError("Login failed.")
					return
				}
				lim.Success(acctKey)
				lim.Success(ipKey)
				c.Session.setUser(u)
				c.Session.SendStatus(u.Name)
				c.Session.sendEnqueue(Outbound{Type: MsgLogin, Data: map[string]string{"Name": u.Name}})
				c.Session.SendMessage("system", "Welcome back, "+u.Name)
				// Reissue the resume token under the account identity.
				c.Session.issueResumeToken(c.Store.Tokens)
			},
		},
		"register": {
			desc: "create an account: /register <name>",
			handler: func(c *Ctx, _ string, args []string) {
				if len(args) != 1 {
					c.Session.SendInfo(map[string]string{"Usage": "/register <name>"})
					return
				}
				name := args[0]
				email, ok := c.Prompt("Enter your email address:")
				if !ok {
					return
				}
				if !ValidEmail(email) {
					c.Session.SendError("Bad email address.")
					return
				}
				pass1, ok := c.PromptSecure("Enter a good password (8-72 characters):")
				if !ok {
					return
				}
				if !ValidPassword(pass1) {
					c.Session.SendError("Password must be 8 to 72 characters long.")
					return
				}
				pass2, ok := c.PromptSecure("Re-enter your password:")
				if !ok {
					return
				}
				if pass1 != pass2 {
					c.Session.SendError("Failed! Passwords did not match.")
					return
				}
				if err := c.Store.Register(name, pass1, email); err != nil {
					c.Session.SendError(err.Error())
					return
				}
				c.Session.SendMessage("system", "User account created (don't forget your password!)")
			},
		},
		"logout": {
			desc: "log out of the account",
			handler: func(c *Ctx, _ string, _ []string) {
				if !c.Session.User().Authenticated() {
					c.Session.SendError("Not logged in.")
					return
				}
				// Deleting the token unbinds this device: resume after
				// /logout must start fresh (security requirement).
				if tok := c.Session.resumeTokenOf(); tok != "" {
					c.Store.Tokens.Delete(tok)
					c.Session.setResumeToken("")
				}
				old := c.Session.Name()
				c.Session.setUser(NewGuest())
				c.Session.SendStatus(c.Session.Name())
				c.Session.sendEnqueue(Outbound{Type: MsgLogout, Data: map[string]string{"Name": old}})
				c.Session.SendMessage("system", "You have logged out.")
			},
		},
		"join": {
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
				c.Hub.Join(room, c.Session)
				c.Store.Tokens.AddRoom(c.Session.resumeTokenOf(), room)
				c.Session.sendEnqueue(Outbound{Type: MsgJoined, Data: map[string]string{"Room": room}})
				c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserJoin, Data: map[string]string{
					"Room": room, "User": c.Session.Name()}}, nil)
			},
		},
		"rooms": {
			desc: "list active rooms",
			handler: func(c *Ctx, _ string, _ []string) {
				c.Session.SendInfo(map[string]string{"Rooms": strings.Join(c.Hub.Rooms(), ", ")})
			},
		},
	}
	lobbyCommands["help"] = command{desc: "show available commands", handler: helpCommand(lobbyCommands)}
	lobbyCommands["version"] = versionCommand
	// /join is ADD under multi-membership (task 62): reachable
	// from the chat table too, so a session can join another room
	// without leaving first. Duplicate-join notice: task 64.
	chatCommands["join"] = lobbyCommands["join"]
}

// versionCommand reports the build version. It lives in both command
// tables — always available, room or lobby.
var versionCommand = command{
	desc: "show the soshell version",
	handler: func(c *Ctx, _ string, args []string) {
		c.Session.SendInfo(map[string]string{"Version": Version})
	},
}

// ValidRoom enforces room-name shape: word characters, 2-32 chars.
func ValidRoom(name string) bool {
	return len(name) >= 2 && len(name) <= 32 && nameRe.MatchString(name)
}

// endSentence appends a terminal "." unless the text already ends in
// Unicode punctuation (task 074: a free-form room arg or an
// unvalidated registry name like "bad name!" must never compose to
// "!."-class double punctuation). The interpolated name keeps its
// characters — only the composed sentence is tidied. Rooms that
// pass ValidRoom are word-only and never take the absorb path; the
// reachable carriers are user-typed args (Not in ...) and the
// rejoin notice over the no-validate registry.
func endSentence(s string) string {
	if s == "" {
		return s
	}
	if last, _ := utf8.DecodeLastRuneInString(s); last != utf8.RuneError && unicode.IsPunct(last) {
		return s
	}
	return s + "."
}

// Prompt sends a plain-text prompt and waits on the handler goroutine
// for the reader to deliver the next inbound line.
func (c *Ctx) Prompt(text string) (string, bool) {
	ch := make(chan string, 1)
	c.mu.Lock()
	c.promptCh = ch
	c.mu.Unlock()
	c.Session.SendPrompt("line", text)
	ans, ok := <-ch
	return ans, ok
}

// PromptSecure is like Prompt but asks the client to mask its input
// field until the answer is sent.
func (c *Ctx) PromptSecure(text string) (string, bool) {
	ch := make(chan string, 1)
	c.mu.Lock()
	c.promptCh = ch
	c.mu.Unlock()
	c.Session.SendPrompt("secure", text)
	ans, ok := <-ch
	return ans, ok
}
