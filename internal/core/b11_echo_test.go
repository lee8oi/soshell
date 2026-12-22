/* Sweep B11's echo half (task 114): the unrecognized-command refusal
 * reflects args[0] — attacker-controlled — so the echo is capped at
 * 32 runes (rune-safe). Short names keep their exact historical copy
 * (the existing "Command not found: connect/part/disconnect" pins in
 * multiroom_test.go stay green).
 */
package core

import (
	"strings"
	"testing"
)

func TestCommandNotFoundEchoCapped(t *testing.T) {
	srv, url, sessCh := orphanServer(t, func(sess *Session, store *UserStore) {})
	c, sess := dialOrphan(t, url, sessCh)
	defer func() { c.Close(); sess.Close(1000) }()
	ctx := NewCtx(sess, srv.Hub, srv.Store)

	// Over-long ASCII name: first 32 runes + "...".
	long := strings.Repeat("z", 100)
	ctx.Dispatch("/"+long, "")
	out := expectType(t, c, MsgError)
	want := "Command not found: " + strings.Repeat("z", 32) + "..."
	if out.Data["Text"] != want {
		t.Fatalf("capped echo = %q, want %q", out.Data["Text"], want)
	}

	// Rune safety: byte-slicing at 32 would split a multibyte rune
	// (and poison the JSON) — 40 two-byte runes must cut cleanly at
	// 32 runes.
	mb := strings.Repeat("é", 40)
	ctx.Dispatch("/"+mb, "")
	out = expectType(t, c, MsgError)
	want = "Command not found: " + strings.Repeat("é", 32) + "..."
	if out.Data["Text"] != want {
		t.Fatalf("multibyte capped echo = %q, want %q", out.Data["Text"], want)
	}

	// Short names unchanged — full echo, byte-identical copy.
	ctx.Dispatch("/nope", "")
	out = expectType(t, c, MsgError)
	if out.Data["Text"] != "Command not found: nope" {
		t.Fatalf("short echo = %q", out.Data["Text"])
	}
}
