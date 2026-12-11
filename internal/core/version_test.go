/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

package core_test

import (
	"strings"
	"testing"

	"github.com/lee8oi/soshell/internal/core"
)

func TestVersionCommandInLobbyAndRoom(t *testing.T) {
	core.SetVersion("9.9.9-test")

	h := newHarness(t)

	// Lobby: /version works before joining any room.
	c := h.dial(t)
	c.send("/version")
	out := c.expect(core.MsgInfo)
	if out.Data["Version"] != "9.9.9-test" {
		t.Fatalf("lobby version = %v", out.Data)
	}

	// Room: /version also works while connected.
	c.send("/connect general")
	if out := c.expect(core.MsgJoined); out.Data["Room"] != "general" {
		t.Fatalf("joined = %v", out.Data)
	}
	c.send("/version")
	out = c.expect(core.MsgInfo)
	if out.Data["Version"] != "9.9.9-test" {
		t.Fatalf("in-room version = %v", out.Data)
	}
}

func TestSetVersionTrimsAndKeepsDefault(t *testing.T) {
	// Empty input must not clobber the version.
	core.SetVersion("  ")
	if core.Version == "" || strings.HasPrefix(core.Version, " ") {
		t.Fatalf("version clobbered: %q", core.Version)
	}
}
