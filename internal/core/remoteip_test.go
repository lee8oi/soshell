/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

package core

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRemoteIPProxyTrust(t *testing.T) {
	newReq := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/ws", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}

	// Without trust: XFF ignored, socket address used.
	if got := remoteIP(newReq("203.0.113.5:4444", "1.2.3.4, 5.6.7.8"), false); got != "203.0.113.5" {
		t.Fatalf("untrusted XFF: got %q", got)
	}

	// With trust: rightmost XFF entry wins over the socket address.
	if got := remoteIP(newReq("127.0.0.1:5555", "198.51.100.7, 203.0.113.99"), true); got != "203.0.113.99" {
		t.Fatalf("trusted XFF rightmost: got %q", got)
	}

	// Single-entry chain.
	if got := remoteIP(newReq("127.0.0.1:5555", "198.51.100.7"), true); got != "198.51.100.7" {
		t.Fatalf("single XFF: got %q", got)
	}

	// Trusted but no XFF header: fall back to socket.
	if got := remoteIP(newReq("192.168.1.9:1234", ""), true); got != "192.168.1.9" {
		t.Fatalf("no XFF: got %q", got)
	}
}
