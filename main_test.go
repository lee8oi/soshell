/* Tests for task 102: Cache-Control on static serving. The 16 Dec
 * stale-cache incident class (heuristic browser caching of client.html
 * / scripts.js leaving clients on a stale mix after deploys) closes
 * with "Cache-Control: no-cache" on the two static handlers; the /ws
 * route must never carry the header (no leak onto protocol responses).
 */
package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lee8oi/soshell/internal/core"
)

func TestStaticCacheControlHeaders(t *testing.T) {
	// The REAL mux (buildMux) — not a mirror of the handlers — so
	// the pins cover production wiring, /ws included.
	mux := buildMux("public", &core.Server{Hub: core.NewHub()})

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// Static assets and the index: no-cache (revalidate) present.
	for _, path := range []string{"/public/scripts.js", "/public/client.html", "/"} {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("GET %s: Cache-Control = %q, want no-cache", path, got)
		}
	}

	// Last-Modified survives — the 304 revalidation machinery the
	// no-cache rule relies on (no-cache revalidates; it does not
	// skip the validator).
	if got := get("/public/scripts.js").Header().Get("Last-Modified"); got == "" {
		t.Fatal("scripts.js lost Last-Modified — 304 revalidation broken")
	}

	// /ws carries NO Cache-Control (header-stay-on-static pin).
	if rec := get("/ws"); rec.Header().Get("Cache-Control") != "" {
		t.Fatalf("/ws leaked Cache-Control: %q", rec.Header().Get("Cache-Control"))
	}
}
