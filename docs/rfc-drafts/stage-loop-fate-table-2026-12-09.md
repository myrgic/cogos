# Stage → kernel migration, Phase 0b: background-loop fate table

Status: recon output, read-only. No live service touched. Goal card b-bc656e ("done means Python gone"), phase card b-eacb51 (first code slice waits on 0a).

Source of truth read: `apps/stage/stage.py` lifespan (lines ~2340–2460, `origin/main` of the stage tree at the time of writing, cog workspace `apps/stage/`), the campaign rulings in `.cog/mem/working/2026-10-15-stage-into-kernel-campaign.md` (R1, R4, R5, R14, R16, R17, R18), `apps/stage/docs/specs/lean-plan.md` (L1–L5, B0–B9), and the migration map `.cog/mem/working/stage-to-myrgic-migration-map.md` §2.3–2.5.

## 1. Caveats on the spec

- **Card text is truncated.** The board API returns `text` capped at 300 characters for every card, including b-aa1b42 and b-eacb51. The full fate-category definitions named in the dispatch brief are not recoverable from the board. This table therefore defines its own four categories (§2), each tied to a ruling. If Duet's categories differ, the rows still stand; only the labels move.
- **0a output landed after this table was drafted.** When drafted, no 0a file existed on `origin/main`. 0a has since merged as `docs/rfc-drafts/stage-route-inventory-2026-12-09.md` (merge `6679f1a`). This table sits beside it at `docs/rfc-drafts/stage-loop-fate-table-2026-12-09.md`, the same date-suffixed convention.
- **"Route group" is not a term in the source docs.** The brief's category names were guesses. I used the rulings' own vocabulary instead.
- **Card b-aa1b42's own state** is "running", set by front, with "Dispatched to a Haiku work thread." It is a dispatch marker, not a spec.

## 2. Fate categories (defined here)

| fate | meaning | governing ruling |
|---|---|---|
| **MOVE** | the work's authority becomes a kernel reconciler, run, or registry; the Stage loop is removed when the kernel side is live | R5 (runs as the one primitive), R11 (Stage credentials to the kernel), lean-plan L1/L3/L4 |
| **RETIRE** | the loop reads or writes a private surface that the kernel replaces (run/ledger/projection); the loop is deleted, not ported | R5 (private readers retire); row 18 rests on campaign Q9 (pilot-ruled under R12 / P-23), not a Chaz ruling |
| **STAY-PARKED** | presentation, Discord, voice, presence, pads, UI. Stays Python, parked; ports to Go one at a time when worth it | R14 (lean-plan: "Lines, presence, the pad socket, voice, Discord and the UI repo stay in Python, parked") |
| **UNRULED** | no ruling fits. Recorded as a decision for Chaz/Duet; no fate is invented | — |

Where the migration map gives a resolution (§2.5 Oscine: "keep as-is: the stage stays the front door and proxies the myrgic repo") that is cited as a plan resolution, not a Chaz ruling.

## 3. Loop inventory (lifespan, `stage.py` 2340–2460)

Periodic, always running (18). Each has a fate row below. Env flags gate most of them.

Other always-running pieces (4): the `keys_sync` mirror thread, the `board_sync.boot` one-shot thread, the `models.reconcile_at_start` one-shot task, and the MCP connector session manager (`mcp_connector.lifespan`).

Total always-running pieces: **22**. The card's "~22" holds. Breakdown: 18 periodic + 4 other.

Per-request subsystems with no lifespan loop (not counted in the 22): oracles (`oracles.py:537` is a per-request wait, not a loop), monengine, jevlab, the energy dashboard route (`stage.py:2473` static file serve), Oscine (`oscine.py:219` per-socket bridge tasks), studio_proxy (`studio_proxy.py:231` per-stream loop). These are listed in §4 as rows with a fate.

## 4. Fate table

| # | subsystem (file:function) | env flag (default) | what it does | fate | reasoning and close condition |
|---|---|---|---|---|---|
| 1 | Discord poll (`discord_bridge.py:discord_poll_loop`, 12 s) | `STAGE_DISCORD_POLL` (1) | pulls Discord thread replies into rooms | STAY-PARKED | R14: "Discord … stay in Python, parked." |
| 2 | Kernel poll / field mirror (`feed.py:kernel_poll_loop`, 30 s) | — | mirrors other sessions' writes to `.cog/mem/`, `architecture/`, `research/` into each room's field map | UNRULED | Close to R17b (room state read off ledger/bus, droppable projection), but R18d retires `feed.py`'s per-delivery entries, not this mirror. Needs Chaz: is the field map a presentation (stay) or a projection (retire into observatory)? |
| 3 | Yolo expiry (`yolo.py:yolo_expiry_loop`, 30 s) | — | turns room yolo off on expiry | UNRULED | No ruling covers room autonomy mode. Recorded, not decided. |
| 4 | Approval hold expiry (`approval_hold.py:expiry_loop`, 30 s) | — | held edit requests expire to a visible deny line, never approve | UNRULED | R18 governs posts, not approval holds. Safety-relevant (never an approve). Chaz to rule. |
| 5 | Elsewhere (`elsewhere.py:loop`) | `STAGE_ELSEWHERE` (1) | cross-room "elsewhere" tick | UNRULED | Not inspected in depth (docstring absent); no ruling names it. Needs a read before fate. |
| 6 | Worker stage (`workerstage.py:loop`) | — | supervises worker runs in rooms | MOVE | R5: runs are board items the kernel reconciles; Claude Code workflows (today's workers) are v1 executors. Close: workers open kernel runs, loop deleted. |
| 7 | Lanes (`lanes.py:loop`) | `STAGE_LANES` (1) | ticks lane runs | UNRULED | R5 covers "work threads" (Hermes ACP forks), not explicitly lanes. Lean MOVE via R5, but needs ruling. |
| 8 | Dispatch backstop (`dispatch.py:loop`, 30 s) | — | per-room 30 s workers_dispatch backstop | UNRULED | R5 names Kanban dispatch as replaced by the run primitive, but does not mention this 30 s per-room backstop. Inference from R5 is not a ruling. |
| 9 | Session end-of-life (`session_eol.py:loop`) | `STAGE_SESSION_EOL` (1) | renews kernel leases for sessions the stage holds; releases finished threads' sessions; detaches idle fronts | UNRULED | R1 only says owner rooms run on kernel managed sessions. No ruling assigns lease renew or release authority. Plan-only lean: lean-plan L1 names the kernel as key/session authority, not lease lifecycle. Needs a ruling before MOVE. |
| 10 | Delegation delivery (`jobs.py:delegation_loop`, POLL_S) | `STAGE_DELEG_POLL` (1) | delivers finished Hermes delegations to rooms | RETIRE | R5: the stage's private readers (`delegations.py` internals, state.db readers) retire; the adopted Hermes gateway observes delegations as runs. L4: `run.end` comes from the kernel. Close: L4 green, loop deleted. |
| 11 | Heartbeat (`heartbeat.py:heartbeat_loop`) | `STAGE_HEARTBEAT` (1) | beats to pages, resolves pointers, drives Hermes `/heartbeat` for ACP rooms | UNRULED | Heartbeat authority is not in the rulings. Recorded. The Hermes `/heartbeat` call is an ACP path that R16 would route through the kernel; the beat/page half is unruled. |
| 12 | Cog push (`cog.py:cog_loop`) | `STAGE_COG_PUSH` (1) | pushes the cog status widget to every screen, once a minute | UNRULED | A status-widget push is presentation, but R14 names "lines, presence, the pad socket, voice, Discord and the UI repo"; a widget push is not on that list. Stretched reading; needs a ruling. |
| 13 | Usage warnings (`usage.py:usage_loop`) | `STAGE_USAGE` (1) | reads Max budget ~10 min; warns Chaz in Home room | UNRULED | Warning-only. No ruling on budget/usage authority. Could be kernel ledger (R16 token ledger) but not ruled. |
| 14 | Pending items (`pending.py:loop`) | `STAGE_PENDING` (1) | Discord-origin "waiting on you" items; Vroku reactions → notes | STAY-PARKED | Discord-origin presentation, R14. Gated also by `STAGE_DISCORD_POLL`. |
| 15 | Model catalog refresh (`models.py:catalog_loop`) | — | refreshes the model catalog, reconciles sessions born on a stale model | UNRULED | R16c makes `.cog/config/kernel.yaml` the runtime-class catalogue (agent availability), not model-tier reconciliation. No ruling moves this loop. |
| 16 | Model reconcile at start (`models.py:reconcile_at_start`, one-shot) | `STAGE_MODEL_RECONCILE` (1) | moves sessions on a stale model to the resolved tier at boot | UNRULED | Same as 15; close with 15. |
| 17 | Session release (`session_release.py:loop`) | `STAGE_ROOM_IDLE_DETACH_S` | detaches idle kernel rooms; next turn reopens | UNRULED | R4 says sessions are private to their kernel; it does not assign idle-detach authority. Same open question as row 9. |
| 18 | Front door (`front_door.py:watch`, 30 s) | `STAGE_FRONT_DOOR_WATCH` (1) | republishes the tunnel address to myrgic.com/stage when state/url changes | RETIRE | Campaign Q9 (pilot-ruled under R12 / P-23) names `front_door.py` on the snapshot delete list, deleted only after its replacement is live and its probes pass through the kernel. Replacement not yet built, so the row is RETIRE-on-replacement. |
| 19 | Repo board (`repo_board.py:loop`) | `STAGE_REPO_BOARD` (1) | shows a git repo's `.cog/board.md` + `chat.md` in a room (read-only) | UNRULED | Projection-like (R17b/R18), but no ruling names repo boards. Recorded. |
| 20 | Keys sync (`keys_sync.py`, thread, `start()`) | `STAGE_KEYS_SYNC` (opt-in) | mirrors every key the Stage honours into the kernel's share-link store | MOVE | R11 (G1: migrate the Stage credentials) and lean-plan L1 ("keys are the kernel's"; S7 mints kernel-side). R8/R8a are about Cog's core signing key and are not cited for this row. Close: L1 settled, mirror deleted. |
| 21 | Board boot import (`board_sync.py:boot`, one-shot thread) | `STAGE_BOARD_KERNEL` (off) | ensures a kernel room per Stage room; imports each board once | MOVE | R5 (runs and boards on the kernel) and L3: room boards live in the kernel. Close: B2 + L3 settled, Stage board writes kernel-first, boot import deleted. |
| 22 | MCP connector session manager (`mcp_connector.lifespan`) | `STAGE_MCP_CONNECTOR` (1) | runs the FastMCP streamable-HTTP session manager for `/mcp-connector` | UNRULED | Read path for an external MCP client. R17 projection rules cover the room read path, not the connector. Recorded. |
| 23 | Studio (`studio_proxy.py`, `_revoke_watch`, per-stream) | — (per request) | proxies Studio; closes the live stream when a device is revoked | UNRULED | B2 re-mints the studio grant with the room scope; that touches the grant, not the proxy. The revoke-watch is per-stream, not a lifespan loop. Recorded. |
| 24 | Oscine bridge (`oscine.py`: `ws_bridge`, `serve`, `api_send`) | — (per request) | reverse-proxies the Oscine DAW sidecar; websocket bridge; re-checks pairing every RECHECK_S | STAY-PARKED | Migration map §2.5: "keep as-is: the stage stays the front door and proxies the myrgic repo." This is the map's resolution, not a Chaz ruling. Presentation proxy; no kernel route cited. |
| 25 | MonEngine (`monengine.py`) | — (per request) | serves MonEngine packs under the room key | UNRULED | Not in migration map §2.3–2.4 or rulings. Recorded. |
| 26 | Oracles (`oracles.py`) | — (per request) | zelda-pack player, field dump waits, Vroku's pack | UNRULED | Per-request wait at `oracles.py:537`, not a loop. Migration map has no row. Recorded. |
| 27 | JevLab runs (`jevlab.py`) | — (per request) | local-model ladder runs for the Experiment Console widget | UNRULED | No ruling. Recorded. |
| 28 | Energy dashboard (`stage.py:2473` energy_data) | — (per request) | serves two workspace JSON files (workflow, p0) | UNRULED | Static file read; migration map §2.3 C38 resolution is PP or KA, not decided. Recorded. |

## 5. Totals

Loop/subsystem rows: 28 (22 always-running + 6 per-request). Counts by fate:

| fate | count | rows |
|---|---|---|
| MOVE | 3 | 6, 20, 21 |
| RETIRE | 2 | 10, 18 |
| STAY-PARKED | 3 | 1, 14, 24 |
| UNRULED | 20 | 2, 3, 4, 5, 7, 8, 9, 11, 12, 13, 15, 16, 17, 19, 22, 23, 25, 26, 27, 28 |

Check: 3 + 2 + 3 + 20 = 28. Counts were recomputed from the table's fate column after the second blind review.

The 22 always-running pieces are exactly rows 1–22: 18 periodic loops (rows 1–15, 17–19) plus four non-periodic starters (row 16 `reconcile_at_start` one-shot task, row 20 keys-sync thread, row 21 board-boot one-shot thread, row 22 MCP session manager). Rows 23–28 are per-request, not lifespan.

Split across the 22 (rows 1–22, verified against the table's fate column): MOVE 3 (rows 6, 20, 21), RETIRE 2 (rows 10, 18), STAY-PARKED 2 (rows 1, 14), UNRULED 15 (rows 2, 3, 4, 5, 7, 8, 9, 11, 12, 13, 15, 16, 17, 19, 22). 3 + 2 + 2 + 15 = 22. Rows 23–28 are per-request: STAY-PARKED 1 (row 24), UNRULED 5 (rows 23, 25, 26, 27, 28).

## 6. Decisions for Chaz (UNRULED, 20 rows)

Ordered by blast radius on the Stage:

1. **Approval hold expiry (row 4).** Safety: a held edit must never be approved by timeout. Needs a ruling that expiry stays a deny.
2. **Session lifecycle (rows 9, 17).** Lease renew, end-of-life release and idle detach. R1/R4 do not assign authority. Blocks MOVE on both.
3. **Kernel poll / field mirror (row 2).** Presentation or projection? Decides whether the observatory absorbs it.
4. **Heartbeat beat/page half (row 11), model catalog and reconcile (rows 15, 16), lanes (row 7), dispatch backstop (row 8).** None is named in the rulings. Lanes and the backstop were flagged "lean MOVE" in the first draft; that was inference, not a ruling.
5. **Cog status push (row 12).** Stretched against R14; needs an explicit call.
6. **Usage (row 13), yolo (row 3), elsewhere (row 5), repo board (row 19), MCP connector (row 22), Studio (row 23), MonEngine (25), Oracles (26), JevLab (27), Energy (28).** No ruling. Each needs a fate decision before its code moves.

Row 18 (front door) is not on this list: campaign Q9 (pilot-ruled, P-23) already names it for RETIRE, gated on its replacement.

## 7. What is blocked on 0a

- The first code slice (b-eacb51, static UI + avatar packs into `stage_ui owned_prefixes`) waits on 0a. This table does not block on 0a. Naming reconciled: 0a's output is `stage-route-inventory-2026-12-09.md` and this file uses the same convention.
- Rows 20 and 21 (keys and board boot) overlap with the L1 and L3 slices (B1, B2, B6, B7), which are kernel-side. 0a's output may already name owners for them.

## 8. Not verified (declared ignorance)

- Whether any loop is already dead behind an env flag in the live config: `~/.hermes/profiles/cog/lanes/runs/stage/stage.env` was not read in this phase (read-only recon, card scope). Flags are reported at their code defaults.
- Whether the main node's Stage (cog-node, per the campaign log 2026-10-29) runs the same lifespan as the laptop-node `origin/main` read here. The table reflects the code, not the live process.
- Row 5 (`elsewhere.loop`) and row 19 (`repo_board`) were not read past their first 40 lines.
