package core

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// Tests for task 094 (design/channel-ops §4–§6 as amended by the
// owner 19 Dec): /kick through the existing left machinery, /ban
// with durable account+IP records (rename evasion closed by the IP
// path), the join-path ban refusal at alert default, the bare
// any-member banlist view, the permission refusals, and the optional
// left Reason key (present on removals, absent on voluntary parts —
// non-target traffic byte-identical).

// dialFresh dials one session and wires identity (login "" = leave
// the dialed guest) plus remote IP — WITHOUT joining any room.
func dialFresh(t *testing.T, url string, sessCh <-chan *Session,
	srv *Server, login, ip string) (*ws.Conn, *Session, *Ctx) {
	t.Helper()
	conn, sess := dialOrphan(t, url, sessCh)
	if login != "" {
		sess.setUser(authedUser(login))
	}
	if ip != "" {
		sess.remoteIP = ip
	}
	return conn, sess, NewCtx(sess, srv.Hub, srv.Store)
}

// dialJoin dialsFresh then joins room, consuming the ack.
func dialJoin(t *testing.T, url string, sessCh <-chan *Session,
	srv *Server, room, login, ip string) (*ws.Conn, *Session, *Ctx) {
	t.Helper()
	conn, sess, ctx := dialFresh(t, url, sessCh, srv, login, ip)
	ctx.Dispatch("/join "+room, "")
	expectType(t, conn, MsgJoined)
	return conn, sess, ctx
}

// TestKickRemovesViaLeftMachinery: the target gets left+Reason and a
// polite Status line and NO error frame; co-members (and the actor)
// get userleave + the room's system event line; no left ever reaches
// a non-target.
func TestKickRemovesViaLeftMachinery(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, sB, _ := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	cC, _, _ := dialJoin(t, url, sessCh, srv, "alpha", "", "10.0.0.3")
	defer cC.Close()
	bobDisplay := sB.Name()

	ctxA.Dispatch("/kick "+bobDisplay, "alpha")

	// Target: left carries the Reason key; then the polite system
	// line (Status — no Room tag); then NOTHING else (no error
	// frame, no room events — flag-(b) prospective).
	out := expectType(t, cB, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "kicked by alice" {
		t.Fatalf("kick left data = %v", out.Data)
	}
	out = expectType(t, cB, MsgMessage)
	if out.Data["Kind"] != "system" ||
		out.Data["Text"] != "You were removed from alpha by alice." {
		t.Fatalf("polite line = %v", out.Data)
	}
	if _, hasRoom := out.Data["Room"]; hasRoom {
		t.Fatalf("polite line must be Status-bound (no Room): %v", out.Data)
	}
	expectSilence(t, cB, 200*time.Millisecond)

	// Actor: userleave then the room's system event line.
	out = expectType(t, cA, MsgUserLeave)
	if out.Data["Room"] != "alpha" || out.Data["User"] != bobDisplay {
		t.Fatalf("actor userleave = %v", out.Data)
	}
	out = expectType(t, cA, MsgMessage)
	if out.Data["Kind"] != "system" || out.Data["Room"] != "alpha" ||
		out.Data["Text"] != bobDisplay+" was removed by alice." {
		t.Fatalf("actor event line = %v", out.Data)
	}
	expectSilence(t, cA, 200*time.Millisecond)

	// Observer: same two frames as the actor — and NEVER a left.
	out = expectType(t, cC, MsgUserLeave)
	if out.Data["User"] != bobDisplay {
		t.Fatalf("observer userleave = %v", out.Data)
	}
	out = expectType(t, cC, MsgMessage)
	if out.Data["Text"] != bobDisplay+" was removed by alice." {
		t.Fatalf("observer event line = %v", out.Data)
	}
	expectSilence(t, cC, 200*time.Millisecond)

	if got := srv.Hub.RoomCount("alpha"); got != 2 {
		t.Fatalf("room count after kick = %d, want 2", got)
	}
}

// TestVoluntaryLeftByteIdentical: a self /part's left frame carries
// exactly {Room} — no Reason key, byte-identical to pre-094.
func TestVoluntaryLeftByteIdentical(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()

	ctxA.Dispatch("/part", "alpha")
	out := expectType(t, cA, MsgLeft)
	if !reflect.DeepEqual(out.Data, map[string]string{"Room": "alpha"}) {
		t.Fatalf("voluntary left data = %#v, want exactly {Room: alpha}", out.Data)
	}
}

// TestBanDeniesRenamedEvader: banning records the account name AND
// the target's IP; after ejection, a fresh guest session on the SAME
// IP (rename evasion) is refused at join — alert default, Sev
// absent — as is a fresh session presenting the banned login from a
// DIFFERENT IP (name path), and the ejected target's own rejoin.
func TestBanDeniesRenamedEvader(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, sB, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.9.8.7")
	defer cB.Close()
	bobDisplay := sB.Name()

	ctxA.Dispatch("/ban "+bobDisplay, "alpha")

	// Target: left with the ban Reason + the polite Status line.
	out := expectType(t, cB, MsgLeft)
	if out.Data["Room"] != "alpha" || out.Data["Reason"] != "banned by alice" {
		t.Fatalf("ban left data = %v", out.Data)
	}
	out = expectType(t, cB, MsgMessage)
	if out.Data["Text"] != "You were removed from alpha by alice." {
		t.Fatalf("polite line = %v", out.Data)
	}
	expectSilence(t, cB, 200*time.Millisecond)

	// The durable record holds BOTH identities.
	b := srv.Store.Ban("alpha")
	if !containsFold(b.Names, "bob") {
		t.Fatalf("ban names = %v, want bob", b.Names)
	}
	if !containsFold(b.IPs, "10.9.8.7") {
		t.Fatalf("ban ips = %v, want 10.9.8.7", b.IPs)
	}

	// Evader: fresh guest, DIFFERENT display, SAME IP — the rename
	// hole the IP path closes.
	cE, _, ctxE := dialFresh(t, url, sessCh, srv, "", "10.9.8.7")
	defer cE.Close()
	ctxE.Dispatch("/join alpha", "")
	out = expectType(t, cE, MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("IP-path refusal = %v", out.Data)
	}
	if _, has := out.Data["Sev"]; has {
		t.Fatalf("ban-at-join must be alert default (Sev absent): %v", out.Data)
	}

	// Name path: the banned login from a DIFFERENT IP.
	cN, _, ctxN := dialFresh(t, url, sessCh, srv, "bob", "10.0.0.99")
	defer cN.Close()
	ctxN.Dispatch("/join alpha", "")
	out = expectType(t, cN, MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("name-path refusal = %v", out.Data)
	}

	// The ejected target's own session rejoin (both paths match).
	ctxB.Dispatch("/join alpha", "")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "You are banned from alpha." {
		t.Fatalf("ejected rejoin = %v", out.Data)
	}
}

// TestBanViewAnyMemberAndPermissions: bare /ban is an any-member
// view ("No bans." / "Banned: ...") — guests included; /kick and
// /ban from a non-op share the op-or-better refusal copy.
func TestBanViewAnyMemberAndPermissions(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, sB, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "")
	defer cB.Close()
	cG, _, ctxG := dialJoin(t, url, sessCh, srv, "alpha", "", "10.0.0.3")
	defer cG.Close()
	bobDisplay := sB.Name()

	// Empty views: guest AND non-op member — any-member transparency.
	ctxG.Dispatch("/ban", "alpha")
	out := expectType(t, cG, MsgInfo)
	if out.Data["Text"] != "No bans." {
		t.Fatalf("empty view = %v", out.Data)
	}
	ctxB.Dispatch("/ban", "alpha")
	out = expectType(t, cB, MsgInfo)
	if out.Data["Text"] != "No bans." {
		t.Fatalf("member empty view = %v", out.Data)
	}

	// Non-op refusals: same vocabulary as 093's gate.
	ctxB.Dispatch("/ban "+bobDisplay, "alpha")
	out = expectType(t, cB, MsgError)
	if out.Data["Text"] != "You need op status in this room." {
		t.Fatalf("non-op /ban = %q", out.Data["Text"])
	}
	ctxG.Dispatch("/kick alice", "alpha")
	out = expectType(t, cG, MsgError)
	if out.Data["Text"] != "You need op status in this room." {
		t.Fatalf("guest /kick = %q", out.Data["Text"])
	}

	// Founder bans bob (no IP captured on this harness session ->
	// name-only record).
	ctxA.Dispatch("/ban "+bobDisplay, "alpha")
	expectType(t, cA, MsgUserLeave)
	expectType(t, cA, MsgMessage)

	// Populated view: the guest (bob is ejected by his own ban —
	// the surviving any-member reader) sees the record.
	ctxG.Dispatch("/ban", "alpha")
	out = expectType(t, cG, MsgInfo)
	if out.Data["Text"] != "Banned: bob" {
		t.Fatalf("guest view = %q", out.Data["Text"])
	}

	// Unknown target: nothing to record (no account, no member).
	ctxA.Dispatch("/ban nobody", "alpha")
	out = expectType(t, cA, MsgError)
	if out.Data["Text"] != "No such member." {
		t.Fatalf("ban nobody = %q", out.Data["Text"])
	}
}

// TestBanListViewMasksIPsForNonOps (audit F4, owner ruling 20 Dec:
// MASK): the any-member view shows account names verbatim but IP
// bans as the count form "IP-banned (n)" — full addresses never
// reach non-op members. Op-or-better (op + founder) view line shape
// is unchanged; the empty room still reads "No bans."; the record
// side (isBanned, /ban mutation) is untouched by view shaping.
func TestBanListViewMasksIPsForNonOps(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})

	cA, _, ctxA := dialJoin(t, url, sessCh, srv, "alpha", "alice", "10.0.0.1")
	defer cA.Close()
	cB, _, ctxB := dialJoin(t, url, sessCh, srv, "alpha", "bob", "10.0.0.2")
	defer cB.Close()
	cC, _, ctxC := dialJoin(t, url, sessCh, srv, "alpha", "carol", "10.0.0.3")
	defer cC.Close()
	cG, _, ctxG := dialJoin(t, url, sessCh, srv, "alpha", "", "10.0.0.4")
	defer cG.Close()
	if !srv.Store.AddOp("alpha", "bob") {
		t.Fatal("AddOp(bob) = false")
	}

	// One account ban + two IP bans (recording is 094/098's
	// coverage — this task is view shaping only).
	srv.Store.AddBanEntry("alpha", "eve", "")
	srv.Store.AddBanEntry("alpha", "", "10.9.8.7")
	srv.Store.AddBanEntry("alpha", "", "10.9.8.8")

	const masked = "Banned: eve, IP-banned (2)"
	const full = "Banned: eve, 10.9.8.7, 10.9.8.8"
	banView := func(ctx *Ctx, c *ws.Conn, room string) string {
		t.Helper()
		ctx.Dispatch("/ban", room)
		return expectType(t, c, MsgInfo).Data["Text"]
	}

	// Non-op callers — guest AND plain authed member: names
	// verbatim, IPs as count only, no address on the wire.
	got := banView(ctxG, cG, "alpha")
	if got != masked {
		t.Fatalf("guest view = %q, want %q", got, masked)
	}
	if strings.Contains(got, "10.9") {
		t.Fatalf("guest view leaked an IP: %q", got)
	}
	if got := banView(ctxC, cC, "alpha"); got != masked {
		t.Fatalf("non-op member view = %q, want %q", got, masked)
	}

	// Op and founder: full detail, line shape unchanged.
	if got := banView(ctxB, cB, "alpha"); got != full {
		t.Fatalf("op view = %q, want %q", got, full)
	}
	if got := banView(ctxA, cA, "alpha"); got != full {
		t.Fatalf("founder view = %q, want %q", got, full)
	}

	// Empty room: unchanged "No bans." for any member.
	cE, _, ctxE := dialJoin(t, url, sessCh, srv, "gamma", "", "10.0.0.5")
	defer cE.Close()
	if got := banView(ctxE, cE, "gamma"); got != "No bans." {
		t.Fatalf("empty view = %q, want %q", got, "No bans.")
	}
}
