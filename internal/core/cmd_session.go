package core

import "strings"

// Account/session commands: /login, /register, /logout (lobby family).
// Self-registers at init — see the drop-in pattern in commands.go.

func init() {
	RegisterLobby("login", Command{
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
	})

	RegisterLobby("register", Command{
		desc: "create an account: /register <name>",
		handler: func(c *Ctx, _ string, args []string) {
			if len(args) != 1 {
				c.Session.SendInfo(map[string]string{"Usage": "/register <name>"})
				return
			}
			// Sweep B3: throttle at command entry, BEFORE the first
			// prompt — a blocked attempt must never reach any prompt
			// step (or the bcrypt path behind it). Same limiter
			// instance, keys, and refusal copy as /login by design:
			// five failed /register attempts also block this IP's
			// /login (shared ip: key — the same keyed-limiter stance
			// B4 accepted for login).
			ip := c.RemoteIP
			acctKey := "acct:" + strings.ToLower(args[0])
			ipKey := "ip:" + ip
			lim := c.LoginLimiter
			if !lim.Allow(acctKey) || !lim.Allow(ipKey) {
				c.Session.SendError("Too many failed attempts. Try again later.")
				return
			}
			name := args[0]
			email, ok := c.Prompt("Enter your email address:")
			if !ok {
				return
			}
			if !ValidEmail(email) {
				lim.Fail(acctKey)
				lim.Fail(ipKey)
				c.Session.SendError("Bad email address.")
				return
			}
			pass1, ok := c.PromptSecure("Enter a good password (8-72 characters):")
			if !ok {
				return
			}
			if !ValidPassword(pass1) {
				lim.Fail(acctKey)
				lim.Fail(ipKey)
				c.Session.SendError("Password must be 8 to 72 characters long.")
				return
			}
			pass2, ok := c.PromptSecure("Re-enter your password:")
			if !ok {
				return
			}
			if pass1 != pass2 {
				lim.Fail(acctKey)
				lim.Fail(ipKey)
				c.Session.SendError("Failed! Passwords did not match.")
				return
			}
			if err := c.Store.Register(name, pass1, email); err != nil {
				lim.Fail(acctKey)
				lim.Fail(ipKey)
				c.Session.SendError(err.Error())
				return
			}
			lim.Success(acctKey)
			lim.Success(ipKey)
			c.Session.SendMessage("system", "User account created (don't forget your password!)")
		},
	})

	RegisterLobby("logout", Command{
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
	})
}
