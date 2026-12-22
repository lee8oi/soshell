/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

// Command soshell is a web-based chat console served as a leeforest
// gateway child app: it listens on plain HTTP at 127.0.0.1:<port>,
// with TLS, subdomain routing, and process supervision handled by
// the gateway.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lee8oi/soshell/internal/core"
)

//go:embed VERSION
var versionFile string

func main() {
	var (
		addr        = flag.String("addr", "127.0.0.1:8082", "listen address (host:port)")
		publicDir   = flag.String("public", "public", "static web directory")
		dataDir     = flag.String("data", "data", "data directory (user store)")
		origin      = flag.String("origin", "", `allowed websocket origin, e.g. "https://soshell.leeforest.dev" (empty = any, local dev only)`)
		trustProxy  = flag.Bool("trust-proxy", false, "trust X-Forwarded-For (enable only behind the leeforest gateway)")
		shutdownDur = flag.Duration("shutdown-grace", 4*time.Second, "graceful shutdown budget (gateway SIGKILLs at 5s)")
		admins      = flag.String("admin", "", "comma-separated global admin account names (server-config act; never chat-mutable)")
	)
	flag.Parse()

	// Global admin set (task 092): lowercase to match the store's
	// canonical account names; empty = no operators.
	var globalAdmins map[string]bool
	if *admins != "" {
		globalAdmins = map[string]bool{}
		for _, a := range strings.Split(*admins, ",") {
			if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
				globalAdmins[a] = true
			}
		}
	}

	core.SetVersion(versionFile)
	log.SetPrefix("soshell v" + core.Version + ": ")

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	store, err := core.OpenUserStore(filepath.Join(*dataDir, "users.json"))
	if err != nil {
		log.Fatalf("user store: %v", err)
	}

	srvCore := &core.Server{
		Hub:          core.NewHub(),
		Store:        store,
		AllowOrigin:  *origin,
		TrustProxy:   *trustProxy,
		GlobalAdmins: globalAdmins,
	}

	mux := buildMux(*publicDir, srvCore)

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("listening on http://%s (static dir %s)", ln.Addr(), *publicDir)

	// Child-app lifecycle: the gateway stops us with SIGTERM, allowing
	// at most 5s before SIGKILL. Drain inside that budget: close frames
	// to live websocket sessions first (http.Server.Shutdown does not
	// touch hijacked connections — incident G7), then stop accepting
	// and drain the HTTP surface.
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	s := <-sig
	log.Printf("caught %s, draining", s)

	ctx, cancel := context.WithTimeout(context.Background(), *shutdownDur)
	defer cancel()
	if err := srvCore.Drain(ctx, httpSrv); err != nil {
		log.Printf("shutdown: %v (forced)", err)
	}
	log.Print("bye")
}

// buildMux assembles the HTTP routes: the WS upgrade, the static
// assets, and the index page.
//
// Cache-Control (task 102): static responses carry
// "Cache-Control: no-cache" — revalidate on every load. Go's
// FileServer/ServeFile already emit Last-Modified, so an unchanged
// file costs a cheap 304; heuristic caching (the 16 Dec stale-mix
// incident class: old cached client.html loading a new scripts.js)
// is eliminated. Set unconditionally on everything under /public/
// and the index — no per-asset list to maintain. no-cache (revalidate)
// over no-store: navigation stays cheap. The /ws route is untouched —
// no header leaks onto protocol responses.
//
// Security headers (sweep B8 + C2, task 113): the static surface
// carries CSP + X-Frame-Options + X-Content-Type-Options via
// setSecurityHeaders; /ws carries none of them (same 102 rule — a
// header on a protocol response is a leak). Directory listings are
// refused outright (see the /public/ handler).
func buildMux(publicDir string, srvCore *core.Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /ws", http.HandlerFunc(srvCore.ServeWS))
	mux.HandleFunc("GET /public/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		setSecurityHeaders(w)
		// No directory listings (sweep B8): http.FileServer renders
		// an "Index of" page for any path ending in "/" (and 301s a
		// bare directory name into one). Files never end in "/", so
		// subpath asset serving (the client loads
		// /public/scripts.js) passes straight through — no
		// hand-rolled file server, just the request refused at the
		// edge with http.NotFound (no existence confirmation beyond
		// what the slash itself implies).
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		http.StripPrefix("/public/", http.FileServer(http.Dir(publicDir))).ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /{$}", serveIndex(&publicDir))
	return mux
}

// securityHeadersCSP is the Content-Security-Policy on the static
// surface (sweep C2). AUDITED against the live client (public/):
// client.html loads only same-origin /public/styles.css and
// /public/scripts.js — no inline <script>/<style>, no event-handler
// attributes, no style="" attributes; scripts.js uses no eval/new
// Function/innerHTML/insertAdjacentHTML/setAttribute("style") and no
// data: URIs or external origins (el.style.x = ... CSSOM writes are
// a CSP carve-out, not a violation); styles.css has no @import or
// url(); the WebSocket derives from location.host (CSP3 treats
// ws/wss as the http/https scheme equivalents of 'self'). The
// suggested sweep policy holds with zero client changes.
const securityHeadersCSP = "default-src 'self'; script-src 'self'"

// setSecurityHeaders stamps the B8/C2 trio. Applied to /public/ and
// the index only — never to /ws (102's precedent comment above).
func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", securityHeadersCSP)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// serveIndex serves the client page, computed sockUrl included.
func serveIndex(publicDir *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The page derives its websocket URL client-side, so the same
		// build works locally (http://localhost:8082) and behind the
		// gateway (https://soshell.leeforest.dev) with no template
		// gymnastics — the old wss://host:port hardcoding was an
		// audit finding and a gateway incompatibility.
		w.Header().Set("Cache-Control", "no-cache") // task 102: same rule as /public/
		setSecurityHeaders(w)                      // sweep B8 + C2: same trio as /public/
		http.ServeFile(w, r, filepath.Join(*publicDir, "client.html"))
	}
}
