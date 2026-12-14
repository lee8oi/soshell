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
			// Resume-rejection notice: any name/status/token from the
			// previous session is phantom — we are a fresh guest now.
			// Reset to fresh-guest state so no stale identity renders.
			if (resumePending) {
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
	// the verdict (restored / rejected) is not yet known. Lets the
	// error handler recognize the server's resume-rejection notice
	// without sniffing message text (the server sends exactly one
	// MsgError for it, before any user interaction can produce one).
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

		ws.onclose = function () {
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
