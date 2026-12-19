package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Tests for task 092 (design/channel-ops §1–§2 as amended by the
// owner 19 Dec): founder-on-create (authenticated only), the durable
// room records (diskFormat v3), /op // /deop permissions (flat
// two-tier, founder self-deop guard), the config-assigned global
// admin's supersession, and login-name retention through /nick.
// Roles key to ACCOUNT logins — never display names, never session
// pointers.

// authedUser builds a session identity bound to an account login.
func authedUser(login string) *User {
	return &User{Name: login, auth: true, login: login}
}

// TestFounderOnAuthenticatedCreate: an authenticated creator becomes
// founder; guest creates stay roleless; joining an existing room
// never founds (no retro-found — not for later logins, not for
// guests who register after the fact).
func TestFounderOnAuthenticatedCreate(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// Alice (authed) creates alpha -> founder.
	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	ctxA := NewCtx(sA, srv.Hub, srv.Store)
	sA.setUser(authedUser("alice"))
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	if got := srv.Store.Founder("alpha"); got != "alice" {
		t.Fatalf("founder(alpha) = %q, want alice", got)
	}

	// A guest creates beta -> roleless.
	cB, sB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sB.Close(1000) }()
	ctxB := NewCtx(sB, srv.Hub, srv.Store)
	guestName := sB.Name()
	ctxB.Dispatch("/join beta", "")
	expectType(t, cB, MsgJoined)
	if got := srv.Store.Founder("beta"); got != "" {
		t.Fatalf("guest-created founder = %q, want empty", got)
	}

	// Alice joins the existing guest room -> no founder appears
	// (the founding moment was the guest's create).
	ctxA.Dispatch("/join beta", "")
	expectType(t, cA, MsgJoined)
	if got := srv.Store.Founder("beta"); got != "" {
		t.Fatalf("late authed joiner founded beta: %q", got)
	}

	// The guest registers AFTER the create -> still no retro-found.
	sB.setUser(authedUser("newbie"))
	ctxB.Dispatch("/join beta", "") // duplicate-join notice path
	expectType(t, cB, MsgInfo)
	if got := srv.Store.Founder("beta"); got != "" {
		t.Fatalf("register-after-create founded beta: %q", got)
	}
	_ = guestName
}

// TestOpDeopPermissions: founder grants to authenticated members
// only; ops cannot op (flat two-tier); founder cannot self-deop;
// refusals use the uniform copy at default alert severity.
func TestOpDeopPermissions(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cF, sF := dialOrphan(t, url, sessCh)
	defer func() { cF.Close(); sF.Close(1000) }()
	ctxF := NewCtx(sF, srv.Hub, srv.Store)
	sF.setUser(authedUser("alice"))
	ctxF.Dispatch("/join alpha", "")
	expectType(t, cF, MsgJoined)

	cO, sO := dialOrphan(t, url, sessCh)
	defer func() { cO.Close(); sO.Close(1000) }()
	ctxO := NewCtx(sO, srv.Hub, srv.Store)
	sO.setUser(authedUser("bob"))
	ctxO.Dispatch("/join alpha", "")
	expectType(t, cO, MsgJoined)

	cG, sG := dialOrphan(t, url, sessCh)
	defer func() { cG.Close(); sG.Close(1000) }()
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	guest := sG.Name()
	ctxG.Dispatch("/join alpha", "")
	expectType(t, cG, MsgJoined)

	// Founder ops an authenticated member.
	ctxF.Dispatch("/op bob", "alpha")
	if out := expectType(t, cF, MsgInfo); out.Data["Text"] != "bob is now an op." {
		t.Fatalf("/op feedback = %v", out.Data)
	}
	if !srv.Store.IsOp("alpha", "bob") {
		t.Fatal("bob not recorded as op")
	}
	// Idempotent: already an op.
	ctxF.Dispatch("/op bob", "alpha")
	if out := expectType(t, cF, MsgInfo); out.Data["Text"] != "bob is already an op." {
		t.Fatalf("dup /op = %v", out.Data)
	}

	// An op cannot op others (flat two-tier).
	ctxO.Dispatch("/op "+guest, "alpha")
	if out := expectType(t, cO, MsgError); out.Data["Text"] != "You need to be the room owner." {
		t.Fatalf("op-tries-op = %q", out.Data["Text"])
	}

	// Guests cannot hold roles.
	ctxF.Dispatch("/op "+guest, "alpha")
	if out := expectType(t, cF, MsgError); out.Data["Text"] != "Ops must be logged in." {
		t.Fatalf("/op guest = %q", out.Data["Text"])
	}

	// Unknown target.
	ctxF.Dispatch("/op nobody", "alpha")
	if out := expectType(t, cF, MsgError); out.Data["Text"] != "No such member." {
		t.Fatalf("/op nobody = %q", out.Data["Text"])
	}

	// Founder cannot deop themselves (self-lockout guard).
	ctxF.Dispatch("/deop alice", "alpha")
	if out := expectType(t, cF, MsgError); out.Data["Text"] != "The founder cannot be deopped." {
		t.Fatalf("self-deop = %q", out.Data["Text"])
	}
	if srv.Store.Founder("alpha") != "alice" {
		t.Fatal("self-deop cleared the founder")
	}

	// An op cannot deop (permission, not target, is refused first).
	ctxO.Dispatch("/deop bob", "alpha")
	if out := expectType(t, cO, MsgError); out.Data["Text"] != "You need to be the room owner." {
		t.Fatalf("op-tries-deop = %q", out.Data["Text"])
	}

	// Founder deops the op — by display name.
	ctxF.Dispatch("/deop bob", "alpha")
	if out := expectType(t, cF, MsgInfo); out.Data["Text"] != "bob is no longer an op." {
		t.Fatalf("/deop feedback = %v", out.Data)
	}
	if srv.Store.IsOp("alpha", "bob") {
		t.Fatal("bob still op after deop")
	}

	// Misses: absent non-op -> error; present non-op -> notice.
	ctxF.Dispatch("/deop ghost", "alpha")
	if out := expectType(t, cF, MsgError); out.Data["Text"] != "No op by that name." {
		t.Fatalf("deop ghost = %q", out.Data["Text"])
	}
	ctxF.Dispatch("/deop "+guest, "alpha")
	if out := expectType(t, cF, MsgInfo); out.Data["Text"] != guest+" is not an op." {
		t.Fatalf("deop guest = %v", out.Data)
	}
}

// TestGlobalAdminSupersede: the config-assigned operator acts in ANY
// room — including foreign rooms the session never joined — and holds
// the sole exception to founder immutability. Non-admins never act
// on a foreign tag (E1: ignored, not honored).
func TestGlobalAdminSupersede(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	// Alice founds home; bob is a plain member.
	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	ctxA := NewCtx(sA, srv.Hub, srv.Store)
	sA.setUser(authedUser("alice"))
	ctxA.Dispatch("/join home", "")
	expectType(t, cA, MsgJoined)

	cB, sB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sB.Close(1000) }()
	ctxB := NewCtx(sB, srv.Hub, srv.Store)
	sB.setUser(authedUser("bob"))
	ctxB.Dispatch("/join home", "")
	expectType(t, cB, MsgJoined)

	// The operator: authed as root, config set, NEVER joins home.
	cG, sG := dialOrphan(t, url, sessCh)
	defer func() { cG.Close(); sG.Close(1000) }()
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	sG.setUser(authedUser("root"))
	ctxG.GlobalAdmins = map[string]bool{"root": true}

	// Foreign room: the tag alone targets it for a global admin.
	ctxG.Dispatch("/op bob", "home")
	if out := expectType(t, cG, MsgInfo); out.Data["Text"] != "bob is now an op." {
		t.Fatalf("GA foreign /op = %v", out.Data)
	}
	if !srv.Store.IsOp("home", "bob") {
		t.Fatal("GA /op not recorded in the foreign room")
	}

	// GA deops the founder (present member) — the supersession
	// exception clears the durable founder record.
	ctxG.Dispatch("/deop alice", "home")
	if out := expectType(t, cG, MsgInfo); out.Data["Text"] != "alice is no longer the founder." {
		t.Fatalf("GA founder deop = %v", out.Data)
	}
	if srv.Store.Founder("home") != "" {
		t.Fatal("founder record survived GA supersession")
	}

	// Founderless: even the ex-founder (not GA) can no longer op —
	// only the global admin shapes a founderless room.
	ctxA.Dispatch("/op alice", "home")
	if out := expectType(t, cA, MsgError); out.Data["Text"] != "You need to be the room owner." {
		t.Fatalf("ex-founder /op = %q", out.Data["Text"])
	}

	// A non-admin's foreign tag is ignored (E1) — bob targets a
	// room he is not in; resolution falls back to his sole room,
	// where he is an op (not founder) and hits the owner refusal.
	// The foreign room gains nothing.
	ctxB.Dispatch("/op alice", "elsewhere")
	if out := expectType(t, cB, MsgError); out.Data["Text"] != "You need to be the room owner." {
		t.Fatalf("non-admin foreign tag = %q", out.Data["Text"])
	}
	if len(srv.Store.OpList("elsewhere")) != 0 {
		t.Fatal("non-admin foreign tag created an op record")
	}
}

// TestNickRoleIntegrity: /nick changes the display only — the login
// name (and therefore the role) follows the ACCOUNT, never the
// display. A guest who takes the renamed display gains nothing.
func TestNickRoleIntegrity(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	ctxA := NewCtx(sA, srv.Hub, srv.Store)
	sA.setUser(authedUser("alice"))
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	if !ctxA.isFounder("alpha") {
		t.Fatal("alice should be founder before rename")
	}

	// Rename: display changes, login and role do not.
	ctxA.Dispatch("/nick ali", "alpha")
	expectType(t, cA, MsgStatus)
	if sA.Name() != "ali" || sA.LoginName() != "alice" {
		t.Fatalf("after /nick: name=%q login=%q", sA.Name(), sA.LoginName())
	}
	if !ctxA.isFounder("alpha") {
		t.Fatal("/nick shed the founder role")
	}
	if srv.Store.Founder("alpha") != "alice" {
		t.Fatalf("founder record changed: %q", srv.Store.Founder("alpha"))
	}

	// A guest who takes the freed display name gains NO role —
	// roles key to the login, and a guest has none.
	cG, sG := dialOrphan(t, url, sessCh)
	defer func() { cG.Close(); sG.Close(1000) }()
	ctxG := NewCtx(sG, srv.Hub, srv.Store)
	ctxG.Dispatch("/join alpha", "")
	expectType(t, cG, MsgJoined)
	ctxG.Dispatch("/nick ali", "")
	expectType(t, cG, MsgStatus)
	if sG.Name() != "ali" {
		t.Fatalf("guest rename failed: %q", sG.Name())
	}
	if ctxG.isFounder("alpha") || ctxG.isOp("alpha") {
		t.Fatal("guest assumed a role via display name")
	}
}

// TestRestartRestoreRoomRecords: founders, ops, topics, and bans all
// survive a store reopen (owner amendment 2 — nothing ops-related is
// wiped by restart).
func TestRestartRestoreRoomRecords(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")

	st1, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("open #1: %v", err)
	}
	st1.SetFounder("alpha", "alice")
	if !st1.AddOp("alpha", "bob") {
		t.Fatal("AddOp first call = false")
	}
	st1.SetTopic("alpha", "hello world")
	st1.SetBan("alpha", roomBan{Names: []string{"eve"}, IPs: []string{"10.0.0.9"}})

	// Simulated restart: fresh OpenUserStore over the same path.
	st2, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if st2.Founder("alpha") != "alice" {
		t.Fatalf("founder after restart = %q", st2.Founder("alpha"))
	}
	if !st2.IsOp("alpha", "bob") {
		t.Fatal("op lost across restart")
	}
	if st2.GetTopic("alpha") != "hello world" {
		t.Fatalf("topic after restart = %q", st2.GetTopic("alpha"))
	}
	b := st2.Ban("alpha")
	if len(b.Names) != 1 || b.Names[0] != "eve" ||
		len(b.IPs) != 1 || b.IPs[0] != "10.0.0.9" {
		t.Fatalf("bans after restart = %+v", b)
	}

	// The envelope on disk is v3.
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d diskFormat
	if err := json.Unmarshal(blob, &d); err != nil {
		t.Fatal(err)
	}
	if d.Version != 3 {
		t.Fatalf("persisted version = %d, want 3", d.Version)
	}
}

// TestV2DiskMigratesToV3: a v2 file (users + tokens, no rooms
// field) opens cleanly with EMPTY records — nothing re-founded, no
// state invented — and the next persist writes v3.
func TestV2DiskMigratesToV3(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	v2 := diskFormat{
		Version: 2,
		Users:   []userRecord{{Name: "alice"}},
	}
	blob, err := json.MarshalIndent(v2, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("open v2 file: %v", err)
	}
	if st.Founder("anything") != "" || st.GetTopic("anything") != "" {
		t.Fatal("v2 open invented records")
	}

	// The next persist upgrades the envelope to v3.
	if err := st.Persist(); err != nil {
		t.Fatal(err)
	}
	blob, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d diskFormat
	if err := json.Unmarshal(blob, &d); err != nil {
		t.Fatal(err)
	}
	if d.Version != 3 {
		t.Fatalf("persisted version = %d, want 3", d.Version)
	}

	st2, err := OpenUserStore(path)
	if err != nil {
		t.Fatalf("reopen v3: %v", err)
	}
	if !st2.HasAccount("alice") {
		t.Fatal("users lost across v2->v3")
	}
}

// TestDurableRecordsSurviveRoomEmpty: the empty-room GC removes
// membership only — founder and topic records outlive room death
// (owner-accepted accumulation) and a later rejoin finds them; the
// rejoin does NOT re-found over the durable record.
func TestDurableRecordsSurviveRoomEmpty(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, sA := dialOrphan(t, url, sessCh)
	defer func() { cA.Close(); sA.Close(1000) }()
	ctxA := NewCtx(sA, srv.Hub, srv.Store)
	sA.setUser(authedUser("alice"))
	ctxA.Dispatch("/join alpha", "")
	expectType(t, cA, MsgJoined)
	ctxA.Dispatch("/topic durable topic", "alpha")
	expectType(t, cA, MsgMessage)

	// The last member leaves: room GCs; records remain.
	ctxA.Dispatch("/part", "alpha")
	expectType(t, cA, MsgLeft)
	if srv.Hub.RoomCount("alpha") != 0 {
		t.Fatal("room should be empty/GC'd")
	}
	if srv.Store.Founder("alpha") != "alice" {
		t.Fatal("founder record lost to room GC")
	}
	if srv.Store.GetTopic("alpha") != "durable topic" {
		t.Fatal("topic record lost to room GC")
	}

	// Bob (not the founder) recreates the room by joining: the
	// durable founder is NOT overwritten (stale-op accepted).
	cB, sB := dialOrphan(t, url, sessCh)
	defer func() { cB.Close(); sB.Close(1000) }()
	ctxB := NewCtx(sB, srv.Hub, srv.Store)
	sB.setUser(authedUser("bob"))
	ctxB.Dispatch("/join alpha", "")
	expectType(t, cB, MsgJoined)
	if srv.Store.Founder("alpha") != "alice" {
		t.Fatalf("rejoin re-founded: %q", srv.Store.Founder("alpha"))
	}
	// The durable topic greets the rejoiner after the ack.
	out := expectType(t, cB, MsgMessage)
	if out.Data["Kind"] != "system" ||
		out.Data["Text"] != "Topic: durable topic" {
		t.Fatalf("rejoin topic greeting = %v", out.Data)
	}
}
