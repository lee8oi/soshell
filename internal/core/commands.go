package core

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// DROP-IN PATTERN — adding a command (task 081 registration seam;
// owner direction 18 Dec — source-level only, no runtime loading):
//
//  1. Add (or extend) a family file in this package: cmd_room.go
//     (join/part/who), cmd_session.go (login/register/logout),
//     cmd_util.go (clear/rooms). Families are conventional, not
//     enforced — a new family gets its own cmd_<family>.go.
//  2. From that file's init(), register:
//     RegisterChat("name", Command{desc: "...", handler: ...})
//     — or RegisterLobby / RegisterBoth for dual-table commands.
//  3. Handler signature: func(c *Ctx, room string, args []string).
//     Nothing else to touch: Dispatch, /help, and both tables pick
//     the command up automatically (help output derives from the
//     tables at call time).
//
// INIT ORDER: the table maps are package-level vars, so they exist
// before any init() runs; registrations only write those maps and
// never depend on another file's init() having completed. Same-
// package init() runs in filename order — do not rely on it.

// Command couples a help description with a handler. Handlers run on
// the session's handler goroutine (distinct from the reader) and may
// use the prompt mechanism for interactive flows like registration.
type Command struct {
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

	// ChatLimiter applies the chat abuse floor (rate limit; task
	// 084). Nil disables limiting — ServeWS wires the server's
	// limiter, while direct-ctx tests default to unlimited.
	ChatLimiter *ChatLimiter

	// CommandLimiter applies the command floor (sweep B1): a
	// separate ChatLimiter instance with its own buckets — a
	// command flood never consumes chat tokens and vice versa.
	// Nil disables limiting (direct-ctx tests default unlimited).
	CommandLimiter *ChatLimiter

	// GlobalAdmins is the set of server-operator account names
	// (lowercase; task 092) — configured by server flag, never
	// chat-mutable. Nil = no operators. ServeWS wires it.
	GlobalAdmins map[string]bool

	// work receives inbound lines (with the envelope's Room tag,
	// "" when untagged) to be interpreted as commands/chat.
	work chan workItem

	// chatBucket is this session's chat-rate bucket + throttle-
	// episode flag. Only the handler goroutine touches it (Dispatch
	// → ChatLimiter.Allow is the sole caller), so it needs no lock.
	chatBucket bucket

	// cmdBucket is this session's command-rate bucket (sweep B1) —
	// same ownership rule as chatBucket: handler goroutine only.
	cmdBucket bucket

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

// maxChatRunes is the chat text length cap in Unicode code points
// (task 084; design §4 FG-A — 1,000, owner-adopted 19 Dec). Overlong
// lines are rejected whole, never truncated. Chat text only: commands
// keep their own validation and never reach this check.
const maxChatRunes = 1000

// readOnlyCommands bypass the command floor (sweep B1): these
// perform no store writes and no hub mutation — /help and /version
// read static state, /who and /rooms read the hub, /clear is a
// session-local view reset — so they cannot drive the persistLocked
// amplification the floor exists to stop, and throttling reads
// would punish the legitimate user mid-interaction (help-seeking
// during a flood). Chosen over a per-command struct flag: the
// registry's Command shape and the help/registry pins stay
// untouched, and the set lives beside the floor that consumes it.
var readOnlyCommands = map[string]bool{
	"help": true, "who": true, "rooms": true, "version": true, "clear": true,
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
			// Abuse floor (task 084, design §4 FG-A), chat text
			// only: length cap first (content validation — an
			// invalid line is rejected as invalid, not throttled),
			// then the rate bucket; both gate the broadcast below.
			// The lobby hint path and commands are untouched.
			if utf8.RuneCountInString(line) > maxChatRunes {
				c.Session.SendError("Message too long (max 1,000 characters).")
				return
			}
			if c.ChatLimiter != nil {
				if ok, notice := c.ChatLimiter.Allow(&c.chatBucket, c.RemoteIP); !ok {
					if notice {
						c.Session.SendError("You're sending messages too quickly. Slow down.")
					}
					return
				}
			}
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
	lower := strings.ToLower(cmdName)
	// Command abuse floor (sweep B1): every gated command can
	// trigger a full persistLocked, so commands get their own
	// session + IP token bucket (separate limiter instance — no
	// cross-talk with chat tokens). Placed BEFORE the table lookup
	// so both the lobby and chat tables (and unknown-command spam)
	// are covered. Read-only commands bypass (no store writes or
	// hub mutation — the amplification the floor exists to stop;
	// throttling reads would punish the legitimate user
	// mid-interaction). Nil limiter = unlimited (direct-ctx tests).
	if !readOnlyCommands[lower] && c.CommandLimiter != nil {
		if ok, notice := c.CommandLimiter.Allow(&c.cmdBucket, c.RemoteIP); !ok {
			if notice {
				c.Session.SendError("You're sending commands too quickly. Slow down.")
			}
			return
		}
	}
	table := lobbyCommands
	if inRoom {
		table = chatCommands
	}
	cmd, ok := table[lower]
	if !ok {
		// Cap the reflected command name (sweep B11): args[0] is
		// attacker-controlled — echo at most 32 runes (rune-safe,
		// so the JSON never carries a split UTF-8 sequence). The
		// table lookup above already consumed the full name; only
		// this echo is bounded.
		echo := cmdName
		if r := []rune(echo); len(r) > 32 {
			echo = string(r[:32]) + "..."
		}
		c.Session.SendError("Command not found: " + echo)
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
func helpCommand(table map[string]Command) func(c *Ctx, _ string, args []string) {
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

// ===== Command registration seam (task 081) =====
// The drop-in pattern for adding a command is documented at the top
// of this file.

// RegisterChat adds cmd to the in-room (chat) command table under
// name (last registration wins on a duplicate name).
func RegisterChat(name string, cmd Command) {
	chatCommands[name] = cmd
}

// RegisterLobby adds cmd to the lobby command table (same overwrite
// semantics as RegisterChat).
func RegisterLobby(name string, cmd Command) {
	lobbyCommands[name] = cmd
}

// RegisterBoth adds the same command value to both tables — for
// commands reachable from the lobby and in-room alike (/join,
// /version). Replaces the old chatCommands["join"] =
// lobbyCommands["join"] retable (identical value-copy semantics).
func RegisterBoth(name string, cmd Command) {
	chatCommands[name] = cmd
	lobbyCommands[name] = cmd
}

// chatCommands are available while connected to a room;
// lobbyCommands before joining a room. Package-level vars: the maps
// exist before any init() runs, so cross-file registration order is
// irrelevant (init-order note in the file header).
var (
	chatCommands = map[string]Command{}
	lobbyCommands = map[string]Command{}
)

// Meta commands register here with the registry: /help is per-table
// (each closure captures its own table — read at call time, not init
// time) and /version is shared. Family commands self-register from
// their cmd_*.go files.
func init() {
	RegisterChat("help", Command{desc: "show available commands", handler: helpCommand(chatCommands)})
	RegisterLobby("help", Command{desc: "show available commands", handler: helpCommand(lobbyCommands)})
	RegisterBoth("version", versionCommand)
}

// versionCommand reports the build version. It lives in both command
// tables — always available, room or lobby.
var versionCommand = Command{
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
