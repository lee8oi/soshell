# soshell — room topic header
Engagement: topic-header · Session 1 (2026-12-23) · Phase: STRUCTURE
Workspace: design/topic-header/ · Advisory reference, not production source.
Baseline: LOCAL 0.0.60+ (post-096; channel-ops foundation landed 092–096: durable topics in the store, op-gated mutation, ban/cap gates in the resume loop) — anchors verified against the local tree 23 Dec.
Origin: owner directive (23 Dec) — "Sitting in a channel wondering what the topic is"; persistent per-room header approved, this engagement is the HOW.
Scope: header anatomy, population matrix, wire design, /topic interaction, edge cases, implementation outline. No prototypes, no implementation.

---

## 0. Verified ground (inventory, not invention)

| Fact | Anchor |
|---|---|
| Topics are DURABLE since 092 (store, diskFormat v3 Rooms.Topics) — they survive room-empty GC and restart; GetTopic/SetTopic on the store | store.go:28, 333-353 |
| Join greeting: after the `joined` ack, a set topic emits `message Kind:"system"`, Room-tagged, "Topic: <text>" — room tab routed (client message handler routes Kind:"system" + Room). NO greeting when empty | cmd_room.go:68-72 |
| Topic set/clear: BroadcastTyped `message Kind:"system"` + Room, "Topic: <text> — set by <name>" / "Topic cleared — set by <name>" — room-wide, EXISTS TODAY, preserve | cmd_topic.go:78-92 |
| Bare /topic query: `info` frames `{Topic: t}` or `{Text: "No topic set."}` — NO Room key today (goes to Status) | cmd_topic.go:48-53 |
| RESUME GAP verified: handleResume's per-room emission is `joined` ack + `userjoin` broadcast ONLY (server.go:909-915). No topic greeting. Returning sessions never learn the topic | server.go:909-915 |
| Frame vocabulary: message/status/prompt/info/error/clear/login/logout/joined/left/focus/userjoin/userleave/resume/pong; Outbound.Data is map[string]string; additive keys have shipped successfully (Sev 090, Reason 094) | server.go:33-51 |
| Unknown frame types are SILENTLY DROPPED by the client (`handlers[obj.Type]` miss, no else) — new-type carriers are mixed-version hostile | scripts.js:1049 |
| ALERT_POLICY table (091): class-keyed; system-info/presence = no dot/bump/notify, polite; chat = bump+notify; error:alert/error:notice as landed | scripts.js:683-699 |
| appendLine(kind) apply-point: kind selects the policy row; unknown falls back to system-info | scripts.js:724-732 |
| Client tab lifecycle: room tabs created on `joined`, removed on own `left`; inactive panels keep DOM + scroll (display:none); tab reopening happens only via rejoin — there is no close-without-leave for room tabs (× and Leave both send /part) | scripts.js:135-235 |
| Severity doctrine (090): severity grows only when a feature's UX argues; caution still reserved, still unpopulated | server.go:227-243 |
| Info routing precedent (080): a Room key on an info frame routes it to the room tab and is skipped as a line key | scripts.js:853-862 |
| Normalization: topics single-line (\r/\n → space), ≤160 runes, enforced at set time; single-line rendering is guaranteed server-side | cmd_topic.go:83-89 |
| Tablist a11y floor: no focusable named control inside nav[role=tablist] (flag (a), still binding); axe zero stands | scripts.js:149-156; brief constraint |
| C1 verdict: textContent-only rendering; CSSOM style writes OK; CSP 'self' live | brief constraint |

Note on the brief: it describes topics as "durable, topics map in the
store" and cites FG-D's hub-topics as current — the tree has moved (092
moved topics to the store; Hub.topics is gone). The spec builds on the
DURABLE reality; the "survives restart" fact strengthens several rulings
below.

## 1. Q1 — Header anatomy

**Verdict: a per-panel structural strip at the top of every room panel —
present whenever the panel exists, showing either the topic text or a
discreet empty-state marker. Never collapsible, never popup.**

### Placement and DOM

Inside `.tab-panel`, ABOVE the message log — after the Leave button, before
the log: the first thing the eye hits, the last thing the flow scrolls.
(Above Leave avoids implying the header belongs to the Leave control; the
Leave button stays flush top-right as landed in 089.)

```
panel (section role=tabpanel)
├── .leave-btn            (089, unchanged)
├── .topic-header         (NEW — one per panel, present always)
└── .msg-log              (unchanged)
```

The header is PANEL FURNITURE, not a message, not a control: `role="note"`
or plain div with an aria-label? — **plain `div` with class
`topic-header`**; its content is static text the panel already names.
Rationale for no ARIA role: the topic is supplementary metadata, not a
landmark; adding a landmark/role for every room inflates the SR's
navigation list for no reading gain. The aria LABELLED structure already
exists (panel aria-labelledby → tab name).

### Visibility rules (owner decision flagged)

Three candidates considered; the recommendation is the middle:

| Option | Behaviour | Assessment |
|---|---|---|
| Hidden when empty | Row absent until a topic is set | Cheap, but "sitting wondering" persists in fresh rooms: an EMPTY header teaches nothing, and the sudden appearance/disappearance of a strip causes a small layout shift each transition. |
| Always visible with explicit empty state ("No topic set") | Constant row height, no shift, ambient affordance invites setting one | RECOMMENDED: the constant row IS the ambient awareness the owner asked for; the empty state doubles as the invitation. |
| Collapsible when empty | Chevron/summary expander | A control inside the panel (fine re tablist) but a new interactive for zero reading value; rejected as UI weight. |

Layout shift accounting: with the row ALWAYS present the panel layout is
stable across set/clear events (text swaps, geometry does not). One-line
clamp (`white-space: nowrap; overflow: hidden; text-overflow: ellipsis`)
keeps 160 runes from stacking — the full text stays available via the
existing title-attr tooltip (decorative duplication, non-exclusive) and
bare /topic (unchanged).

### Styling tier

Matches the Q5 auto-theme system: neutral chrome tokens only — `--fg-2`
on `--bg-1`, `--fs-meta`, hairline `--border` bottom edge. NO author/accent
colour (the topic is furniture, not a speaker); NO danger (never alarming).
Same token discipline as .leave-btn (styles.css:356-364) — the axe
contrast floor carries over by construction.

### Accessibility — live-region behaviour on change (OWNER DECISION FLAGGED)

The header is NOT an aria-live region. Ruling: topic changes announce via
the EXISTING system line ("Topic: … — set by …"), which lands in the room
log's live region (polite, active panel). Announcing twice (header + log)
for one event is SR spam; the header is a READING surface, the log is the
ANNOUNCING surface. The header updates silently (text swap; polite log
line carries the change to SR users seconds earlier — no race, both the
same event).

Flag for owner: if you want the header itself to announce (e.g. for SR
users who scrolled far away from the log, or header-focused reading),
`role="status"` (implicit polite) on the header is the mechanism — one
attribute, but a DOUBLE announcement on every set/clear. Default: NO.

## 2. Q2 — Population matrix

**Principle: one wire event = one hydration path; the header consumes the
room tab's topic state, set by whichever frame arrives. Four paths, no
new population logic per path.**

| Path | Trigger | Mechanism | Status |
|---|---|---|---|
| Initial /join | set topic exists | EXISTING system line "Topic: <text>" (Room-tagged) → client ALSO parses it into the header | preserve wire, extend client |
| Live change | /topic set/clear | EXISTING room-wide system lines → same parse | preserve wire, extend client |
| /topic bare query | user asks | info frame GAINS a Room key (routing fold-in, §4) → sets header + renders the usual info line | extend server (additive), extend client |
| RESUME | per-room restore | NEW: server emits the topic alongside the rejoin — see wire §3 | new emission (additive) |

The parse rule (client): a `message Kind:"system"` frame whose text begins
`"Topic: "` updates the header of the Room-tagged panel, THEN renders as
today. This is the one coupling point; the copy is server-owned (both the
greeting and the broadcast use the same "Topic: " prefix today — verified),
so the coupling is stable. Prefix-parsing a system line is a small
compromise (copy-coupled); the alternative is a dedicated frame for every
population path, which §3 rejects for two of the four paths.

Edge: "Topic: " appearing as the FIRST WORDS of a user-chosen topic — a
topic set to "Topic: hello" renders "Topic: Topic: hello" in the greeting
path today (pre-existing cosmetic quirk, unchanged); the header parse
takes the attribution-stripped remainder after the FIRST occurrence,
matching the greeting's own composition (greeting prepends "Topic: " to
the stored text, so the header's stored value = text after the first
"Topic: ", minus the set-broadcast's " — set by <name>" attribution —
owner-approved 23 Dec, task 122; greetings carry no suffix). The
quirk is invisible in the header path either way; noted, not fixed here.

### The resume gap (REQUIRED closure)

Returning sessions rejoin via handleResume; each rejoined room emits
`joined` + `userjoin` (server.go:909-915) but never the topic. Closure
rides the SAME loop: for each rejoined room with a set topic, emit the
topic hydration frame immediately AFTER the joined ack (wire position
matches the /join greeting's position — after ack, before userjoin's
neighbors matter not). Candidate emission forms compared in §3; the
chosen one is additive and mixed-version safe both directions.

Result: every path that puts a room tab on the screen leaves the header
truthful. No path requires the client to remember topic state across a
disconnect (the tab DOM persists across resume with live tabs — the
header, like the log, keeps its stale text until the fresh hydration
lands; if the topic changed while away, the hydration frame CORRECTS it —
correct-by-refresh, no diffing).

## 3. Q3 — Wire design (doctrine note)

**Verdict: NO new frame type. Two additive mechanisms: (a) a `Topic` key
on the resume path and the /topic query info frame, (b) system-line
parsing for the greeting and live-change paths (already shipped shapes).**

Options weighed, doctrine cost stated:

| Carrier | Mixed-version | Doctrine cost | Verdict |
|---|---|---|---|
| (a) New outbound type `topic` | STALE CLIENTS DROP IT silently (scripts.js:1049 miss) — a resume one deploy ahead of its renderer hydrates nothing; header empty until next /join. Same risk class 090 §2.B rejected | A new type ALSO begs its own ALERT_POLICY row and its own handler lifecycle for what is presentation-only metadata | REJECTED |
| (b) Reuse message Kind:"system" (greeting + live change) | Already shipped, already routed, already classed system-info | Zero new wire surface; cost = the client parse-couples to the "Topic: " copy prefix | KEEP (2 of 4 paths) |
| (c) Additive keys: `Topic` on info frames (/topic query) and on the resume `joined` frame | Additive keys have shipped twice (Sev 090, Reason 094); old clients ignore; new servers + old clients = byte-identical today | Zero: no new type, no new policy row; the header reads a key off frames it already processes | ADOPT (remaining 2 paths) |

Chosen emission for RESUME: the per-room `joined` frame's Data gains
`Topic: <text>` when a topic is set (absent = no topic — same
absence-means-nothing discipline as Reason 094 and Sev 090). The client's
`joined` handler passes it to the header. Old cached clients ignore the
key (they render the joined line as today); new clients with old servers
never see the key (fresh join still greets via the system line). Both
mixed-version directions safe; nothing silently dropped.

Chosen emission for /topic bare query: the info frame gains `Room:
<target>` (the 080 routing precedent — info with Room routes into the
panel and Room is skipped as a line key) AND `Topic: <text>` when set.
The in-panel line then renders via the EXISTING info rendering
("Topic: <text>" as an info line in the room tab), and the handler's info
parse ALSO feeds the header (second parse site, see §4). The
"No topic set." response keeps Text (universal line, no Room needed — it
can stay Status or ride the room; ruling in §4).

One subtlety the design must name: the resume `joined`-key path and the
system-line parse path can BOTH fire for one room on a fresh join (greeting
emitted by /join handler; the joined ack could carry Topic if the same
shape were reused). Ruling: the joined ack DOES NOT gain Topic on the
/live /join path — only resume emits it (the /join path already has its
greeting; the joined+Topic key exists to fill the greeting-shaped hole in
resume, not to double-fire). One room, one hydrating event per surface
transition; the header's last-write-wins is harmless if both ever fire,
but the server emits exactly one.

## 4. Q4 — Interaction with /topic command UX

**Verdict: the bare query KEEPS the command (read remains useful for
copying, verifying, SR navigability) but its OUTPUT routing folds into
this engagement; the header does not obsolete anything.**

- Keep /topic bare: it is a command-console idiom; removing read affordance
  to force header reading reverses the restraint precedent (click-to-join
  stayed deferred for the same reason — command-driven is the product
  identity).
- Repoint: NO. The query does not scroll/highlight the header (a
  header-highlight animation is UI weight for a read that already works;
  the header is always on-screen anyway — nothing to scroll to).
- In-room routing of query output STILL MATTERS: with the header present
  the answer is ambient, but the info line remains the transcript record
  (the log is a transcript; /who precedent — query answers belong in the
  flow where the question was asked). With the Room key added (§3c), a
  bare /topic asked while a room tab is active lands its answer in THAT
  room's tab, ending today's "answer appears in Status, far from where I
  asked" seam the owner flagged in the motivation. This is the fold-in the
  brief pre-approved.
- The "No topic set." response: keep as info `{Text: "No topic set."}`,
  ADD `Room: <target>` for routing consistency (the answer belongs where
  the question was asked); it does NOT touch the header (there is nothing
  to clear that the empty state does not already show — header empty-state
  handles it).
- Set/clear feedback: unchanged (broadcast system line, which now also
  updates the header via the parse path). The actor's OWN confirmation
  remains the room-wide line (already delivered to the actor — Broadcast
  includes sender).

## 5. Q5 — Edge cases

| Edge | Ruling |
|---|---|
| Empty topic, header display | Explicit empty state: subtle placeholder text "No topic set" (fg-2, not italic-dramatic) — always-visible row per §1. NOT hidden: constant geometry, ambient invitation. JOIN greeting stays silent when empty (unchanged server behaviour; the placeholder needs no wire event). |
| Empty topic at RESUME | joined ack WITHOUT Topic key → header shows the empty state. Consistent both paths. |
| 160-rune topic | one-line clamp + ellipsis (CSS); full text via native title attr (decorative duplication) and bare /topic. No truncation machinery server-side (cap is enforced at set). |
| Topic text containing "Topic: " prefix | header parse takes the remainder after the FIRST "Topic: " — mirrors the greeting's composition. Cosmetic quirk in log lines pre-exists; unchanged. |
| Room tab lifecycle | Tabs exist ONLY while a member (close = /part; reopen = rejoin = fresh hydration path). No closed-but-live-tab state exists, so no stale-header regime beyond the resume-correction case (§2, corrected on hydration). |
| Resume with live tabs (page kept DOM) | Header may hold STALE text (topic changed while away). Hydration frame lands with the rejoin and corrects it. Correct-by-refresh; no client diffing, no timestamp machinery. |
| Topic changes while a tab is INACTIVE | system line routes to the (existing, DOM-kept) panel; parse updates the silent header. No bump, no dot, no notification (system-info class — unchanged). |
| History PARKED | The header shows CURRENT state, not backlog — it implies nothing about message history. No replay interplay: the header never renders lines, never counts, never alerts. |
| Multiple rooms, different topics | Per-panel headers keyed by the room tab (panel-scoped state on the tab rec, like badge/unread). No shared/global state. |
| Guest-created rooms (roleless, any-member topic) | Header behaviour IDENTICAL (reading is universal; population paths are role-blind). No interaction with 093's op gate. |
| Crafted Room tag on client-sent... N/A | Header updates only on SERVER frames carrying Room the server emitted; client-authored sends never fabricate one. The parse is fed by the same trust boundary every rendered line already passes. |
| Cached old client + new server | No keys it doesn't ignore; greeting/broadcast system lines unchanged; header simply absent (element never created). Byte-identical today. No regression. |
| New client + old server | joined carries no Topic key → empty state; greeting/broadcast lines still parse (server copy unchanged) → live change and fresh-join hydration work; resume stays gapped until server catches up (graceful: empty header, not wrong header). |

## 6. Scope discipline

Design sits AROUND landed doctrine: no severity change (system-info
class absorbs everything here; caution stays reserved), ALERT_POLICY
untouched, no new appendLine kinds, tab system untouched (headers are
panel children, not tabs), chat rendering untouched, textContent-only
respect (header text via createTextNode/textContent; CSSOM-free; no
inline styles), no new controls (nothing focusable added; tablist floor
unthreatened; axe zero expected to hold).

## 7. Implementation outline (for PLANNER distillation; file paths advisory)

1. NAME: topic-header-wire
   SCOPE: internal/core — server.go handleResume: per-rejoined-room joined
   Data gains Topic when set (store.GetTopic); cmd_topic.go bare-query info
   frames gain Room (+ Topic when set, replacing the {Text}/{Topic} pair
   shape ONLY by adding keys — "No topic set." keeps its Text form). No
   greeting/broadcast copy changes.
   DONE: resume joined frames carry Topic iff set; bare /topic routes
   in-room via Room key; all other emissions byte-identical; wire tests
   assert the new keys; dev gates pass.
2. NAME: topic-header-client
   SCOPE: public/scripts.js — tab rec gains topicHeader element (§1 anatomy)
   created in ensureRoomTab; join/resume greeting + broadcast system-line
   parse path ("Topic: " prefix → header update); joined-Topic key path;
   info-handler Topic-key path; styles.css .topic-header block (neutral
   tokens, one-line clamp, empty-state style).
   DONE: all four population paths leave the header truthful (join, live
   change, in-room query, resume); empty state renders; axe zero; textContent
   only; no live-region on the header (owner did not elect role="status").

Sequencing: 1 then 2 (2's resume path depends on 1's key). Either alone
ships safe (§5 mixed-version rows). Only patch-series compatible; no
deploy coupling to pending work.

## 8. Owner decisions flagged (do not default silently)

1. Header visibility when empty: ALWAYS-VISIBLE placeholder (recommended)
   vs. hidden-until-set vs. collapsible — explicit pick wanted (§1).
2. aria-live on the header: NONE (recommended — log line announces the
   change) vs. role="status" double-announcement — explicit pick wanted (§1).
3. Confirm the resume-shape ruling: Topic on the resume joined frame ONLY
   (live /join keeps greeting-only, no double-fire) — or prefer the
   greeting system line emitted on resume TOO (one more log line per
   restored room; the header key avoids that noise)? (§3)
