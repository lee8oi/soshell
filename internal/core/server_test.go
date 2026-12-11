/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

/*
 * Integration tests for the soshell server: real websocket sessions
 * over a real listener, exercising the full stack — handshake,
 * registration/login (bcrypt, store persistence), rooms, broadcast,
 * and the interactive prompt protocol.
 */
package core_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/core"
	"github.com/lee8oi/soshell/internal/ws"
)

// harness runs a Server against an httptest listener with its own
// temp data dir.
type harness struct {
	srv *core.Server
	ts  *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	store, err := core.OpenUserStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	srv := &core.Server{
		Hub:   core.NewHub(),
		Store: store,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeWS(w, r)
	}))
	t.Cleanup(ts.Close)
	return &harness{srv: srv, ts: ts}
}

// tclient is a connected test session.
type tclient struct {
	t  *testing.T
	ws *ws.Conn
}

func (h *harness) dial(t *testing.T) *tclient {
	url := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/ws"
	conn, err := ws.ClientDial(url, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &tclient{t: t, ws: conn}
}

// send writes one chat line (legacy bare-text protocol).
func (c *tclient) send(line string) {
	c.t.Helper()
	if err := ws.ClientSendMessage(c.ws, line); err != nil {
		c.t.Fatalf("send %q: %v", line, err)
	}
}

// recv reads the next outbound message.
func (c *tclient) recv() core.Outbound {
	c.t.Helper()
	c.ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := c.ws.ReadMessage()
	if err != nil {
		c.t.Fatalf("recv: %v", err)
	}
	var out core.Outbound
	if err := json.Unmarshal(data, &out); err != nil {
		c.t.Fatalf("recv decode %q: %v", data, err)
	}
	return out
}

// expect receives messages until one of type want arrives.
func (c *tclient) expect(want string) core.Outbound {
	c.t.Helper()
	for i := 0; i < 32; i++ {
		out := c.recv()
		if out.Type == want {
			return out
		}
	}
	c.t.Fatalf("did not receive %s within 32 messages", want)
	return core.Outbound{}
}

// replyToPrompt waits for a prompt then answers it.
func (c *tclient) replyToPrompt(answer string) {
	c.t.Helper()
	c.expect(core.MsgPrompt)
	c.send(answer)
}

func TestRegisterLoginPersistFlow(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)

	// Register interactively.
	c.send("/register alice")
	c.replyToPrompt("alice@example.com")
	c.replyToPrompt("hunter2-pass")
	c.replyToPrompt("hunter2-pass")
	out := c.expect(core.MsgMessage)
	if !strings.Contains(out.Data["Text"], "account created") {
		t.Fatalf("registration confirmation = %v", out.Data)
	}

	// Login with the new account.
	c.send("/login alice")
	c.replyToPrompt("hunter2-pass")
	if out := c.expect(core.MsgMessage); !strings.Contains(out.Data["Text"], "Welcome back") {
		t.Fatalf("welcome = %v", out.Data)
	}

	// Logout, then a wrong password is rejected uniformly.
	c.send("/logout")
	if out := c.expect(core.MsgMessage); !strings.Contains(out.Data["Text"], "logged out") {
		t.Fatalf("logout = %v", out.Data)
	}
	c.send("/login alice")
	c.replyToPrompt("wrongpass")
	if out := c.expect(core.MsgError); !strings.Contains(out.Data["Text"], "Login failed") {
		t.Fatalf("failed login = %v", out.Data)
	}
}

func TestRoomChatBroadcast(t *testing.T) {
	h := newHarness(t)
	a := h.dial(t)
	b := h.dial(t)

	a.send("/connect general")
	if out := a.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}
	b.send("/connect general")
	if out := b.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}

	// b sees the announcement from a's join, then chat flows.
	a.send("hello world")

	// Sender echo: a receives its own line, prefixed with its name.
	var echo core.Outbound
	for i := 0; i < 8; i++ {
		echo = a.expect(core.MsgMessage)
		if echo.Data["From"] != "" {
			break
		}
	}
	if echo.Data["Text"] != "hello world" || echo.Data["From"] == "" {
		t.Fatalf("sender echo = %v", echo.Data)
	}

	// b receives the same chat line (after join announcements).
	got := ""
	for i := 0; i < 16; i++ {
		out := b.expect(core.MsgMessage)
		if out.Data["From"] != "" && out.Data["Text"] == "hello world" {
			got = out.Data["From"]
			break
		}
	}
	if got != echo.Data["From"] {
		t.Fatalf("b saw sender %q, want %q", got, echo.Data["From"])
	}

	// who lists both guests.
	b.send("/who")
	found := false
	for i := 0; i < 8; i++ {
		out := b.expect(core.MsgInfo)
		if _, ok := out.Data["In room"]; ok {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no /who output")
	}
}

func TestStorePersistsToFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")

	// Register via one server instance.
	store1, err := core.OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.Register("bob", "pw123456", "bob@example.com"); err != nil {
		t.Fatal(err)
	}

	// A fresh store over the same file must find bob.
	store2, err := core.OpenUserStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store2.Login("bob", "pw123456"); err != nil {
		t.Fatalf("login after reopen: %v", err)
	}
	if _, err := store2.Login("BOB", "pw123456"); err != nil {
		t.Fatalf("case-insensitive login: %v", err)
	}
}

func TestSplitArgsQuoting(t *testing.T) {
	got := core.SplitArgs(`/register "big boy"`)
	if len(got) != 2 || got[0] != "/register" || got[1] != "big boy" {
		t.Fatalf("SplitArgs = %#v", got)
	}
}
