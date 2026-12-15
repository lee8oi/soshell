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
	var msgList = document.getElementById("msg-list");
	var statusBox = document.getElementById("status-box");
	var input = document.getElementById("msg-txt");
	var form = document.getElementById("input-box");
	var wasPassword = false;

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

	function scrollToBottom() {
		msgList.scrollTop = msgList.scrollHeight;
	}

	// appendLine adds a div with class cls containing text.
	function appendLine(cls, text) {
		if (typeof text !== "string" || text === "") { return; }
		var div = document.createElement("div");
		div.className = cls;
		div.textContent = text;
		msgList.appendChild(div);
		scrollToBottom();
	}

	function setStatus(text) {
		while (statusBox.firstChild) { statusBox.removeChild(statusBox.firstChild); }
		if (text) {
			var b = document.createElement("b");
			b.textContent = text;
			statusBox.appendChild(b);
		}
	}

	// Input masking for password prompts: the server announces
	// prompt.Kind=secure; restore after the next send.
	function setInputMask(secure) {
		input.type = secure ? "password" : "text";
		wasPassword = secure;
	}

	var handlers = {
		message: function (data) {
			var text;
			if (data.From) {
				text = "[" + data.From + "] " + (data.Text || "");
			} else {
				text = data.Text || "";
			}
			appendLine("msg" + (data.Kind === "system" ? " system" : ""), text);
		},
		status: function (data) { setStatus(data.Text); },
		pong: function () {
			// Liveness echo from the server: the watchdog's deadline
			// extends. No rendering — the handler body is intentionally
			// empty apart from the watchdog touch.
			watchdogPongSeen();
		},
		prompt: function (data) {
			appendLine("msg prompt", data.Text);
			setInputMask(data.Kind === "secure");
		},
		info: function (data) {
			Object.keys(data).forEach(function (k) {
				appendLine("msg info", k === "Text" ? data[k] : k + ": " + data[k]);
			});
		},
		error: function (data) {
			appendLine("msg error", data.Text);
			// Resume-rejection notice: only the EXACT server rejection
			// clears stored identity/token (auditor LOW, 15 Dec —
			// narrowed from "any error while resumePending", which
			// could drop a still-valid token on an unrelated error).
			if (resumePending && data.Text &&
					data.Text.indexOf("could not be restored") !== -1) {
				resumePending = false;
				setStatus("");
				setToken(""); // drop the rejected token; stop re-presenting it
			}
		},
		clear: function () {
			while (msgList.firstChild) { msgList.removeChild(msgList.firstChild); }
		},
		login: function (data) { setStatus(data.Name); },
		logout: function (data) {
			setStatus("");
			setToken(""); // /logout unbinds this device
		},
		joined: function (data) { appendLine("msg system", "Connected to " + data.Room + "."); },
		left: function (data) { appendLine("msg system", "Left " + data.Room + "."); },
		focus: function (data) {
			if (data.Enabled === "true") { input.focus(); }
		},
		userjoin: function (data) {
			appendLine("msg system", data.User + " connected.");
		},
		userleave: function (data) {
			appendLine("msg system", data.User + " disconnected.");
		},
		resume: function (data) {
			resumePending = false;
			setToken(data.Token);
			setStatus(data.Name);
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
			everConnected = true; // never-connected latch clears for good
			firstFailShown = false;
			setStatus(""); // clear any leftover retry status
			appendLine("msg system", "Connected.");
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
		};

		ws.onmessage = function (event) {
			var obj;
			try {
				obj = JSON.parse(event.data);
			} catch (e) {
				appendLine("msg raw", String(event.data));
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
				appendLine("msg system", "Connection lost. Retrying...");
			} else if (!everConnected && !firstFailShown) {
				// Never-connected tab: one distinct notice on the first
				// failure, then silence in chat for further attempts.
				appendLine("msg system", "Cannot reach server. Retrying...");
				firstFailShown = true;
			}
			attempt++;
			setStatus("Reconnecting... attempt " + attempt);
			wasOpen = false;
			setTimeout(connect, retryMs);
			retryMs = Math.min(retryMs * 2, retryCapMs);
		};

		ws.onerror = function () {
			logWsEvent("error");
			try { ws.close(); } catch (e) { /* noop */ }
		};
	}

	form.addEventListener("submit", function (ev) {
		ev.preventDefault();
		if (ws && ws.readyState === WebSocket.OPEN) {
			ws.send(input.value);
			if (wasPassword) { setInputMask(false); }
		}
		input.value = "";
		input.focus();
	});

	connect();
})();
