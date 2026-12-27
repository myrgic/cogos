---
type: rfc-draft
slug: rfc-stage-into-the-kernel
title: "Stage into the kernel: finish the strangler, retire stage-python"
status: draft
scope: "Design and cutover plan. No code or live config changes in this document."
relates:
  - "docs/rfc-drafts/stage-route-inventory-2026-12-09.md"   # phase 0a, route inventory
  - "docs/rfc-drafts/stage-loop-fate-table-2026-12-09.md"   # phase 0b, loop fate table
  - "RFC: Consolidated MCP Transport on Kernel Daemon"
  - "RFC: Rooms as declared resources"   # cog workspace, widgets-in-slots vocabulary
  - "Stage into the kernel campaign (2026-10-15)"   # cogdoc; rulings R4, R5, R11, R14, R16, R17, R18; observable O13
  - "Stage kernel constellation review (2026-11-04)"   # cogdoc; topology, supervisors, laptop-node settings
sections:
  - "1. Summary"
  - "2. Motivation and definition of done"
  - "3. What already exists"
  - "4. Options considered"
  - "5. Design"
  - "6. Surface map"
  - "7. Loop and group fates"
  - "8. State during the overlap"
  - "9. MCP connector continuity"
  - "10. Cutover phases and gates"
  - "11. Risks"
  - "12. Recording the migration"
  - "13. Open questions for review"
  - "14. Sources"
---

# RFC draft: Stage into the kernel

> Source plan: the migration map Chaz and Duet wrote on 2026-12-08 (a Claude Doc, "Stage into the kernel: migration map"). This RFC restates it for review. Per Chaz (2026-12-08), RFCs of this size are posted to the Commons room for every seat's read before work starts, so this draft is meant to be argued with. Where this file and the map disagree, this file is the one under review.

## 1. Summary

Build on the kernel, finish the strangler that the October campaign half built, and flip `stage.myrgic.com` last. No fresh Go module and no single hot swap.

- The kernel already owns keys, rooms, boards, OAuth, runs and an MCP endpoint, and its `stage_ui` listener (`internal/engine/serve_stage_ui.go`) already fronts `stage.myrgic.com`, proxying what it does not own to `stage.py`.
- The remaining Stage moves into the kernel one route group at a time, then one room at a time. A group moves by adding it to the listener's owned prefixes; a room moves by an ownership record the kernel keeps (§8). Rolling back a stateless group is removing the prefix again; rolling back a stateful one also exports its state back (§10).
- Three pieces of the seam are missing today and are phase 0 work (§5.1): the listener answers every owned prefix with a 502 and cannot yet hand it to a kernel handler, its config is read once at kernel start, so every flip would be a restart, and its config is not declared in the node's HCL.
- stage-python stays warm behind the listener as the fallback until nothing routes to it, then retires.

## 2. Motivation and definition of done

**Done means Python gone** (Chaz, 2026-12-08). This reopens the campaign's O13 ("Python Stage gone") in place of the 2026-10-16 "lean finish" ruling (R14), which had defined done as "Python Stage holds no authority" and parked presentation, the pad socket, voice and Discord in Python.

What leaves the Stage and where it goes:

| Part | Goes to |
|---|---|
| Stage core: rooms UI, history, presence, pad socket, boards, work threads, MCP tools, push | The kernel, as a Stage module beside the kernel's UI server |
| Voice and ear (`/hear`, `/ear`, `/vad`, `/voicetest`, the speak tools) | mod3, Chaz's Python service for models and modalities. The speak tools keep their names and call mod3. |
| Discord (bridge, poll loop, pending items, the REST skill, the kernel HCL provider) | One CogOS Discord plugin (§6.2) |
| Review scripts | Stay Python, as standalone workflow actions outside the Stage |

Two new requirements ride along with the port because the move is the moment to build them, not afterwards:

- **A needs-you inbox** (Chaz, 2026-12-08: today's approval flow makes the messages that need him hard to find among everything else). See §6.3.
- **One connector.** Stage tools and UI tools share the kernel's one `/mcp` (§9).

## 3. What already exists

The October "Stage into the kernel" campaign put a strangler seam in the kernel and moved authority across, then stopped by ruling.

| Piece | Where | State (cogos `aaec704`, re-read 2026-12-09 at `144eaf0`) |
|---|---|---|
| `stage_ui` listener | `serve_stage_ui.go` (campaign O4) | Built. Configured by a `stage_ui:` block in `kernel.yaml`, read once at start. Listens on :7873, proxies to `stage.py` on :7872, serves static prefixes from disk. Every path under an owned prefix that is not a static file returns 502. Apart from its own stats and supervisor routes and the public OAuth paths it serves in process, the listener has no route to kernel handlers, which live on the main listener. |
| Share keys | `/v1/stage/keys/*` (`serve_share_links.go`), key resolution in `serve_stage_ui_keys.go` | Built: import, mint, resolve, list, revoke, shadow. The listener runs `keys: enforce`. |
| Local auth | `stage:local` grant naming actor chaz (lean-plan L2) | Built. `/local/*` needs a grant. |
| Rooms and boards | `/v1/rooms` (P4 plan, R4) | Built and kernel-signed. Python writes kernel-first only behind `STAGE_BOARD_KERNEL=1`, off by default. |
| Work threads as runs | `/v1/runs` (P5 plan, O10) | Built. Python's use is behind `STAGE_RUNS_KERNEL`, off on the node. |
| OAuth server | `/.well-known/*`, authorize, token, introspect | Built. Python's `/mcp` gate introspects against it. |
| Supervision | `stage_ui_supervisor.go` (L5) | Built, but a watchdog timer and a separate supervisor unit also restart `stage.py`. |
| UI server | `ui/dashboard`, `ui/canvas`, `serve_ui_artifacts.go` | Built, served on both kernels, used by nobody today (§5.2). |
| Module fate list | stage-python `docs/specs/module-fate.md` (O3) | Written. |

## 4. Options considered

| Option | Cost | Risk | Verdict |
|---|---|---|---|
| Build on the kernel, strangle by route group | Port the remaining groups one at a time | A slow tail for the pad socket and MCP tools | **Recommended** |
| Fresh standalone Go module (`stage-go`) | Rebuild keys, rooms, OAuth, runs and MCP a second time, or call them over HTTP | A second service holding authority again, undoing the October work | No |
| Hot swap in one cutover | Port everything before anything ships | No rollback smaller than the whole Stage; days of drift between two code bases | No |

## 5. Design

### 5.1 One authority, in process

New Stage code lives inside the kernel and calls rooms, keys, runs and OAuth in process rather than over the network. The seam fails loudly (an owned path with no kernel handler is a 502, never a silent fall-through to Python).

Three changes to the seam come first, in phase 0, because the strangler cannot flip anything without them:

1. **Owned prefixes dispatch to kernel handlers.** Today `serve_stage_ui.go` answers every owned path with 502; kernel handlers are mounted only on the main mux (`serve.go`). The listener gets its own mux for Stage handlers, and an owned prefix is served from it, with the 502 kept for an owned path that mux does not match. That mux sits behind the listener's existing guard and key and local-auth checks, plus the per-caller authorization in §9, never bare: the main listener's grant middleware and CORS do not apply to it, so the Stage mux needs its own.
2. **Flips without a restart.** `stage_ui` is read once at `startStageUI`, so today a flip or a rollback means a kernel restart, which drops every websocket tunnelled through :7873. The owned-prefix list and the room ownership record (§8) become reloadable at run time, swapped atomically, so a flip touches only the group or room it names.
3. **Declared, not hand-written.** `stage_ui` lives in `kernel.yaml` today and nothing declares it in HCL. It moves into the node's HCL declaration and is reconciled, per the standing rule "declare, commit, reconcile". Room ownership is not config: it is kernel state with its own audit log (§8), so share keys never land in a committed file.

### 5.2 The kernel's UI server is the base; the Stage is a module beside it

The kernel's UI server was the first attempt at what the Stage became. It becomes the MCP App endpoint, and the Stage arrives as its own module next to it.

| Piece | Today | After |
|---|---|---|
| `ui/dashboard` (`GET /`), `ui/canvas` (`GET /canvas`) | One Go package per surface, HTML embedded, mounted in `serve.go` | Prior art for Stage pages; parts fold into the Stage view or retire |
| `GET /ui/{name}/`, `GET /v1/ui/artifacts` | Read-only rooted file serving from the workspace `ui/` folder | The MCP App endpoint: serves `ui://` resources and app pages to ChatGPT and Claude |
| Stage module | Does not exist; the seam is `serve_stage_ui.go` | Its own package (for example `ui/stage` for pages, Stage handlers in `internal/engine`) owning the rooms UI, pad socket and Stage tools, mounted beside the UI server |

Read live on 2026-12-08: both kernels answer `/`, `/canvas` and `/v1/ui/artifacts`, but no person, seat or stage-python uses those pages; the kernel's MCP server has only `cogos://` and `cog://` resources, so adding `ui://` resources conflicts with nothing. This keeps the UI package convention (each surface is its own package, `serve.go` only mounts it) and lets the UI artifacts redesign and this RFC move on the same base.

**Phase 0 check, done 2026-12-09:** the kernel's MCP SDK (`github.com/modelcontextprotocol/go-sdk` v1.5.0) carries a free-form `_meta` on `Tool`, `Resource`, `ResourceContents` and `CallToolResult`, `mimeType` on resources and contents, and an `Extensions` map on both client and server capabilities. That is everything MCP Apps needs (a tool's `_meta` pointing at its `ui://` resource, an HTML resource with its own MIME type, and extension negotiation), so phase 4 needs no SDK fork.

## 6. Surface map

Counts come from the phase 0a inventory (`stage-route-inventory-2026-12-09.md`, measured at `deploy/live-rook-ctx` `71766f0`): **169 HTTP routes, 6 websockets, 54 `/local/*` rows, 28 MCP tools on the connector and 9 on the voice server.** Groups are listed in the order they should move.

| Route group in stage-python | Kernel today | Gap |
|---|---|---|
| Static UI: `/sw.js`, `/app-icons`, `/app.webmanifest`, `/start`, `/themes`, `/dashboard/*`, `/w/{wid}/*` | `stage_ui` static prefixes | Small: list the prefixes, serve from the UI repo checkout |
| Avatar packs `/avatar-pack/{pack}/*` | Static serving | Small; keep `no-cache` on `pack.json` |
| Keys and pairing: `/pair`, `/pair/{code}`, `/local/pair`, `/local/devices`, `/device/*` | `/v1/stage/keys/*`, identity grants | Medium: pairing codes and device labels have no kernel verb yet |
| OAuth and CIMD: client metadata docs, `/local/oauth-consent` | Kernel AS | Medium: CIMD documents and the consent page still render in Python |
| Boards: `board.json`, `/local/rooms/{rid}/board`, `checklist` | `/v1/rooms/{room}/board` | Small: turn on kernel-first, then serve reads from the kernel |
| Rooms list and lifecycle: `/local/rooms`, close, members, rename | `/v1/rooms` list, create; `archive` is a read | Small to medium: close, members and rename need kernel ops |
| Work threads: `/local/rooms/{rid}/work`, worker end, notes, workers | `/v1/runs` plus events, steer, cancel | Medium: flip `STAGE_RUNS_KERNEL`, map worker notes to run events |
| History and presence: post, say, heartbeat, bubble, people/presence | `/v1/rooms/{room}/entries` | Large: one rooms file holds every room today (42.6 MB, 135 rooms), plus a 97.7 MB pad event log; presence has no kernel home |
| Pad websocket `/r/{key}/ws/pad` | None (P4 plan's O8, not built) | Large: the socket every browser holds; needs a Go hub over the room log |
| MCP: `/mcp`, `/mcp-connector/{key}`, tools, `ui://stage/view/v1`, events/subscribe | Kernel `/mcp` with its own catalog | Large: port the tools and app resources, keep path and issuer |
| Inference proxy `/connector/inference/v1/*` | `/v1/chat/completions` | Small: route through, map per-caller keys to grants |
| Voice and ear | `/v1/audio/speech`, `/v1/voices` | Moves to mod3, not the kernel. The voice server's other MCP tools (`board`, `deck`, `artifact`, `show`, `agents`, `room_prefs`) are Stage tools, not voice: they join the kernel's Stage tools in phase 4 |
| Canvases, decks, layouts, surfaces, art, artifacts, settings | `/v1/ui/artifacts` | Medium: fold into the UI artifacts redesign rather than port one by one |
| Studio, Oscine bridge, MonEngine, oracles, JevLab, energy | Bus `/v1/bus/studio/*` for studio | All move into the kernel (Chaz, 2026-12-09); energy becomes a UI artifact |
| Push `/push/*`, `/local/push` | None | Medium: web push subscriptions, VAPID key by name |
| Discord | Kernel Discord provider (HCL) | Folds into one CogOS Discord plugin (§6.2) |
| New: needs-you inbox | Approvals ledger and the notification plan; no cross-room view | Medium; a requirement, not a port. Lands in phase 3, before Home moves |

### 6.1 Loops

Beside the routes, `stage.py`'s lifespan runs 22 always-running pieces and 6 per-request subsystems (phase 0b). None may be left running in Python unnoticed; §7 gives every one a fate.

### 6.2 Discord becomes one CogOS plugin

Chaz, 2026-12-08: pull all Discord functionality into one CogOS Discord plugin with two halves, so the uncertainty stays inside one component. It replaces both of today's bases rather than picking one.

| Today | Goes to |
|---|---|
| Kernel `internal/providers/discord`: HCL config, fetch, plan, apply for channels, roles and forums; no message reading; the live WSL kernel holds no Discord token | The declarative half: observe and reconcile the server's state, and feed what it observes into the observatory's ingest. `SourceDiscord` exists in `internal/engine/ingest.go`; the conversations pipeline (`internal/conversations`, `cogos.observatory.conversations/v0.1`) has no Discord source yet, so the plugin adds one |
| Cog's discord-rest-direct skill (a Hermes profile skill, not in any repo): `read()` by REST GET, `mutate()` for posts, edits, threads and pins, a guild planner for structural changes | The imperative half: the same verbs as kernel calls and tools, one place for every send |
| `stage.py`'s Discord bridge and poll loop, which import the skill | The plugin's observer and sender; no Discord code left in the Stage |
| `approval_hold.py` treats a Discord post as a mutating action | The approval gate moves with the imperative half |

To settle inside the plugin before phase 5:

- **One token, declared.** The plugin names its bot token in the node's HCL declaration and reads it by name. Today the skill reads it from a profile file.
- **A second bot on the laptop node.** The skill can switch to an admin bot on the laptop node for permissions the Cog bot lacks. The main node must not depend on the laptop node (Chaz, 2026-12-06), so either the Cog bot gets those permissions or the admin bot is optional.
- **How it hears messages.** Nothing reads Discord by gateway today; the Stage polls. The observer picks poll or gateway once, inside the plugin.
- **Snapshots.** The skill snapshots before every write. With the declarative half holding server state, whether a write still needs its own snapshot is a plugin design point.
- **Into git.** The skill lives only in a profile and two worktrees, so its behaviour is pinned from that copy before it is ported.

### 6.3 The needs-you inbox

The kernel Stage gets one view across rooms that pulls approvals, questions to Chaz and FOR CHAZ items out of the room flow, with counts and a link back to each item in its room. It reads from the same source as the notification plan's push, so the badge and the phone agree, and it follows the seat-as-territory rule: only real blockers land in his corner; everything else stays on the owning seat. It ships in phase 3, before the Home room moves, so the room where approvals pile up today moves onto it rather than onto a port of today's flow.

## 7. Loop and group fates

Phase 0b (`stage-loop-fate-table-2026-12-09.md`) listed 28 loops and subsystems: 3 MOVE, 2 RETIRE, 3 STAY-PARKED and 20 UNRULED under the campaign's rulings. **Chaz, 2026-12-09, as recorded in the migration map:** every row now has a fate. He took the recommended pick on all 20 open rows and ruled that the three rows the table had parked in Python (Discord poll, pending items, Oscine bridge) move too, replacing the October campaign's parking of Discord and presentation. Result: **23 move, 5 retire, nothing stays in Python.**

| # | Part | Fate | How it lands |
|---|---|---|---|
| 4 | Approval hold expiry | Move | Kernel owns it; an expired hold stays a deny, never an approve |
| 3 | YOLO expiry | Move | Kernel owns it; on any doubt it fails safe to off |
| 9 | Session end of life | Move | One kernel owner for session leases, release and detach |
| 17 | Idle session detach | Move | Same kernel owner as row 9 |
| 22 | Stage MCP connector | Move | Folds into the kernel's one `/mcp`; cutover coordinated with Chaz |
| 7 | Managed lanes | Move | Becomes a kernel run |
| 8 | Board dispatch backstop | Move | Becomes a kernel reconciler |
| 11 | Heartbeat and pointer check | Move | Runs on the shared scheduler, no separate timer |
| 15 | Model catalog refresh | Move | Kernel |
| 16 | Model fix-up at start | Move | Kernel, closes with row 15 |
| 23 | Studio proxy and revoke watch | Move | Kernel |
| 13 | Usage warnings | Move | Kernel; still warning only, never a cutoff |
| 19 | Repo board view | Move | Becomes a GitHub observer |
| 25 | MonEngine packs | Move | With the first code slice (static UI and avatar packs) |
| 26 | Oracles | Move | As kernel routes |
| 27 | JevLab runs | Move | Its inference passes through the kernel |
| 28 | Energy dashboard | Move | With the first slice, as a UI artifact on the kernel's UI server, not a Stage page |
| 1 | Discord poll | Move | Into the one CogOS Discord plugin |
| 14 | Pending items | Move | Into the one CogOS Discord plugin |
| 24 | Oscine bridge | Move | Kernel |
| 6 | Worker stage | Move | Already ruled: runs are the one primitive |
| 20 | Keys sync | Move | Already ruled: Stage credentials go to the kernel |
| 21 | Board boot import | Move | Already ruled: boards live on the kernel |
| 2 | Workspace field mirror | Retire | Rooms read the observatory instead |
| 5 | Cog elsewhere panel | Retire | Reads the observatory instead. The 0b table read this loop's code only partly, so confirm it holds no other duty before it is switched off |
| 12 | Cog status widget push | Retire | The widget reads the kernel |
| 10 | Delegation delivery | Retire | Already ruled: private readers retire |
| 18 | Front door watch | Retire | Already ruled (campaign Q9), on its replacement |

**The first five rows carry the most risk.** Each guards a permission or a session, so each needs a test that the kernel version fails safe (deny, off, lease kept) before the Python loop is switched off. Those tests are written before the code they test.

## 8. State during the overlap

Only one side writes each kind of state at any time; the other side reads it or proxies to it. That rule keeps the overlap safe without a sync job, but only if it is enforced rather than agreed:

- **An ownership record.** The kernel keeps one record of which side owns each room and each stateful group (approvals, push, boards), with a fencing number that rises on every flip. Python reads it (cached, short TTL) and refuses a write to anything the kernel owns; the kernel refuses a write to anything it does not own. Flips and rollbacks are writes to this record, logged with who and why.
- **A state moves with the code that writes it.** Approval hold expiry (loop row 4) moves in the same step as the approvals store, and YOLO expiry and session lifecycle (rows 3, 9, 17) move with the state they touch, so no store has a writer on each side.
- **Boards are the one exception today.** Kernel-first board writes are a dual write (Python writes after the kernel accepts). The boards step ends the dual write by making Python a reader of the kernel board.
- **Rollback after a stateful flip exports back.** Once the kernel has written a room, approvals or push data, removing ownership would leave Python stale. Each stateful flip ships with a reverse export (kernel log tail back into Python's store, checked by count and last id) that runs before ownership returns to Python.

| State | Lives today (2026-12-08 inventory) | Moves to | How | Writer during overlap |
|---|---|---|---|---|
| Boards | Inside the rooms file; kernel mirror off | Kernel room board | Turn on kernel-first, run board-check until both match, then serve reads from the kernel | Kernel first; Python refuses a write the kernel refuses |
| History lines | One 42.6 MB rooms file, 135 rooms (99 open), biggest room 6.3 MB | Kernel room entries log | One import per room, checked by count and last id, then Python appends through the kernel | Python until its room flips, then kernel |
| Pad events | `pad-events.jsonl`, 97.7 MB | Kernel room log, or archived | Per event kind: replay what clients need, archive the rest | Whoever owns that room's pad socket |
| Presence and heartbeats | `heartbeats.json` (961 KB) and memory | Kernel, in memory, not logged | No migration; rebuilt from the next heartbeat | Owner of that room's pad socket |
| Sessions | Already in the kernel (59 managed) | Stays | Nothing to move | Kernel |
| Share keys and people | Kernel key store, synced (`STAGE_KEYS_SYNC=1`); about 140 connector bindings in Python (138 top-level entries counted 2026-12-09) | Kernel | Confirm counts match, then import the bindings | Kernel |
| Approvals | `approvals.jsonl`, 262 lines | Kernel ledger | One import, then append through the kernel | Python until the approvals group flips |
| OAuth grants and clients | Kernel AS | Stays | Nothing | Kernel |
| Uploads and media | uploads 696 MB, artifacts 38 MB, decks 26 MB, canvases 19 MB, oracles 48 MB, shots 13 MB | Kernel-served blob store or the UI repo | Copy by hash, compare checksum lists, serve the same paths | Read only during the window |
| Avatar packs | 10 files, 6 MB | UI repo checkout the kernel serves | Copy by hash | Read only during the window |
| Push subscriptions | Python store | Kernel | One import; VAPID key named in the vault, never copied by value | Python until the push group flips |
| Secrets and tokens | Vault entries named in the node declaration | Same names | Referenced by name and fingerprint only | Not written during cutover |

A room moves as a unit: freeze its writes for a few seconds, import its tail into the kernel log, set the room's owner to the kernel in the ownership record, which moves its pad socket and its `/r/{key}` and `/k/{key}` paths, then reopen. Rooms already on the kernel and rooms still on Python run side by side, since each room has exactly one writer.

## 9. MCP connector continuity

ChatGPT and Claude clients keep working without being re-added as long as four things stay the same:

- **Hostname:** `stage.myrgic.com` stays on the same Cloudflare tunnel; the kernel already answers it on :7873.
- **Path:** `/mcp` (OAuth bearer) and `/mcp-connector/{key}` (share key) keep their paths. The kernel serves them first in shadow, then as owned prefixes.
- **Issuer and resource:** the kernel is already the authorization server and the resource is issuer plus `/mcp`, so tokens clients hold today stay valid.
- **Tool contract:** the connector's tools keep their names, argument names and result shapes (`stage_sync`, `post_message`, `read_board` and the rest), and `ui://stage/view/v1` keeps its URI. The phase 0a inventory is the frozen list.

**Proof before the flip:** run the kernel's MCP on the second hostname, point a test seat at it, and replay a recorded session of each tool against both. Results must match field for field. MCP events subscriptions are empty today, so there are no subscribers to carry over.

The second hostname cannot prove token continuity on its own: the listener's host guard accepts one `public_host` (`newStageGuard`), and the OAuth issuer falls back to that host when `oauth.issuer` is unset (`serve_oauth.go`). Token continuity gets its own check: phase 1 extends the guard to accept a list of hosts, `oauth.issuer` stays pinned to `stage.myrgic.com` on both hostnames, and a token held by a real seat today is introspected by the kernel before the flip.

**One endpoint, scoped by caller.** The Stage tools join the kernel's own `/mcp`. The UI tools and the app resource that the UI artifacts redesign plans for the same endpoint (`ui_list`, `ui_open`, `ui_data`, `a2ui_action`, `ui_refresh`, `ui://cogos/app/v1`) are not in the kernel yet; today its MCP server has only `cogos://` and `cog://` resources. In phase 4, `stage.myrgic.com`'s `/mcp` and `/mcp-connector/{key}` become owned prefixes the listener hands to that endpoint. `ui://stage/view/v1` stays served as an alias until no seat asks for it, because tool results saved in old conversations still point at it.

That endpoint today sits on the kernel's main port behind the grant middleware (`serve_grant_auth.go`), which gates `/mcp` on every method and requires the `write` scope. The gate is coarse: any caller with a write grant gets the whole catalog, including operator tools such as `cog_write_config`, `cog_rollback_config`, `cog_read_file`, `cog_write_cogdoc` and `cog_dispatch_to_harness`; and it takes kernel grants, not the OAuth tokens and share keys external seats hold. Handing `stage.myrgic.com`'s `/mcp` to it would either lock every seat out or, if their credentials were mapped to a write grant, put those tools in front of every external seat. So the kernel's MCP catalog is filtered per caller: the OAuth or share-key principal resolved by the listener picks a tool set, external seats see only the Stage and UI tools their grant names, and an operator tool is never listed for a caller that came in through the public listener. It lands before any kernel MCP is reachable from a public hostname, so it gates the phase 1 shadow, with a test that lists the catalog as each kind of caller.

## 10. Cutover phases and gates

Once the phase 0 seam changes land (§5.1), every flip is a change to the owned-prefix list or the ownership record, reloaded without a restart, with its rollback written down before it starts. Until they land, a flip or a rollback is a kernel restart, so nothing flips before phase 0 exits. Every kernel PR goes through the blind review before merge. Nothing unreviewed goes live.

| Phase | Work | Exit gate |
|---|---|---|
| 0. Get ready | Route inventory (done, 0a); loop fates (done, 0b plus Chaz's 2026-12-09 ruling); SDK MCP Apps check (done, §5.2); the three seam changes in §5.1 (owned prefixes dispatch to kernel handlers, reload without restart, `stage_ui` declared in HCL); the ownership record (§8); settle the Stage access inventory and import every key the Stage honours into the kernel store, retiring keys sync (row 20); one restarter; pin the WSL kernel as the Stage host in the node declaration; MCP tool contract frozen; mod3 runs on the main node; Stage settings no longer point at the laptop node | One test group flips to a kernel handler and back with no restart; keys imported and counted; one restarter left; RFC reviewed in Commons |
| 1. Shadow on a second hostname | Per-caller MCP tool scoping (§9) and a multi-host guard land first; kernel Stage module serves on the second hostname beside production; replay tests; a pad-socket conformance test (recorded client frames replayed against both servers, plus a forced reconnect from the real client) | Static, MCP and pad replay match; the client is seen reconnecting |
| 2. Stateless groups | Static UI, avatar packs, MonEngine, energy (as a UI artifact), oracles, inference proxy (with JevLab's calls), boards with board boot import (row 21, ending the dual write), keys and pairing, OAuth pages; loops that touch none of the room state: model catalog (rows 15, 16), usage warnings (13), repo board view (19), studio proxy and Oscine bridge (23, 24) | Each group owned with no 502s for a quiet stretch |
| 3. Rooms, one at a time | History import, pad socket hub, presence, work threads as runs (rows 6, 7, 8), heartbeat and pointer check with the pad socket (row 11), approvals with hold expiry and YOLO expiry (rows 3, 4), session lifecycle (rows 9, 17), push, needs-you inbox; Home last | Every room on the kernel; count and last-id checks pass; fail-safe tests for rows 3, 4, 9, 17 pass; reverse export rehearsed on a test room before the first real room |
| 4. MCP, then flip | Token continuity check (§9); `/mcp` and `/mcp-connector/{key}` owned by that endpoint with the Stage connector (row 22); then the production route list flips | Every seat's connector works unchanged; no external caller sees an operator tool |
| 5. Retire Python | Voice and ear to mod3; Discord poll and pending items into the plugin (rows 1, 14); retire rows 2, 5, 10, 12, 18; stage-python stopped after a quiet week | Nothing routes to :7872 |

The second hostname is provisionally `stage-next.myrgic.com`; it needs a DNS entry on Chaz's Cloudflare account, not created yet. Dot's own MCP door is provisionally folded in after the main move, not during it.

## 11. Risks

| Risk | What it would do | Gate or fallback |
|---|---|---|
| Access inventory not settled | Carry an unexplained or stale key into the kernel's store as if sanctioned | Settle it in phase 0; every imported key is on the reviewed list |
| Kernel MCP exposed to external seats | Operator tools (config writes, file reads, harness dispatch) reachable through `stage.myrgic.com` | Per-caller tool scoping lands before any kernel MCP is reachable from a public hostname (§9, phase 1) |
| A flip restarts the kernel | Every tunnelled websocket drops, on every room, for each flip | Reload without restart is phase 0 work (§5.1); until it lands, nothing flips |
| Two writers on one store | Python writes a room or store the kernel already owns | The ownership record with fencing (§8); Python refuses writes it does not own |
| Pad socket drops on flip | Every open browser in that room disconnects | One room at a time, at a quiet hour; phase 1 checks that the client reconnects rather than assuming it |
| History import loses lines | A room's record is short | Count and last-id check per room before its socket flips; Python keeps its copy until retirement |
| Two restarters today (a watchdog timer that runs a restart script, and a supervisor unit; the kernel's own supervisor is built but not configured) | Both restart Python, or fight over the pidfile | Pick one before cutover; the kernel supervisor is the declared owner (L5) |
| Wrong kernel hosts the Stage (the node runs a WSL kernel and a Windows one) | Work lands on the wrong kernel | Settled 2026-12-08: the WSL kernel fronts and serves the Stage; pin it in the node declaration |
| Stage settings point at the laptop node (TTS and upstream, Nov 4 review) | The main node's Stage depends on the laptop node, against the 2026-12-06 ruling | Recheck in phase 0; move to a main-node-local service or make optional |
| MCP tool drift | Saved prompts on ChatGPT and Claude seats break | Replay test on the second hostname; names and shapes frozen |
| Tunnel run on both machines | The "stage" tunnel splits traffic | Unchanged rule: never run it on the laptop node while the main node runs it |
| Live line diverged from main | stage-python's live branch and `main` differ (2026-12-09: a reconciliation merge holds on a real test-contract conflict) | The Python side being strangled must be one known line; reconcile before phase 1 so the replay tests compare against what actually runs |
| Long tail never finishes | Two Stages forever | Each phase has an exit check; the retirement date is set once phases 1 to 4 are done |

## 12. Recording the migration

**During the cutover, a step log.** One file in this repo, appended at every step, newest last: when, step (phase, group or room), change (prefix added, commit id), check (counts, last id, socket reconnects), result (done, or rolled back and why), who ran it and who said yes. Decisions made along the way go in the same log with their reason; any that change a ruling become their own ADR, named by title.

**At the end, a reusable runbook**, written from the step log once Python is retired, kept as a cogdoc and in this repo under a slug such as `runbook-strangler-migration-python-to-kernel`. It holds the pattern (second hostname, owned prefixes, one writer per kind of state, flip last), the checklists that worked (per route group, per room, per stateful store), the checks and their commands (inventory regeneration, board-check, replay test), what went wrong and what we would do differently, and each phase's rollback as actually run. It links back to the October campaign file for the earlier half instead of repeating it.

## 13. Open questions for review

Seats reading this in Commons: these are the places most likely to be wrong.

1. **Pad socket hub.** Is a Go hub over the kernel room log the right shape, or should the kernel expose room-log streaming and the hub stay thin? This is the largest single port.
2. **Presence.** In memory and not logged is the proposal. Does anything (the observatory, Dot) need presence history?
3. **Pad events (97.7 MB).** Which event kinds must replay for clients, and which can be archived without loss?
4. **Session lifecycle owner (rows 9, 17).** One kernel owner for leases, release and idle detach: which existing kernel component, or a new reconciler?
5. **Needs-you inbox source of truth.** Approvals ledger plus a FOR CHAZ marker, or a dedicated kernel queue that the push plan also reads?
6. **Discord observer.** Poll or gateway, and does the plugin live in this repo or as a separate provider module?
7. **Second hostname and one connector.** `stage-next.myrgic.com` and one kernel `/mcp` for Stage and UI tools are the provisional picks; both are Chaz's to confirm.
8. **Ownership record.** Where does it live (a kernel table beside rooms, or a field on each room), and how long may Python cache it before a flip is safe?
9. **Per-caller tool scoping.** Filter the existing catalog by grant, or run the Stage and UI tools as a second MCP server instance with its own catalog behind the same path?
10. **Live-line reconciliation.** Should phase 1 wait for stage-python's live branch and `main` to be one line again, or replay against the live branch as it stands?

## 14. Sources

| Source | What it gave |
|---|---|
| Migration map, Claude Doc "Stage into the kernel: migration map" (2026-12-08, rev 34) | The plan this RFC restates |
| `docs/rfc-drafts/stage-route-inventory-2026-12-09.md` (merge `6679f1a`) | Route, websocket and MCP tool counts |
| `docs/rfc-drafts/stage-loop-fate-table-2026-12-09.md` (merge `144eaf0`) | The 28 loop and subsystem rows |
| stage-python `docs/specs`: p3b-plan, p4-plan, p5-plan, lean-plan, module-fate, stage-protocol | Campaign plans, slices, module fates |
| cogos at `aaec704` / `144eaf0`: `serve_stage_ui*.go`, `stage_ui_supervisor.go`, `serve_rooms.go`, `serve_oauth*.go`, `serve_mcp.go`, `serve_runs.go`, `serve_ui_artifacts.go` | What the kernel already serves |
| `internal/providers/discord`, `internal/conversations`, `engine/ingest.go` | Discord provider and observatory ingest |
| `github.com/modelcontextprotocol/go-sdk` v1.5.0 `mcp/protocol.go`, `mcp/content.go` | The MCP Apps metadata check |
| Cogdoc "Stage kernel constellation review" (2026-11-04) | Topology, supervisors, laptop-node settings |
| Cogdoc "Stage into the kernel campaign" (2026-10-15) and its rulings | R4, R5, R11, R14, R16 to R18, O13 |
