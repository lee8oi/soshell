/* Sweep B3 (task 110) wire pins: /register failures trip the shared
 * LoginLimiter (test-owned instance — never the package default other
 * wire tests draw from), a blocked attempt is refused as the FIRST
 * frame with no prompt, the shared ip: key blocks /login too (the
 * recorded same-instance reading), and validation refusals count as
 * failures (the recorded Fail policy). The happy path stays covered
 * by TestRegisterLoginPersistFlow.
 */
package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lee8oi/soshell/internal/core"
)

// newRegisterThrottleHarness builds a harness with a test-owned
// LoginLimiter (maxFails 2, hour-long blocks so nothing expires mid-
// test). Set BEFORE dialing: ServeWS reads the limiter per connection.
func newRegisterThrottleHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.srv.LoginLimiter = core.NewLimiter(2, time.Hour, time.Hour)
	return h
}

// expectFirstRefusal reads exactly ONE frame and requires it to be
// the limiter refusal — a prompt sneaking in before it (the gate
// slipping below the first prompt step) must fail, not be skipped.
func expectFirstRefusal(t *testing.T, c *tclient) {
	t.Helper()
	out := c.recv()
	if out.Type != core.MsgError || out.Data["Text"] != "Too many failed attempts. Try again later." {
		t.Fatalf("first frame = %s %v, want the limiter refusal", out.Type, out.Data)
	}
}

// registerDup drives /register for an existing account: three prompt
// rounds, then the duplicate-name error (each such attempt runs a
// full bcrypt before the store's uniqueness check, then counts as a
// Fail on both keys).
func registerDup(c *tclient, name string) {
	c.t.Helper()
	c.send("/register " + name)
	c.replyToPrompt(name + "@example.com")
	c.replyToPrompt("hunter2-pass")
	c.replyToPrompt("hunter2-pass")
	if out := c.expectStrict(core.MsgError); !strings.Contains(out.Data["Text"], "already exists") {
		c.t.Fatalf("duplicate error = %v", out.Data)
	}
}

// TestRegisterThrottleTripsAndSharesLoginLimiter: two duplicate-name
// failures trip the test limiter (maxFails 2); the next /register is
// refused as the first frame with no prompt, and /login from the same
// harness is refused too — the shared ip: key reading recorded in
// task 110's OUTCOME.
func TestRegisterThrottleTripsAndSharesLoginLimiter(t *testing.T) {
	h := newRegisterThrottleHarness(t)
	c := h.dial(t)
	c.firstResume()

	// Successes first: both clear history (Success on create) and
	// must leave the keys unblocked for the attempts after them.
	registerOnly(c, "alice")
	registerOnly(c, "bob")

	registerDup(c, "alice") // acct:alice=1, ip=1
	registerDup(c, "alice") // acct:alice=2 -> blocked, ip=2 -> blocked

	// Blocked attempt: the refusal is the FIRST frame — no prompt.
	c.send("/register carol")
	expectFirstRefusal(t, c)

	// Shared instance + shared ip: key — /login is refused at entry
	// as well (no prompt; the account need not even be checked).
	c.send("/login bob")
	expectFirstRefusal(t, c)
}

// TestRegisterThrottleCountsValidationRefusals: a bad email never
// reaches bcrypt, but the attempt still counts (task 110's recorded
// Fail policy — every completed failure counts, cancellations do
// not), so two refusals trip the gate before any third prompt.
func TestRegisterThrottleCountsValidationRefusals(t *testing.T) {
	h := newRegisterThrottleHarness(t)
	c := h.dial(t)
	c.firstResume()

	for i := 0; i < 2; i++ {
		c.send("/register dave")
		c.replyToPrompt("not-an-email")
		if out := c.expectStrict(core.MsgError); out.Data["Text"] != "Bad email address." {
			t.Fatalf("bad-email error (attempt %d) = %v", i+1, out.Data)
		}
	}

	c.send("/register dave")
	expectFirstRefusal(t, c)
}
