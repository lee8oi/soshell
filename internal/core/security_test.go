/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

package core

import (
	"testing"
	"time"
)

func TestLimiterBlocksAfterMaxFails(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(3, 30*time.Second, time.Minute)
	l.now = func() time.Time { return now }

	key := "acct:alice"
	for i := 0; i < 3; i++ {
		if !l.Allow(key) {
			t.Fatalf("blocked prematurely on attempt %d", i+1)
		}
		l.Fail(key)
	}
	if l.Allow(key) {
		t.Fatal("expected block after 3rd failure")
	}

	// Escalation: after the first block expires, three more failures
	// double the next block.
	now = now.Add(31 * time.Second)
	if !l.Allow(key) {
		t.Fatal("block should have expired")
	}
	for i := 0; i < 3; i++ {
		l.Fail(key)
	}
	now = now.Add(31 * time.Second)
	if l.Allow(key) {
		t.Fatal("expected escalated block (60s) still active at +31s")
	}
	now = now.Add(30 * time.Second)
	if !l.Allow(key) {
		t.Fatal("escalated block should have expired at +61s")
	}

	// Success clears history.
	l.Fail(key)
	l.Success(key)
	now = now.Add(time.Hour)
	if !l.Allow(key) {
		t.Fatal("success should have cleared the entry")
	}
}

func TestLimiterKeysAreIndependent(t *testing.T) {
	l := NewLimiter(2, time.Second, time.Second)
	for i := 0; i < 2; i++ {
		l.Fail("acct:alice")
	}
	if l.Allow("acct:alice") {
		t.Fatal("alice should be blocked")
	}
	if !l.Allow("acct:bob") {
		t.Fatal("bob must not be affected by alice's failures")
	}
	if !l.Allow("ip:1.2.3.4") {
		t.Fatal("distinct key space must not collide")
	}
}

func TestPasswordPolicy(t *testing.T) {
	cases := []struct {
		pass string
		want bool
	}{
		{"short", false},                  // 5 chars
		{"seven777", true},                // exactly 8
		{"a-reasonable-password-1", true}, // normal
		{string(make([]byte, 73)), false}, // over bcrypt's 72-byte limit
		{"12345678", true},                // weak-but-legal: length only
	}
	for _, tc := range cases {
		if got := ValidPassword(tc.pass); got != tc.want {
			t.Errorf("ValidPassword(%q-len %d) = %v, want %v", tc.pass[:min(12, len(tc.pass))], len(tc.pass), got, tc.want)
		}
	}
}

func TestRegisterRejectsWeakPassword(t *testing.T) {
	st, err := OpenUserStore(t.TempDir() + "/users.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Register("carol", "short", "c@example.com"); err != ErrWeakPassword {
		t.Fatalf("weak password accepted: %v", err)
	}
	if err := st.Register("carol", "long-enough-pass", "c@example.com"); err != nil {
		t.Fatalf("valid password rejected: %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
