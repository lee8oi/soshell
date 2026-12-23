/* This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at http://mozilla.org/MPL/2.0/. */

/*
 * soshell client. Renders the server's semantic message protocol
 * (message/status/prompt/info/error/...) using DOM text nodes only —
 * server data is never injected as markup. The websocket URL is
 * derived from window.location so the same build works locally
 * (http://localhost:PORT) and behind the leeforest gateway
 * (https://soshell.leeforest.dev).
 */
"use strict";

(function () {
	// Derive ws/wss URL from the page location.
	var proto = location.protocol === "https:" ? "wss:" : "ws:";
	var sockUrl = proto + "//" + location.host + "/ws";

	var ws = null;
	var input = document.getElementById("msg-txt");
	var form = document.getElementById("input-box");
	var wasPassword = false;
	var secureCue = document.getElementById("secure-cue"); // §8 cue (item 52)
	var roomLabel = document.getElementById("room-label"); // task 069 target label
	var tabbar = document.getElementById("tabbar");
	var stage = document.getElementById("stage");
	var identityChip = document.getElementById("identity-chip");
	var connChip = document.getElementById("status-box"); // CONNECTION state only

	// Theme (item 49, owner Q5): AUTO-ONLY — data-theme on <html>
	// mirrors prefers-color-scheme. No toggle, no localStorage.
	// CSS covers the pre-JS state via @media; this attribute is the
	// §5 mechanism and carries the live flip on OS theme change.
	var themeMedia = window.matchMedia("(prefers-color-scheme: dark)");
	function applyTheme(mq) {
		document.documentElement.setAttribute("data-theme", mq.matches ? "dark" : "light");
	}
	applyTheme(themeMedia);
	if (typeof themeMedia.addEventListener === "function") {
		themeMedia.addEventListener("change", applyTheme);
	} else if (typeof themeMedia.addListener === "function") {
		themeMedia.addListener(applyTheme); // legacy Safari
	}

	// §9 layer 3 (item 53): visualViewport shim — iOS Safari ignores
	// interactive-widget, so while the OS keyboard shrinks the visual
	// viewport we clamp #app to it (height + translateY for pan),
	// keeping the composer above the keyboard. Only the layout
	// container is constrained: message-log scroll positions are
	// never touched (item 55's pin/unpin stays authoritative).
	// Degrades gracefully when visualViewport is absent.
	(function () {
		if (!window.visualViewport) { return; }
		var app = document.getElementById("app");
		if (!app) { return; }
		function clampToVisualViewport() {
			var vv = window.visualViewport;
			// Keyboard-closed: clear inline overrides so the CSS
			// 100dvh foundation (§9 layer 2) drives sizing again.
			if (vv.height >= window.innerHeight - 1) {
				app.style.height = "";
				app.style.transform = "";
				return;
			}
			app.style.height = vv.height + "px";
			app.style.transform = vv.offsetTop > 0 ?
				"translateY(" + vv.offsetTop + "px)" : "";
		}
		window.visualViewport.addEventListener("resize", clampToVisualViewport);
		window.visualViewport.addEventListener("scroll", clampToVisualViewport);
		clampToVisualViewport();
	})();

	// Resume token: issued by the server ("resume" message), kept in
	// sessionStorage so it survives F5 but not tab close (per-tab =
	// independent sessions in multi-tab).
	var TOKEN_KEY = "soshell-resume-token";

	function getToken() {
		try { return sessionStorage.getItem(TOKEN_KEY) || ""; }
		catch (e) { return ""; }
	}

	function setToken(tok) {
		try {
			if (tok) { sessionStorage.setItem(TOKEN_KEY, tok); }
			else { sessionStorage.removeItem(TOKEN_KEY); }
		} catch (e) { /* private mode: resume disabled */ }
	}

	// ===== §7 tab system (item 51) =====
	// Registry: id -> { id, kind, title, btn, panel, log, badge,
	// unread, room }. Multi-tab-ready: routing resolves the target
	// record per frame; under today's one-room-per-session protocol
	// at most one room tab exists, but nothing here assumes that.
	// Routing table (owner Q1 supersedes §7's history model):
	//   room chat (From)        -> room tab (fallback: Status)
	//   system/info/error lines -> Status
	//   direct prompts          -> active tab (interactive)
	//   identity/connection     -> header chips (not tabs)
	var tabs = {};
	var tabOrder = []; // visual order; Status pinned first
	var activeTabId = null;
	var currentRoom = ""; // set on joined, cleared on left

	function roomTabId(room) {
		return "room-" + String(room).replace(/[^A-Za-z0-9_-]/g, "_");
	}

	function makeBadge() {
		var b = document.createElement("span");
		b.className = "badge";
		b.hidden = true;
		return b;
	}

	function bootstrapStatusTab() {
		var btn = document.getElementById("tab-status");
		var panel = document.getElementById("panel-status");
		var log = panel.querySelector(".msg-log");
		var badge = makeBadge();
		btn.appendChild(badge);
		var dot = makeDot();
		btn.appendChild(dot);
		tabs.status = {
			id: "status", kind: "status", title: "Status",
			btn: btn, panel: panel, log: log, badge: badge, dot: dot,
			unread: 0, room: ""
		};
		tabOrder.push("status");
		watchScroll(tabs.status);
	}

	function ensureRoomTab(room) {
		var id = roomTabId(room);
		if (tabs[id]) { return tabs[id]; }
		var btn = document.createElement("button");
		btn.type = "button";
		btn.className = "tab";
		btn.setAttribute("role", "tab");
		btn.id = "tab-" + id;
		btn.setAttribute("aria-controls", "panel-" + id);
		btn.setAttribute("data-tab-id", id);
		// Close-as-leave keyboard path (task 070): Delete/Backspace
		// on the focused tab leaves the room — a focusable × inside
		// the tab trips axe nested-interactive and a sibling × trips
		// aria-required-children (both floors, verified live), so
		// the × itself is decorative and the ACTION is the shortcut.
		btn.setAttribute("aria-keyshortcuts", "Delete");
		btn.tabIndex = -1;
		btn.appendChild(document.createTextNode(room));
		var badge = makeBadge();
		btn.appendChild(badge);
		// Decorative × (mouse affordance; presentational per the
		// brief — aria-hidden, not focusable, no name of its own).
		var closeGlyph = document.createElement("span");
		closeGlyph.className = "tab-close";
		closeGlyph.setAttribute("aria-hidden", "true");
		closeGlyph.textContent = "×";
		closeGlyph.addEventListener("click", function (ev) {
			ev.stopPropagation(); // the tab's own click must not fire
			// Deliberate client-authored command: the server
			// validates membership exactly as a typed /part
			// (064); the leaver-only left frame removes this tab.
			sendLine("/part " + room);
		});
		btn.appendChild(closeGlyph);

		var panel = document.createElement("section");
		panel.className = "tab-panel";
		panel.id = "panel-" + id;
		panel.setAttribute("role", "tabpanel");
		panel.setAttribute("aria-labelledby", "tab-" + id);
		panel.tabIndex = 0;
		panel.hidden = true;
		// Panel-level Leave control (task 089 — 070 flag b remedy):
		// a focusable named control INSIDE the tablist cannot pass
		// the axe floor (5 variants, log 17 Dec 070), so the named
		// control lives in the panel instead — outside
		// nav[role=tablist] by construction. Hidden with its panel
		// (inactive/lobby views are display:none — no stray control,
		// no resolved-room-less send possible). Accessible name
		// carries the room as visible text. Same wire path as the ×
		// and Delete (070's extracted sendLine, /part per the 076
		// rename); the leaver-only `left` frame drives the ONE shared
		// close machinery — tab removal, focus handoff, "Left" line.
		var leave = document.createElement("button");
		leave.type = "button";
		leave.className = "leave-btn";
		leave.textContent = "Leave " + room;
		leave.addEventListener("click", function () {
			sendLine("/part " + room);
		});
		panel.appendChild(leave);
		// Room topic header (design/topic-header §1; task 121):
		// always-visible panel furniture between Leave and the log —
		// plain div, NO ARIA role, NO aria-live (owner §8.2: the
		// room log's polite system line announces changes), no new
		// focusable (tablist floor untouched). textContent only;
		// empty state per owner §8.1. Full per-panel state rides the
		// rec below, like badge/unread.
		var header = document.createElement("div");
		header.className = "topic-header";
		header.textContent = "No topic set";
		panel.appendChild(header);
		var log = document.createElement("div");
		log.className = "msg-log";
		// aria-live is owned by activateTab (§11: active panel only).
		log.setAttribute("data-log", id);
		panel.appendChild(log);

		tabbar.appendChild(btn);
		stage.appendChild(panel);

		var rec = {
			id: id, kind: "room", title: room,
			btn: btn, panel: panel, log: log, badge: badge,
			unread: 0, mention: false, room: room,
			topicHeader: header, topic: ""
		};
		tabs[id] = rec;
		tabOrder.push(id);
		watchScroll(rec);
		return rec;
	}

	// Topic header hydration (design/topic-header §2; task 121):
	// whichever SERVER frame arrives sets the Room panel's header
	// state — textContent only (server text never becomes markup),
	// empty state "No topic set" when unset/absent (owner §8.1),
	// title tooltip carries the full text for the one-line clamp.
	// Client-authored sends never reach here (no Room fabrication).
	function setRoomTopic(room, topic) {
		var t = tabs[roomTabId(room)];
		if (!t || !t.topicHeader) { return; }
		t.topic = topic || "";
		t.topicHeader.textContent = t.topic || "No topic set";
		t.topicHeader.title = t.topic; // empty = no tooltip
	}

	function removeRoomTab(room) {
		var id = roomTabId(room);
		var t = tabs[id];
		if (!t) { return; }
		// ARIA tabs deletion (task 070): if focus sits inside the
		// dying tab (its × just fired or Delete was pressed there)
		// or inside its panel (the panel-level Leave button, task
		// 089), hand it to the tab that becomes/stays active —
		// Status after an active-tab close, the untouched active tab
		// after a background close.
		var hadFocus = !!(document.activeElement &&
			(t.btn.contains(document.activeElement) ||
				t.panel.contains(document.activeElement)));
		if (t.btn.parentNode) { t.btn.parentNode.removeChild(t.btn); }
		if (t.panel.parentNode) { t.panel.parentNode.removeChild(t.panel); }
		delete tabs[id];
		var idx = tabOrder.indexOf(id);
		if (idx >= 0) { tabOrder.splice(idx, 1); }
		if (activeTabId === id) { activateTab("status"); }
		updateTitle(); // FG-C: dropped tab's unread leaves the total
		if (hadFocus) {
			var landing = tabs[activeTabId];
			if (landing) { landing.btn.focus(); }
		}
	}

	// handleRoomLeft: leave-side cleanup (§7 — live tabs removed on
	// left, no history). Driven solely by the typed `left` frame.
	function handleRoomLeft(room) {
		if (currentRoom === room) { currentRoom = ""; }
		removeRoomTab(room);
		updateEmptyHint(); // task 071: last room gone — zero-room line
	}

	function clearBadge(id) {
		var t = tabs[id];
		if (!t) { return; }
		t.unread = 0;
		t.mention = false; // FG-C: clear-on-activate — same rule as unread
		t.badge.hidden = true;
		t.badge.textContent = "";
		// Accessible twin: drop the count from the tab's name.
		t.btn.removeAttribute("aria-label");
		updateTitle();
	}

	// FG-C: document.title tracks total unread across tabs —
	// "(N) soshell" while any exists, plain "soshell" when cleared.
	function updateTitle() {
		var n = 0;
		for (var i = 0; i < tabOrder.length; i++) {
			var t = tabs[tabOrder[i]];
			if (t) { n += t.unread; }
		}
		document.title = n > 0 ? "(" + n + ") soshell" : "soshell";
	}

	function bumpUnread(id, mention) {
		var t = tabs[id];
		if (!t || id === activeTabId) { return; }
		if (mention) { t.mention = true; }
		t.unread++;
		// 99+ caps on RENDER (task 068) — the counter keeps counting
		// so clear-on-activate resets from the true total.
		var shown = t.unread >= 100 ? "99+" : String(t.unread);
		t.badge.textContent = shown;
		t.badge.hidden = false;
		// Accessible twin: the unread count rides the tab's
		// accessible name (the visible badge alone is decorative).
		// The label must CONTAIN the visible text (axe
		// label-content-name-mismatch): title + badge text verbatim.
		// A pending mention appends the word "mention" — distinct
		// from a plain unread count, and not colour-alone (FG-C).
		var label = t.title + shown + " unread" +
			(t.mention ? ", mention" : "");
		t.btn.setAttribute("aria-label", label);
		updateTitle();
	}

	// Status attention dot (task 068): lit by an error arriving while
	// Status is not the active tab; cleared when Status is activated.
	// The dot span is aria-hidden — the Status tab's aria-label is
	// its accessible twin.
	function makeDot() {
		var d = document.createElement("span");
		d.className = "dot";
		d.hidden = true;
		d.setAttribute("aria-hidden", "true");
		return d;
	}

	function lightStatusDot() {
		var t = tabs.status;
		if (!t || !t.dot) { return; }
		t.dot.hidden = false;
		t.btn.setAttribute("aria-label", "Status — new error");
	}

	function clearStatusDot() {
		var t = tabs.status;
		if (!t || !t.dot) { return; }
		t.dot.hidden = true;
		t.btn.removeAttribute("aria-label");
	}

	function activateTab(id) {
		if (!tabs[id]) { return; }
		activeTabId = id;
		for (var i = 0; i < tabOrder.length; i++) {
			var t = tabs[tabOrder[i]];
			var sel = t.id === id;
			t.btn.setAttribute("aria-selected", sel ? "true" : "false");
			t.btn.tabIndex = sel ? 0 : -1;
			if (sel) {
				t.panel.removeAttribute("hidden");
				// §11/F16: aria-live rides the ACTIVE panel only.
				t.log.setAttribute("aria-live", "polite");
			} else {
				t.panel.setAttribute("hidden", "");
				t.log.setAttribute("aria-live", "off");
			}
		}
		clearBadge(id);
		if (id === "status") { clearStatusDot(); } // task 068
		updateRoomLabel(); // task 069 — label tracks the active tab
		updateJumpPill(); // §10: pill reflects the newly-active panel
	}

	// Composer room-target label (task 069, doc Q4): "» roomname"
	// while a room tab is active; hidden on Status and in the lobby
	// (no room target — exactly the composer's untagged state).
	// Reads activateTab state only; the active tab's accessible
	// name is the screen-reader twin (label is aria-hidden).
	function updateRoomLabel() {
		var rec = tabs[activeTabId];
		var room = rec && rec.kind === "room" ? rec.room : "";
		if (room) {
			roomLabel.textContent = "» " + room;
			roomLabel.hidden = false;
		} else {
			roomLabel.hidden = true;
		}
	}

	// ===== Zero-room Status hint (task 071, doc Q7) =====
	// Owner-decided copy, rendered verbatim. Zero-room = no room
	// tabs client-side; the line shows ONLY in that state — the
	// exact inverse of the 069 composer label — and hides the
	// moment any room tab exists, including tabs restored by
	// resume. Render-defensive: a marker attribute dedupes, so
	// repeated zero-room entries (disconnect cycles, resume cycles)
	// re-render ONE line and never stack. First-join silence:
	// nothing renders speculatively — a page still holding a
	// resume token waits for the restore verdict (resumePhase)
	// before the hint may appear. Doc's fg-3 styling is advisory
	// (this task touches scripts.js only); the line rides the
	// existing .msg.system treatment shared with the client-
	// authored "Connected."/"Left ..." lines.
	var EMPTY_HINT = "Not in a room — /join <room> joins one.";

	// Restore-verdict phase for the hint gate. resumePending (067-
	// era rejection logic, untouched) clears on the CONNECT-MINT
	// resume frame — the server enqueues that frame BEFORE it
	// even reads the presented token — so it cannot tell pre-
	// verdict from post-verdict. This machine can: "awaiting" =
	// a token was presented this connect and no restore response
	// has started; "restoring" = the login frame opened the
	// restore sequence; "done" = verdict arrived (reissue frame =
	// success, exact rejection error = failure); "idle" = no
	// token presented (fresh guest — the server cannot give a
	// token-less session rooms, so zero tabs is evidence from
	// the first open).
	var resumePhase = "idle";

	function roomTabCount() {
		var n = 0;
		for (var i = 0; i < tabOrder.length; i++) {
			var t = tabs[tabOrder[i]];
			if (t && t.kind === "room") { n++; }
		}
		return n;
	}

	function updateEmptyHint() {
		var st = tabs.status;
		if (!st || !st.log) { return; }
		var node = st.log.querySelector("[data-empty-hint]");
		var settled = resumePhase === "idle" || resumePhase === "done";
		var want = settled && roomTabCount() === 0;
		if (want) {
			if (node) { return; } // already on screen — never stack
			var div = appendLine("msg system", EMPTY_HINT, "status",
				null, "system-info");
			if (div) { div.setAttribute("data-empty-hint", ""); }
		} else if (node) {
			node.parentNode.removeChild(node);
		}
	}

	// ===== Stale-tab eviction (task 073; designer finding 7 + audit F2) =====
	// Tabs are truth only when their membership is ACKNOWLEDGED (doc
	// Q1); a resume verdict is evidence — use it. Two verdict-bound
	// triggers, both riding existing machinery: (1) the EXACT resume
	// rejection string -> drop every room tab (the fresh-guest
	// fallback has zero membership); (2) restore SUCCESS -> rebuild
	// to the ack set: joined frames observed while resumePhase ===
	// "restoring" collect into restoreAcks, and the settling reissue
	// drops any room tab not in that set. Neither fires on lifecycle
	// frames — left/userleave stay the only lifecycle removals (067
	// premise intact) — and rejoin notices during "restoring" neither
	// settle the phase nor evict (they are a different string).
	// Removal itself is removeRoomTab: the same plain-removal path
	// 067/070 use, so the rec (badge, aria-label, focus handoff)
	// dies with the tab — no dangling refs.
	var restoreAcks = null; // null = not collecting (outside a restore)

	// evictAllRoomTabs: rejection variant (designer rule). The
	// rejection line stays in Status as the durable trace; the 071
	// hint re-renders via the updateEmptyHint that follows.
	function evictAllRoomTabs() {
		var ids = tabOrder.slice(); // removeRoomTab mutates tabOrder
		for (var i = 0; i < ids.length; i++) {
			var t = tabs[ids[i]];
			if (t && t.kind === "room") { removeRoomTab(t.room); }
		}
		restoreAcks = null;
	}

	// evictUnackedRoomTabs: subset-restore variant (audit F2). Runs
	// ONLY at the settling reissue (restoring -> done) — never on a
	// notice, never on a connect-mint or /login reissue (those find
	// phase idle/awaiting). A tab whose room was not re-acked has
	// no membership behind it: the server rejoins only e.Rooms, and
	// /part on it errors with no left arriving (072
	// leaver-only) — a dead tab until something evicts it.
	function evictUnackedRoomTabs() {
		var acked = {};
		if (restoreAcks) {
			for (var i = 0; i < restoreAcks.length; i++) {
				acked[restoreAcks[i]] = true;
			}
		}
		var ids = tabOrder.slice();
		for (var j = 0; j < ids.length; j++) {
			var t = tabs[ids[j]];
			if (t && t.kind === "room" && !acked[t.room]) {
				removeRoomTab(t.room);
			}
		}
		restoreAcks = null;
	}

	// resolveTarget maps a routing keyword to a live tab record.
	// "room:<name>" routes by the frame's Room tag (wire room-
	// addressing, task 63); an unknown or absent room falls back
	// to Status. The old currentRoom-based "room" keyword is
	// retired with the single-room fallback.
	function resolveTarget(target) {
		if (target === "active") {
			return tabs[activeTabId] || tabs.status;
		}
		if (typeof target === "string" && target.indexOf("room:") === 0) {
			var id = roomTabId(target.slice(5));
			if (id && tabs[id]) { return tabs[id]; }
			return tabs.status; // no live room tab — safety fallback
		}
		return tabs.status;
	}

	// Identity chip (split from the old combined status-box, item 51):
	// display name from login/resume/logout — NOT connection state.
	// Review-2 §4: 22px initials roundel before the name (first code
	// point of trim()'d name, uppercased; guests included). Empty
	// name falls through to the existing whole-chip hide.
	// myName mirrors the chip value (FG-C): the own-name anchor for
	// the mention scan; "" = unknown, scans never match.
	var myName = "";
	function setIdentity(name) {
		myName = name || "";
		while (identityChip.firstChild) {
			identityChip.removeChild(identityChip.firstChild);
		}
		if (name) {
			var parts = Array.from(String(name).trim());
			var initial = parts.length ? parts[0].toUpperCase() : "?";
			var av = document.createElement("span");
			av.className = "avatar";
			av.textContent = initial;
			identityChip.appendChild(av);
			var b = document.createElement("b");
			b.textContent = name;
			identityChip.appendChild(b);
			identityChip.hidden = false;
		} else {
			identityChip.hidden = true;
		}
	}

	// Connection chip: retry notices only (reconnect machine output).
	// Hidden while connected (empty = nothing to show).
	function setConnStatus(text) {
		while (connChip.firstChild) { connChip.removeChild(connChip.firstChild); }
		if (text) {
			var b = document.createElement("b");
			b.textContent = text;
			connChip.appendChild(b);
			connChip.hidden = false;
		} else {
			connChip.hidden = true;
		}
	}

	// ===== FG-C: mentions + attention =====

	// Does text contain @name as a whole token? Boundary = the name
	// charset ([A-Za-z0-9_-] — account names are \w, guests carry
	// "Guest-" hyphens), so @dev never matches @devon or @dev-ness
	// and x@dev (email-ish) never matches. Case-insensitive; the
	// name is escaped so it can never act as a regexp.
	function mentionsMe(text, name) {
		if (!text || !name) { return false; }
		var esc = String(name).replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
		return new RegExp("(^|[^\\w-])@" + esc + "(?![\\w-])", "i")
			.test(text);
	}

	function notifSupported() {
		return typeof window.Notification === "function";
	}

	// One-shot opt-in control: visible only while permission is
	// undecided and the API exists; the click IS the gesture that
	// requests (never at load). Granted → notifications on; denied
	// or unsupported → silent fallback to title + badge (the
	// notification is never the only channel). The control hides on
	// outcome either way — no nagging.
	function initNotifButton() {
		var btn = document.getElementById("notif-btn");
		if (!btn) { return; }
		if (!notifSupported() || window.Notification.permission !== "default") {
			btn.hidden = true;
			return;
		}
		btn.hidden = false;
		btn.addEventListener("click", function () {
			btn.hidden = true;
			try {
				Promise.resolve(window.Notification.requestPermission())
					.catch(function () { /* silent fallback */ });
			} catch (e) { /* silent fallback */ }
		});
	}

	// Mention notification: issued ONLY while the page is hidden
	// (visible users get the live highlight — no double ping) and
	// only when permission is already granted. Coalesced by tag:
	// one live notification, latest wins. Click focuses the window
	// and activates the room tab (clear-on-activate runs there —
	// no separate clearing rule).
	function maybeNotify(room, from, text) {
		if (!room || !notifSupported()) { return; }
		if (window.Notification.permission !== "granted") { return; }
		if (!document.hidden) { return; }
		var snippet = String(text || "");
		if (snippet.length > 120) { snippet = snippet.slice(0, 120) + "…"; }
		var n = new window.Notification("soshell", {
			tag: "soshell-mention",
			body: from + " in " + room + ": " + snippet
		});
		n.onclick = function () {
			try { n.close(); } catch (e) { /* already gone */ }
			window.focus();
			var id = roomTabId(room);
			if (tabs[id]) {
				activateTab(id);
				tabs[id].btn.focus();
			}
		};
	}

	function scrollToBottom(log) {
		log.scrollTop = log.scrollHeight;
	}

	// formatStamp: compact local HH:MM for the §11 arrival gutter.
	// §11 omits a format; this follows the todo default (owner
	// review at batch). Stamped at frame-processing time (Q2).
	function formatStamp(d) {
		return String(d.getHours()).padStart(2, "0") + ":" +
			String(d.getMinutes()).padStart(2, "0");
	}

	// ===== §10 scroll manager (item 55) =====
	// Pin state is DERIVED from the active log's scroll position
	// (within PIN_PX of bottom = pinned) — no stored flag, so the
	// preserved per-tab DOM (item 51) carries scroll state across
	// switches for free.
	var PIN_PX = 40; // §10: "within ~40px of bottom"

	function distanceFromBottom(log) {
		return log.scrollHeight - log.scrollTop - log.clientHeight;
	}

	function isPinned(log) {
		return distanceFromBottom(log) <= PIN_PX;
	}

	// Jump-to-latest pill (§10): one element over the stage, driven
	// by the ACTIVE panel only — the within-tab analog of §7's
	// unread badges (which remain inactive-tab-only, untouched).
	var jumpPill = document.createElement("button");
	jumpPill.type = "button";
	jumpPill.id = "jump-pill";
	jumpPill.className = "jump-pill";
	jumpPill.textContent = "Jump to latest ↓";
	jumpPill.hidden = true;
	stage.appendChild(jumpPill);
	jumpPill.addEventListener("click", function () {
		var t = tabs[activeTabId];
		if (t) { scrollToBottom(t.log); }
		jumpPill.hidden = true; // re-pinned (scroll event re-confirms)
	});

	function updateJumpPill() {
		var t = tabs[activeTabId];
		jumpPill.hidden = !t || isPinned(t.log);
	}

	// watchScroll keeps the pill honest during manual scrolling of
	// the active panel; inactive panels never drive the pill.
	function watchScroll(tabRec) {
		tabRec.log.addEventListener("scroll", function () {
			if (tabRec.id === activeTabId) { updateJumpPill(); }
		});
	}

	// appendLine adds a div with class cls to the target tab's log.
	// Optional author (server From)
	// renders as the accent segment (§11); every line carries a
	// client-side arrival stamp (Q2 — local clock, right gutter).
	// ===== Frame-classification alert policy (091; design
	// frame-classification §2/§4/§5; owner rulings 19 Dec) =====
	// ONE declarative table: class in → per-surface decision out.
	// Consumed at the apply points: appendLine (bump + aria), the
	// error handler (dot), the message handler (notify). The table
	// governs ALERTING ONLY — never tab lifecycle (073 eviction /
	// resume-pending stay in the error handler) and never
	// surface-local visibility (the dot's Status-inactive gate and
	// the badge's background-room gate stay inside their surfaces).
	// Columns:
	//   dot     — may light the Status dot (error:alert only today)
	//   bump    — counts as unread on a background room tab
	//   notify  — "none" | "mention" (mention is the only
	//             notification class; maybeNotify keeps its own
	//             hidden/granted gates)
	//   aria    — SR politeness on the ACTIVE panel; INACTIVE
	//             panels stay "off" via F16 (activateTab) —
	//             background attention is dot/badge, never a
	//             background SR announcement.
	// Severity split: error frames carry Sev from 090 — absent /
	// "alert" / any unknown value (incl. reserved "caution",
	// emitted by nothing) → error:alert (090's default); "notice"
	// → error:notice. A new emitting feature (channel-ops kicks,
	// e.g.) registers a class here instead of re-deriving
	// predicates — the drift-prevention win (sizing honesty: this
	// consolidates 068/FG-C/073's private logic; it is not a line
	// reduction).
	var ALERT_POLICY = {
		"chat":          { dot: false, bump: true,  notify: "mention", aria: "polite" },
		"presence":      { dot: false, bump: false, notify: "none",    aria: "polite" },
		"system-info":   { dot: false, bump: false, notify: "none",    aria: "polite" },
		"control":       { dot: false, bump: false, notify: "none",    aria: "polite" }, // never rendered as traffic
		"error:alert":   { dot: true,  bump: false, notify: "none",    aria: "assertive" },
		"error:notice":  { dot: false, bump: false, notify: "none",    aria: "polite" }
	};

	// errorPolicyKey maps an error frame's Sev (090 wire) to its
	// class key; anything but the stamped "notice" is alert — the
	// absent-key default holds for old servers and unknown values.
	function errorPolicyKey(data) {
		return data.Sev === "notice" ? "error:notice" : "error:alert";
	}

	// armAssertive flips the ACTIVE log to assertive before an
	// alert-error insertion (so the mutation is announced at the
	// interrupting politeness), then reverts to F16's polite.
	// MutationObserver callbacks are microtasks — they observe the
	// flip + insertion BEFORE this timer runs — so only this one
	// line interrupts and the region returns to polite: no SR-spam
	// path. Inactive logs are never touched here (F16's "off").
	function armAssertive(tab) {
		var log = tab.log;
		if (log.getAttribute("aria-live") === "assertive") { return; }
		log.setAttribute("aria-live", "assertive");
		setTimeout(function () {
			if (log.getAttribute("aria-live") === "assertive") {
				log.setAttribute("aria-live", "polite");
			}
		}, 0);
	}

	// Unread is CHAT-ONLY (task 068): only chat lines landing on a
	// background ROOM tab bump the badge — presence/announcements,
	// info, errors and prompts bump nothing; active-tab lines
	// auto-scroll ONLY while pinned (§10) — an unpinned view is
	// never yanked; the pill surfaces instead.
	// Routing targets: "status" | "active" | "room:<name>" — room
	// lines route by the frame's Room tag (task 63).
	// kind: the ALERT_POLICY class key (091) — the apply-point for
	// the bump and aria columns; unknown/absent falls back to
	// system-info (no bump, polite), byte-equivalent to a missing
	// unread argument.
	// mention (FG-C): truthy when the caller judged this line a
	// mention for THIS recipient — rides the background-unread bump.
	function appendLine(cls, text, target, author, kind, mention) {
		if (typeof text !== "string" || text === "") { return; }
		var pol = ALERT_POLICY[kind] || ALERT_POLICY["system-info"];
		var tab = resolveTarget(target);
		var div = document.createElement("div");
		div.className = cls;
		if (author) {
			var a = document.createElement("span");
			a.className = "msg-author";
			a.textContent = "[" + author + "]";
			div.appendChild(a);
		}
		var body = document.createElement("span");
		body.className = "msg-body";
		body.textContent = text;
		div.appendChild(body);
		var ts = document.createElement("span");
		ts.className = "ts";
		var stamp = formatStamp(new Date());
		ts.textContent = stamp;
		div.appendChild(ts);
		// Review-2 §2 ts-dedup: blank the stamp when it equals the
		// previous CONTIGUOUS line's stamp in this panel (span kept —
		// no layout shift; SR skips empty text). Compare at append
		// time against the panel's last child; state rides the line
		// div via data-stamp (append-only log — never re-rendered).
		var prev = tab.log.lastChild;
		div.setAttribute("data-stamp", stamp);
		if (prev && prev.nodeType === 1 &&
				prev.getAttribute("data-stamp") === stamp) {
			ts.textContent = "";
		}
		// §10: pin check BEFORE the append (new line grows the gap).
		var pinnedBefore = tab.id === activeTabId && isPinned(tab.log);
		// Aria rider (091, owner 19 Dec): the ACTIVE panel speaks
		// the class's politeness — assertive armed BEFORE the
		// insertion so the mutation announces at that value;
		// inactive panels stay F16 "off" (untouched here).
		if (tab.id === activeTabId && pol.aria === "assertive") {
			armAssertive(tab);
		}
		tab.log.appendChild(div);
		if (tab.id === activeTabId) {
			if (pinnedBefore) { scrollToBottom(tab.log); }
			updateJumpPill();
		} else if (pol.bump && tab.kind === "room") {
			bumpUnread(tab.id, mention);
		}
		return div; // task 071: callers may need to mark their line
	}

	// Input masking for password prompts: the server announces
	// prompt.Kind=secure; restore after the next send. Item 52 adds
	// the visible §8 cue (lock label + warn composer border) on the
	// same state transition — mask and cue always move together.
	function setInputMask(secure) {
		input.type = secure ? "password" : "text";
		wasPassword = secure;
		if (secureCue) { secureCue.hidden = !secure; }
		var composer = document.getElementById("composer");
		if (composer) { composer.classList.toggle("secure", secure); }
	}

	var handlers = {
		message: function (data) {
			if (data.From) {
				// FG-C mention (client-side detection — decided over
				// a per-recipient wire flag): only a live room tab's
				// line can mention ME; own lines never do (From is
				// the exact server-side name, same source as
				// myName). Broadcast stays one identical frame.
				var mentioned = !!data.Room &&
					!!tabs[roomTabId(data.Room)] &&
					data.From !== myName &&
					mentionsMe(data.Text || "", myName);
				// Room chat routes by the frame's Room tag (task 63);
				// author passed separately for the §11 accent segment.
				// A Room-less legacy frame falls back to Status — the
				// currentRoom "room" keyword is retired. Unread is no
				// longer a literal: the chat class's bump column
				// decides it (091 policy table).
				var pol = ALERT_POLICY["chat"];
				var line = appendLine("msg", data.Text || "",
					data.Room ? "room:" + data.Room : "status",
					data.From, "chat", mentioned);
				if (mentioned && line) {
					// Highlight in the message itself (designer
					// rec): visual twin of the tab's "mention"
					// accessible name — never the only channel.
					line.classList.add("mention");
					// Notification: mention is the model's only
					// notify class — the gate stays mention-
					// specific (091 policy column + 085 gates).
					if (pol.notify === "mention") {
						maybeNotify(data.Room, data.From, data.Text || "");
					}
				}
				return;
			}
			// System lines -> Status (Q1: system traffic own tab),
			// except room-scoped system lines (FG-D topic lines),
			// which ride the room tab — resolveTarget falls back to
			// Status when the tab is gone. No pre-existing frame
			// carries Room in this branch (byte-identical for all
			// old system traffic).
			var text = data.Text || "";
			// Topic parse (design/topic-header §2; task 121): a
			// Kind:"system" line Room-tagged to a panel hydrates
			// that panel's header BEFORE rendering (render itself
			// is untouched). "Topic: " prefix (join greeting + set
			// broadcast) takes the remainder after the FIRST
			// occurrence — mirrors the greeting's composition,
			// §5 quirk row (a stored "Topic: x" greets as
			// "Topic: Topic: x" and parses back to "Topic: x") —
			// then strips the set-broadcast's " — set by <name>"
			// attribution so the header holds the topic only
			// (owner-approved 23 Dec, task 122; greetings carry
			// no suffix and are unaffected). "Topic cleared"
			// resets to the empty state. No other line shape
			// matches — chat and non-topic system copy never
			// touch the header.
			if (data.Kind === "system" && data.Room) {
				if (text.indexOf("Topic: ") === 0) {
					var topicVal = text.slice(text.indexOf("Topic: ") + 7);
					var attr = topicVal.indexOf(" — set by ");
					setRoomTopic(data.Room,
						attr === -1 ? topicVal : topicVal.slice(0, attr));
				} else if (text.indexOf("Topic cleared") === 0) {
					setRoomTopic(data.Room, "");
				}
			}
			appendLine("msg" + (data.Kind === "system" ? " system" : ""),
				text, data.Room ? "room:" + data.Room : "status",
				null, "system-info");
		},
		status: function (data) { setIdentity(data.Text); },
		pong: function () {
			// Liveness echo from the server: the watchdog's deadline
			// extends. No rendering — the handler body is intentionally
			// empty apart from the watchdog touch.
			watchdogPongSeen();
		},
		prompt: function (data) {
			// Direct prompt: interactive, lands where the user is.
			appendLine("msg prompt", data.Text, "active",
				null, "system-info");
			setInputMask(data.Kind === "secure");
		},
		info: function (data) {
			// Task 080 (auditor ruling): a Room key routes the info
			// into that room's tab (shape as message at the message
			// handler) and is SKIPPED when rendering — it is the
			// routing key, not a line. Absent -> Status as before.
			var target = data.Room ? "room:" + data.Room : "status";
			// Topic hydration (§2 matrix, /topic query row; task
			// 121): a Topic key sets that room's header. The
			// no-topic answer ({Text, Room}) deliberately does NOT
			// touch it (§4 — nothing to clear that the always-
			// visible empty state doesn't already show).
			if (data.Room && data.Topic) {
				setRoomTopic(data.Room, data.Topic);
			}
			Object.keys(data).forEach(function (k) {
				if (k === "Room") { return; }
				appendLine("msg info", k === "Text" ? data[k] : k + ": " + data[k],
					target, null, "system-info");
			});
		},
		error: function (data) {
			// Class + severity (091/090): "notice" = handled,
			// expected outcome — neutral info look, NO dot, polite;
			// absent/unknown Sev = alert = byte-identical to
			// pre-090 behaviour (red line + dot when Status is
			// inactive + assertive on the active panel).
			var ekey = errorPolicyKey(data);
			var pol = ALERT_POLICY[ekey];
			// Visual demotion (owner 19 Dec): notice lines render
			// with the info look, not red msg error; copy unchanged.
			appendLine(ekey === "error:notice" ? "msg info" : "msg error",
				data.Text, "status", null, ekey);
			// Dot: the table's decision AND the surface-local gate
			// (Status must not be visible) — the gate stays here,
			// not in the table (091 §4 residual).
			if (pol.dot && activeTabId !== "status") { lightStatusDot(); }
			// Exact resume-rejection match. The string is shared by
			// the token-clear and the eviction below; it is the ONLY
			// error-path tab-removal trigger (task 073 rail) and
			// cannot fire on "Could not rejoin ..." notices.
			var rejected = !!data.Text &&
				data.Text.indexOf("could not be restored") !== -1;
			// Resume-rejection notice: only the EXACT server rejection
			// clears stored identity/token (auditor LOW, 15 Dec —
			// narrowed from "any error while resumePending", which
			// could drop a still-valid token on an unrelated error).
			if (resumePending && rejected) {
				resumePending = false;
				setIdentity("");
				setToken(""); // drop the rejected token; stop re-presenting it
			}
			// Task 073 rejection variant: rejection = fresh-guest
			// fallback = zero membership, so every room tab is stale
			// (the doc rejected a "lost tab" visual state outright).
			// Evict all; the rejection line stays as the trace and
			// updateEmptyHint below re-renders the 071 hint. Also
			// settles the hint verdict — no reissue follows a
			// rejection. Non-rejection errors (rejoin notices, usage
			// errors) skip this entirely: tabs intact, phase intact.
			if (rejected) {
				evictAllRoomTabs();
				if (resumePhase === "awaiting" || resumePhase === "restoring") {
					resumePhase = "done";
				}
			}
			updateEmptyHint();
		},
		clear: function () {
			var t = tabs[activeTabId] || tabs.status;
			while (t.log.firstChild) { t.log.removeChild(t.log.firstChild); }
		},
		login: function (data) {
			setIdentity(data.Name);
			// Hint gate (task 071): login is the first frame of a
			// restore sequence — the verdict (reissue or rejection)
			// is still ahead; also covers a connect-mint that never
			// arrived (best-effort mint). Mid-session /login finds
			// phase "idle"/"done" and passes through unchanged.
			// Task 073: the awaiting->restoring edge also opens the
			// ack collection window (restoreAcks reassigned here —
			// a stale array from an earlier restore can never leak).
			if (resumePhase === "awaiting") {
				resumePhase = "restoring";
				restoreAcks = [];
			}
		},
		logout: function (data) {
			setIdentity("");
			setToken(""); // /logout unbinds this device
		},
		joined: function (data) {
			appendLine("msg system", "Connected to " + data.Room + ".",
				"status", null, "presence");
			// Live room tab: created on join, activated for the user.
			ensureRoomTab(data.Room);
			// Topic hydration (§2 matrix, resume row; task 121):
			// the Topic key rides RESUME acks only (120's wire).
			// Absent — live join (greeting fills it one frame
			// later, §8.3), topicless resume, or an old server —
			// resets to the empty state: correct-by-refresh both
			// directions (stale text from before the disconnect
			// cannot survive a rejoin whose topic was cleared
			// while away).
			setRoomTopic(data.Room, data.Topic);
			currentRoom = data.Room;
			activateTab(roomTabId(data.Room));
			// Task 073: joined acks observed while restoring form the
			// ack set the settling reissue rebuilds tabs from (acks
			// observed outside a restore — plain /join — do not
			// collect; those tabs are live membership by definition).
			if (resumePhase === "restoring" && restoreAcks) {
				restoreAcks.push(data.Room);
			}
			updateEmptyHint(); // task 071: a room tab exists — hide the hint
		},
		left: function (data) {
			// Leaver-only delivery (072): every left this client
			// sees IS its own — render the line and drop the tab.
			// 094: optional Reason (kick/ban) renders the removal
			// copy; absent is byte-identical "Left <room>." (a
			// stale cached client simply ignores the key — tab
			// removal below is the load-bearing behaviour). Both
			// variants ride the presence class: no dot, no bump.
			appendLine("msg system",
				data.Reason
					? "Removed from " + data.Room + " (" + data.Reason + ")."
					: "Left " + data.Room + ".",
				"status", null, "presence");
			handleRoomLeft(data.Room);
		},
		focus: function (data) {
			if (data.Enabled === "true") { input.focus(); }
		},
		userjoin: function (data) {
			// Per-room render when the frame's Room tab is live;
			// Status fallback otherwise (task 63).
			appendLine("msg system", data.User + " connected.",
				data.Room ? "room:" + data.Room : "status",
				null, "presence");
		},
		userleave: function (data) {
			// Another member's departure (067 clause): userleave
			// renders in the room tab and NEVER touches tab
			// lifecycle — only the receiver's own left removes a tab.
			appendLine("msg system", data.User + " disconnected.",
				data.Room ? "room:" + data.Room : "status",
				null, "presence");
		},
		resume: function (data) {
			resumePending = false;
			setToken(data.Token);
			setIdentity(data.Name);
			// Hint verdict (task 071): a resume frame during
			// "restoring" is the REISSUE — the restore outcome is
			// now known (rooms may already be back as tabs). A
			// frame while "awaiting" is the connect-mint, which the
			// server enqueues BEFORE reading the presented token —
			// NOT a verdict; stay gated. "idle" = fresh-guest token
			// issuance or a mid-session reissue — already settled,
			// the eval below is idempotent.
			if (resumePhase === "restoring") {
				resumePhase = "done";
				// Task 073 F2: the settling reissue IS the success
				// verdict — rebuild tabs to the observed ack set
				// before the hint eval sees the final tab count.
				evictUnackedRoomTabs();
			}
			updateEmptyHint();
		},
	};

	// Non-empty while a resume token was presented this connect and
	// the verdict (restored / rejected) is not yet known. The error
	// handler clears state ONLY on the exact rejection notice (the
	// server's "could not be restored" error — auditor LOW, 15 Dec:
	// a blanket clear on any error while pending could drop a
	// still-valid token).
	var resumePending = false;

	// Reconnect policy: exponential backoff with spam suppression.
	// The chat log records ONE "Connection lost. Retrying..." line per
	// outage episode (the open -> closed transition of an established
	// connection) and ONE "Cannot reach server. Retrying..." for a
	// never-connected tab's first failure; ongoing retry progress
	// lives in the status area only. Server-initiated pings keep NAT
	// mappings warm (item 31), so retries need no extra traffic of
	// their own.
	var retryMs = 1000;
	var retryCapMs = 30000;
	var attempt = 0;
	var wasOpen = false;
	// Never-connected tab: the first failed dial emits ONE distinct
	// chat notice; the latch suppresses chat lines for every later
	// attempt until a connection finally opens. (everConnected also
	// keeps later outage episodes on the item 39 path.)
	var everConnected = false;
	var firstFailShown = false;

	// Client liveness watchdog: while the socket is OPEN, send a
	// {"Type":"ping"} every 30s and demand a {"Type":"pong"} within
	// 60s (a miss spans two cycles). The server answers pings
	// automatically; a zombie socket never fails on send() (the
	// kernel buffers it), so absence-of-pong is the only detectable
	// liveness signal. On a miss, ONE guarded force-close hands the
	// dead socket to the existing reconnect machine (onclose with
	// wasOpen=true) — the watchdog has no reconnect pathway of its
	// own, and backoff/episode/latch semantics stay untouched.
	var WD_INTERVAL_MS = 30000;
	var WD_DEADLINE_MS = 60000;

	function logWsEvent(type, detail) {
		var line = "ws " + type + (detail ? ": " + detail : "");
		try { console.log(line); } catch (e) { /* noop */ }
		try {
			window.__wsEvents = window.__wsEvents || [];
			window.__wsEvents.push({
				Time: new Date().toISOString(),
				Type: type,
				Detail: detail || ""
			});
			if (window.__wsEvents.length > 20) {
				window.__wsEvents.shift();
			}
		} catch (e) { /* private mode hardened */ }
	}

	var wdPingTimer = null;
	var wdDeadlineTimer = null;
	var wdClosing = false;

	function watchdogStop() {
		if (wdPingTimer !== null) { clearTimeout(wdPingTimer); wdPingTimer = null; }
		if (wdDeadlineTimer !== null) { clearTimeout(wdDeadlineTimer); wdDeadlineTimer = null; }
	}

	function watchdogPing() {
		if (!ws || ws.readyState !== WebSocket.OPEN || wdClosing) {
			watchdogStop();
			return;
		}
		try {
			ws.send(JSON.stringify({ Type: "ping", Data: {} }));
		} catch (e) {
			// Sending on a broken socket throws; leave detection to
			// the deadline/onclose machinery.
		}
		wdPingTimer = setTimeout(watchdogPing, WD_INTERVAL_MS);
	}

	function watchdogMissed() {
		if (!ws || ws.readyState !== WebSocket.OPEN || wdClosing) {
			watchdogStop();
			return;
		}
		logWsEvent("watchdog-forceclose", "pong deadline " + (WD_DEADLINE_MS / 1000) + "s missed");
		wdClosing = true;
		try { ws.close(); } catch (e) { /* already dead */ }
	}

	function watchdogArm() {
		wdClosing = false;
		watchdogStop();
		if (!ws || ws.readyState !== WebSocket.OPEN) { return; }
		wdPingTimer = setTimeout(watchdogPing, WD_INTERVAL_MS);
		wdDeadlineTimer = setTimeout(watchdogMissed, WD_DEADLINE_MS);
	}

	function watchdogPongSeen() {
		if (wdDeadlineTimer !== null) {
			clearTimeout(wdDeadlineTimer);
			wdDeadlineTimer = setTimeout(watchdogMissed, WD_DEADLINE_MS);
		}
	}

	function connect() {
		ws = new WebSocket(sockUrl);

		ws.onopen = function () {
			retryMs = 1000; // backoff resets on a successful connect
			attempt = 0;
			wasOpen = true;
			// Task 077: capture the never-connected latch BEFORE it
			// clears — line 2 is first-load-only (per page lifetime).
			var firstLoad = !everConnected;
			everConnected = true; // never-connected latch clears for good
			firstFailShown = false;
			setConnStatus(""); // clear any leftover retry status
			appendLine("msg system", "Connected to Soshell.", "status",
				null, "system-info");
			if (firstLoad) {
				appendLine("msg system", "Type /help for available commands.",
					"status", null, "system-info");
			}
			input.focus();
			logWsEvent("open");
			watchdogArm();
			// Present the resume token (if any). Absent tokens stay
			// fully silent (normal first visit); a presented token that
			// the server rejects gets an explicit error notice.
			var tok = getToken();
			if (tok) {
				resumePending = true;
				ws.send(JSON.stringify({ Type: "resume", Data: { Token: tok } }));
			}
			// Hint gate (task 071): a presented token opens the
			// restore window — nothing may render until its verdict;
			// a token-less connect is a fresh guest, so zero tabs is
			// evidence from this first open. Re-runs on every
			// reconnect episode with the same rules.
			resumePhase = tok ? "awaiting" : "idle";
			updateEmptyHint();
		};

		ws.onmessage = function (event) {
			var obj;
			try {
				obj = JSON.parse(event.data);
			} catch (e) {
				appendLine("msg raw", String(event.data), "status",
					null, "system-info");
				return;
			}
			if (obj && obj.Type && handlers[obj.Type]) {
				handlers[obj.Type](obj.Data || {});
			}
		};

		ws.onclose = function (event) {
			logWsEvent("close", "code=" + event.code + (event.reason ? " reason=" + event.reason : ""));
			watchdogStop();
			setInputMask(false);
			if (wasOpen) {
				// One chat line per outage episode: this close ended an
				// established connection. Failed dials and later retries
				// stay out of the chat log — status-only below.
				appendLine("msg system", "Connection lost. Retrying...",
					"status", null, "system-info");
			} else if (!everConnected && !firstFailShown) {
				// Never-connected tab: one distinct notice on the first
				// failure, then silence in chat for further attempts.
				appendLine("msg system", "Cannot reach server. Retrying...",
					"status", null, "system-info");
				firstFailShown = true;
			}
			attempt++;
			setConnStatus("Reconnecting... attempt " + attempt);
			wasOpen = false;
			setTimeout(connect, retryMs);
			retryMs = Math.min(retryMs * 2, retryCapMs);
		};

		ws.onerror = function () {
			logWsEvent("error");
			try { ws.close(); } catch (e) { /* noop */ }
		};
	}

	// sendLine: the single inbound envelope for composer input and
	// the tab-close command (task 070) — same wire path, the server
	// treats both identically (064). Tags the active tab's room;
	// commands ignore the tag. Returns true when a frame went out.
	function sendLine(text) {
		if (!ws || ws.readyState !== WebSocket.OPEN) { return false; }
		var rec = tabs[activeTabId];
		var data = { Text: text };
		if (rec && rec.room) { data.Room = rec.room; }
		ws.send(JSON.stringify({ Type: "message", Data: data }));
		return true;
	}

	form.addEventListener("submit", function (ev) {
		ev.preventDefault();
		if (sendLine(input.value) && wasPassword) { setInputMask(false); }
		input.value = "";
		input.focus();
	});

	// ===== Tab activation (ARIA tabs pattern, §7) =====
	// Click or Arrow/Home/End keys activate while focus is in the
	// tablist; Alt+1..9 is a GLOBAL quick-switch (works from the
	// composer). Roving tabindex: active tab 0, others -1
	// (completeness audit is item 57 — no known gaps created here).
	tabbar.addEventListener("click", function (ev) {
		var btn = ev.target.closest ? ev.target.closest("[data-tab-id]") : null;
		if (!btn) { return; }
		activateTab(btn.getAttribute("data-tab-id"));
	});
	tabbar.addEventListener("keydown", function (ev) {
		// Close-as-leave keyboard path (task 070): Delete (or
		// Backspace — the key labeled Delete on macOS) on a focused
		// room tab issues /part for that tab's room. Scoped to
		// the tab element itself so Delete on a panel never fires.
		if (ev.key === "Delete" || ev.key === "Backspace") {
			if (!ev.altKey && !ev.ctrlKey && !ev.metaKey) {
				var tabEl = ev.target.closest ? ev.target.closest("[role=\"tab\"]") : null;
				var closeRec = tabEl ? tabs[tabEl.getAttribute("data-tab-id")] : null;
				if (closeRec && closeRec.kind === "room") {
					ev.preventDefault();
					sendLine("/part " + closeRec.room);
					return;
				}
			}
		}
		var idx = tabOrder.indexOf(activeTabId);
		var next = null;
		if (ev.key === "ArrowRight") { next = (idx + 1) % tabOrder.length; }
		else if (ev.key === "ArrowLeft") { next = (idx - 1 + tabOrder.length) % tabOrder.length; }
		else if (ev.key === "Home") { next = 0; }
		else if (ev.key === "End") { next = tabOrder.length - 1; }
		if (next !== null && tabs[tabOrder[next]]) {
			activateTab(tabOrder[next]);
			tabs[tabOrder[next]].btn.focus();
			ev.preventDefault();
		}
	});
	document.addEventListener("keydown", function (ev) {
		if (ev.altKey && !ev.ctrlKey && !ev.metaKey &&
				ev.key >= "1" && ev.key <= "9") {
			var n = parseInt(ev.key, 10) - 1;
			if (n < tabOrder.length) {
				activateTab(tabOrder[n]);
				tabs[tabOrder[n]].btn.focus();
				ev.preventDefault();
			}
		}
	});

	bootstrapStatusTab();
	initNotifButton(); // FG-C: opt-in control (gesture-only prompt)
	activateTab("status");
	connect();
})();
