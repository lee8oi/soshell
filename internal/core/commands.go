package core

import (
	"strconv"
	"strings"
	"sync"
)

// command couples a help description with a handler. Handlers run on
// the session's handler goroutine (distinct from the reader) and may
// use the prompt mechanism for interactive flows like registration.
type command struct {
	desc    string
	handler func(c *Ctx, args []string)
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

	// work receives inbound lines to be interpreted as commands/chat.
	work chan string

	mu       sync.Mutex // guards promptCh
	promptCh chan string
}

// NewCtx builds a context with its work queue.
func NewCtx(sess *Session, hub *Hub, store *UserStore) *Ctx {
	return &Ctx{
		Session: sess,
		Hub:     hub,
		Store:   store,
		work:    make(chan string, 16),
	}
}

// Route delivers an inbound line: to an outstanding prompt if one is
// waiting, else to the handler queue. Called by the reader goroutine.
// The prompt channel is consumed on delivery — one prompt, one
// answer, and no stale prompts swallowing later lines.
func (c *Ctx) Route(line string) {
	c.mu.Lock()
	ch := c.promptCh
	c.promptCh = nil
	c.mu.Unlock()
	if ch != nil {
		ch <- line
		return
	}
	c.work <- line
}

// Handle executes inbound lines sequentially. It is the body of the
// session's handler goroutine, stopping when the work queue closes.
func (c *Ctx) Handle() {
	for line := range c.work {
		c.Dispatch(line)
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
// commands; everything else is chat when in a room, or a hint when
// not. Called only from the handler goroutine.
func (c *Ctx) Dispatch(line string) {
	args := SplitArgs(line)
	if len(args) == 0 {
		return
	}
	inRoom := c.Session.RoomCount() > 0

	if !strings.HasPrefix(args[0], "/") {
		if inRoom {
			// Bare-line legacy clients address the sole room — there
			// is no primary room, so a session in several rooms has
			// no target until the Room-fielded envelope lands.
			room := c.Session.soleRoom()
			if room == "" {
				c.Session.SendError("Connected to multiple rooms; chat needs a target room.")
				return
			}
			// Chat: broadcast to every room member including the
			// sender, so each client (sender included) sees the line
			// prefixed with the sender's display name.
			c.Hub.Broadcast(room, c.Session.Name(), line, nil)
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
	cmd.handler(c, args[1:])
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
func helpCommand(table map[string]command) func(c *Ctx, args []string) {
	return func(c *Ctx, args []string) {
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
		"disconnect": {
			desc: "leave the current room",
			handler: func(c *Ctx, _ []string) {
				// Clear LastRoom on EVERY /disconnect, member or not
				// (member state can lag behind reality after hub-side
				// reaping or a double-/disconnect; resume must land in
				// the lobby regardless — auditor finding F4). The ""
				// clear is set-wide: it wipes the stored room set.
				c.Store.Tokens.TouchRoom(c.Session.resumeTokenOf(), "")
				rooms := c.Session.Rooms()
				if len(rooms) == 0 {
					c.Session.SendError("Not connected to a room.")
					return
				}
				if len(rooms) > 1 {
					c.Session.SendError("Usage: /disconnect <room> (rooms: " + strings.Join(rooms, ", ") + ")")
					return
				}
				room := rooms[0]
				// Typed `left` (F1): emitted while the leaver is still
				// a member, so nil skip (userjoin convention) delivers
				// it to them — the leaver's own leave signal. The
				// userleave below stays after Leave, so no own-leave
				// userleave reaches the leaver (leaves exclude sender).
				c.Hub.BroadcastTyped(room, Outbound{Type: MsgLeft, Data: map[string]string{
					"Room": room}}, nil)
				if !c.Hub.Leave(room, c.Session) {
					c.Session.SendError("Not connected to a room.")
					return
				}
				c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserLeave, Data: map[string]string{
					"Room": room, "User": c.Session.Name()}}, nil)
			},
		},
		"who": {
			desc: "list who is in the room",
			handler: func(c *Ctx, _ []string) {
				rooms := c.Session.Rooms()
				if len(rooms) > 1 {
					c.Session.SendError("Usage: /who <room> (rooms: " + strings.Join(rooms, ", ") + ")")
					return
				}
				room := ""
				if len(rooms) == 1 {
					room = rooms[0]
				}
				names := strings.Join(c.Hub.RoomMembers(room), ", ")
				c.Session.SendInfo(map[string]string{"In room": names})
			},
		},
	}
	chatCommands["help"] = command{desc: "show available commands", handler: helpCommand(chatCommands)}
	chatCommands["version"] = versionCommand

	lobbyCommands = map[string]command{
		"help": {desc: "show available commands"},
		"clear": {
			desc: "clear the message view",
			handler: func(c *Ctx, _ []string) {
				c.Session.sendEnqueue(Outbound{Type: MsgClear})
			},
		},
		"login": {
			desc: "log into a registered account: /login <name>",
			handler: func(c *Ctx, args []string) {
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
			handler: func(c *Ctx, args []string) {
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
			handler: func(c *Ctx, _ []string) {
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
		"connect": {
			desc: "join a room: /connect <room>",
			handler: func(c *Ctx, args []string) {
				if len(args) != 1 {
					c.Session.SendInfo(map[string]string{"Usage": "/connect <room>"})
					return
				}
				room := args[0]
				if !ValidRoom(room) {
					c.Session.SendError("Invalid room name.")
					return
				}
				// Cap on concurrent membership (owner-decided 8;
				// item 66 folded in). An already-joined room does
				// not re-count toward the cap.
				if !c.Session.hasRoom(room) && c.Session.RoomCount() >= MaxRooms {
					c.Session.SendError("You may join at most " + strconv.Itoa(MaxRooms) + " rooms.")
					return
				}
				c.Hub.Join(room, c.Session)
				c.Store.Tokens.TouchRoom(c.Session.resumeTokenOf(), room)
				c.Session.sendEnqueue(Outbound{Type: MsgJoined, Data: map[string]string{"Room": room}})
				c.Hub.BroadcastTyped(room, Outbound{Type: MsgUserJoin, Data: map[string]string{
					"Room": room, "User": c.Session.Name()}}, nil)
			},
		},
		"rooms": {
			desc: "list active rooms",
			handler: func(c *Ctx, _ []string) {
				c.Session.SendInfo(map[string]string{"Rooms": strings.Join(c.Hub.Rooms(), ", ")})
			},
		},
	}
	lobbyCommands["help"] = command{desc: "show available commands", handler: helpCommand(lobbyCommands)}
	lobbyCommands["version"] = versionCommand
	// /connect is ADD under multi-membership (task 62): reachable
	// from the chat table too, so a session can join another room
	// without disconnecting first. Duplicate-join notice copy is
	// item 64's scope.
	chatCommands["connect"] = lobbyCommands["connect"]
}

// versionCommand reports the build version. It lives in both command
// tables — always available, room or lobby.
var versionCommand = command{
	desc: "show the soshell version",
	handler: func(c *Ctx, args []string) {
		c.Session.SendInfo(map[string]string{"Version": Version})
	},
}

// ValidRoom enforces room-name shape: word characters, 2-32 chars.
func ValidRoom(name string) bool {
	return len(name) >= 2 && len(name) <= 32 && nameRe.MatchString(name)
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
