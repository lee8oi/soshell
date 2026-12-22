/* Tests for sweep B8 + C2 (task 113): directory listings disabled on
 * /public/, and the security header trio — CSP, X-Frame-Options DENY,
 * X-Content-Type-Options nosniff — on static assets and the index,
 * with /ws carrying none of them (102's no-leak precedent). The real
 * mux (buildMux) is under test, same as main_test.go's cache pins.
 */
package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lee8oi/soshell/internal/core"
)

func TestSecurityHeadersAndNoListing(t *testing.T) {
	mux := buildMux("public", &core.Server{Hub: core.NewHub()})

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// The trio is present on BOTH static assets and the index.
	for _, path := range []string{
		"/public/scripts.js", "/public/styles.css", "/public/client.html", "/",
	} {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'self'; script-src 'self'" {
			t.Fatalf("GET %s: CSP = %q, want the audited sweep policy", path, got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("GET %s: X-Frame-Options = %q, want DENY", path, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s: X-Content-Type-Options = %q, want nosniff", path, got)
		}
	}

	// Directory listing refused: /public/ is 404, no listing body.
	rec := get("/public/")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /public/: status %d, want 404 (listing disabled)", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "Index of") {
		t.Fatalf("directory listing leaked: %q", body)
	}

	// Subpath asset serving survives the no-list gate (the client
	// loads /public/scripts.js) — pinned by the 200 loop above, and
	// the asset body is the real file, not a refusal page.
	if body := get("/public/scripts.js").Body.String(); !strings.Contains(body, "WebSocket") {
		t.Fatal("scripts.js body missing — subpath serving broken by the no-list gate")
	}

	// /ws carries none of the trio AS A SET (102 precedent: no
	// header leaks onto protocol responses). CSP and X-Frame-Options
	// are the discriminating pins — setSecurityHeaders stamps all
	// three atomically, so both absent proves buildMux never touched
	// this route. X-Content-Type-Options IS present here, but it is
	// net/http's own http.Error stamp on the handshake-rejection
	// path (ws.go's bad-handshake responses — stdlib behavior that
	// predates this task, harmless on a 400), not a buildMux leak;
	// a successful 101 upgrade carries none of the three.
	rec = get("/ws")
	for _, h := range []string{"Content-Security-Policy", "X-Frame-Options"} {
		if got := rec.Header().Get(h); got != "" {
			t.Fatalf("/ws leaked %s: %q", h, got)
		}
	}
}
