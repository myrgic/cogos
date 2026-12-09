# Stage route inventory (2026-12-09)

| Field | Value |
|---|---|
| Status | Inventory (read-only; no code changed) |
| Stage head measured | `stage-python` `deploy/live-rook-ctx` @ `71766f0` (2026-12-08 18:33 -05:00); local HEAD identical |
| Live process | stage.py pid 3478047, started 2026-12-08 18:50 (after the deploy commit) |
| Supersedes | the Oct 23 counts (119 HTTP / 6 WS / 41 MCP tools) — stale |
| Method | `apps/stage/tools/api_inventory.py` (stage's own generator), run **print-only** with the stage's deps in a scratch venv; MCP tools read from the live FastMCP registries |
| Kernel cross-check | `origin/main` 6e82191: 155 `s.route(mux, ...)` registrations (`grep` over `*.go`) |

## Headline

- **HTTP routes served: 169**, **WebSocket routes: 6**, total route rows 175.
- **`/local/*` (darkstar-only, Stage's own internal API): 54** route rows. This is the surface a kernel must absorb or replace.
- **MCP tools: 28 on the connector** (`mcp_connector.py`, `@mcp.tool()`), **9 on the voice MCP** (`stage_voice_mcp.py`). Total 37.
- Keyed (`/r/`, `/k/`, `/h/`) browser/guest surface: 104 route rows. Almost none is a CLI target; these are the page's own surface.
- Oct 23 baseline (119/6/41) is superseded. Two non-additive differences: the keyed `/r/` and `/k/` prefixes double-count each route, and MCP tools are counted per-server, not as one number.

## Tagging scheme (INFERRED — see Ambiguity)

The brief named tags `[whatever b-1efcad's cut-off text specifies]`. The stored card text is only the dispatch stub `"Dispatched to a Haiku work thread."`; no output spec was recoverable from the board API. This document therefore uses the two tag sets the workspace already has for this exact problem:

- **Surface class** (what the route is): `LOCAL` (`/local/*`, darkstar-only, `guard.py`), `KEYED` (`/r`,`/k`,`/h` + key), `PUBLIC` (manifest, start, share, sw, pair, push, connector inference), `MCP` (`/mcp` OAuth gate), `KA-CANDIDATE` (connector inference, `/v1`-shaped, kernel-facing), `EXT` (OAuth client metadata served for the kernel to fetch).
- **Migration disposition** (from `.cog/mem/working/stage-to-myrgic-migration-map.md` §Resolutions): `KA` kernel API `/v1/...`, `PP` PROJECT_ROOT param, `BUNDLE` copy into new repo, `EXT` stays external. Dispositions are **not assigned per route here**: that is the RFC's job, and a per-route call needs the kernel-side counterpart check (below).
- **Kernel counterpart** (verified): the kernel `/v1` table has **no** `/local/*` and **no** keyed `/r/` route. Its only stage-facing shapes are `/v1/rooms`, `/v1/runs`, `/v1/managed-sessions`, `/v1/stage/keys/*`, `/v1/bus/*`, `/v1/identity/grants`. So every `LOCAL` and `KEYED` route currently has **no kernel counterpart**.

## Counts by surface class

| Tag | Rows | Meaning |
|---|---|---|
| LOCAL | 54 | darkstar-only /local/* (guard.py loopback gate) |
| KEYED | 104 | room/owner/guest key (/r, /k, /h) |
| PUBLIC | 11 | unkeyed through the tunnel |
| MCP | 1 | /mcp OAuth-bearer gate |
| KA-CANDIDATE | 2 | /connector/inference/v1/* (OpenAI-compatible, kernel-shaped) |
| EXT | 3 | /oauth/clients/* CIMD metadata (kernel fetches) |
| **total** | **175** | = 169 HTTP + 6 WS |

## /local/* routes (54) — the Stage's internal API

| # | method | route | handler | CLI | gap |
|---|---|---|---|---|---|
| 1 | POST | `/local/pair` | `api_pair` | `pair` | — |
| 2 | GET,POST | `/local/devices` | `devices.api_local` | `device` | — |
| 3 | POST | `/local/connector-enroll` | `connector_enroll.api_local` | `connector-revoke`, `connector-rotate`, `connector-url` | — |
| 4 | POST | `/local/guest-connector` | `guest_connector.api_local` | `guest-connector` | — |
| 5 | GET,POST | `/local/pending` | `local_pending` | `pending` | — |
| 6 | POST | `/local/oauth-consent` | `local_oauth_consent` | — | no CLI |
| 7 | GET,POST | `/local/push` | `push.api_local` | `push` | — |
| 8 | POST | `/local/rooms/{rid}/monengine` | `monengine.api_send` | `monengine` | guard.py alone |
| 9 | POST | `/local/rooms/{rid}/oracles` | `oracles.api_send` | `oracles` | guard.py alone |
| 10 | POST | `/local/rooms/{rid}/oscine` | `oscine.api_send` | `oscine` | guard.py alone |
| 11 | POST | `/local/rooms/{rid}/ear` | `ear.api_local` | `ear` | guard.py alone |
| 12 | POST | `/local/rooms/{rid}/secret-reveal` | `secret_reveal_local` | `secret-reveal` | — |
| 13 | GET,POST | `/local/rooms/{rid}/screenshot` | `shot.api_local` | `screen`, `screenshot` | guard.py alone |
| 14 | GET,POST | `/local/rooms/{rid}/drive` | `drive.api_local` | `drive` | guard.py alone |
| 15 | GET,POST | `/local/rooms/{rid}/statusboard` | `statusboard.api_local` | `statusboard` | guard.py alone |
| 16 | GET,POST | `/local/rooms/{rid}/archive` | `api_archive` | `archive` | — |
| 17 | GET | `/local/archived` | `api_archived_list` | `archived` | — |
| 18 | GET | `/local/github/summons` | `ghsummons.api_summons` | — | no CLI |
| 19 | GET,POST | `/local/dev/{what}` | `api_dev` | `checkpoint`, `dev`, `guard`, `reload`, `restart-plan` | — |
| 20 | GET,POST | `/local/rooms` | `api_rooms` | `handoff`, `open`, `rooms`, `screen` | — |
| 21 | GET,POST | `/local/cog` | `cog_api` | — | no CLI |
| 22 | GET | `/local/home` | `<lambda>` | `home` | — |
| 23 | GET,POST | `/local/rooms/{rid}/say` | `api_say` | `say`, `speech` | — |
| 24 | POST | `/local/rooms/{rid}/post` | `api_post` | `post` | — |
| 25 | GET,POST | `/local/rooms/{rid}/work` | `api_work` | `work` | — |
| 26 | POST | `/local/rooms/{rid}/worker-end` | `workerstage.api_worker_end` | — | no CLI |
| 27 | POST | `/local/rooms/{rid}/worker-note` | `workerstage.api_worker_note` | — | no CLI |
| 28 | GET,POST | `/local/rooms/{rid}/workers` | `workerstage.api_workers` | — | no CLI; guard.py alone |
| 29 | GET,POST | `/local/rooms/{rid}/meeting` | `api_meeting` | `meeting` | — |
| 30 | GET,POST | `/local/rooms/{rid}/heartbeat` | `api_heartbeat` | `hb`, `heartbeat` | — |
| 31 | POST | `/local/rooms/{rid}/bubble` | `api_bubble` | `bubble` | — |
| 32 | POST | `/local/rooms/{rid}/strike` | `api_strike` | `strike` | — |
| 33 | POST | `/local/rooms/{rid}/ask` | `api_ask` | `ask` | — |
| 34 | GET,POST | `/local/rooms/{rid}/prefs` | `api_prefs` | `room` | — |
| 35 | GET,POST | `/local/rooms/{rid}/context` | `api_context` | `room` | — |
| 36 | GET,POST,PUT | `/local/settings` | `api_settings` | — | no CLI |
| 37 | GET,POST,PUT | `/local/rooms/{rid}/settings` | `api_settings` | — | no CLI |
| 38 | GET,POST | `/local/rooms/{rid}/artifact` | `api_artifact` | `artifact` | — |
| 39 | GET,POST | `/local/rooms/{rid}/deck` | `api_deck` | `deck` | — |
| 40 | GET | `/local/canvases` | `canvases.api_local` | `canvas` | — |
| 41 | POST | `/local/rooms/{rid}/canvas` | `api_canvas` | `canvas` | — |
| 42 | GET | `/local/rooms/{rid}/surface` | `api_surface` | — | no CLI |
| 43 | GET,POST | `/local/rooms/{rid}/layouts` | `api_layouts` | `layout` | — |
| 44 | GET,POST | `/local/rooms/{rid}/board` | `api_board` | `board` | — |
| 45 | GET,POST | `/local/rooms/{rid}/agents` | `api_agents` | `agents` | — |
| 46 | GET,POST | `/local/rooms/{rid}/views` | `api_views` | `views` | — |
| 47 | GET | `/local/rooms/{rid}/complete` | `complete_api` | — | no CLI |
| 48 | GET,POST | `/local/rooms/{rid}/checklist` | `api_board` | `checklist` | — |
| 49 | POST | `/local/rooms/{rid}/close` | `api_close` | `close` | — |
| 50 | GET,POST | `/local/rooms/{rid}/members` | `api_members` | `members` | — |
| 51 | GET | `/local/keys` | `api_keys_check` | `keys` | — |
| 52 | GET | `/local/board-check` | `api_board_check` | `board` | — |
| 53 | GET,POST | `/local/people` | `api_people` | `people` | — |
| 54 | GET | `/local/people/presence` | `api_people` | `people` | — |

## WebSocket routes (6)

| # | route | handler | tag |
|---|---|---|---|
| 1 | `/r/{key}/ear/ws` | `ear.ws_watch` | KEYED |
| 2 | `/r/{key}/oscine/bridge` | `oscine.ws_bridge` | KEYED |
| 3 | `/r/{key}/ws/pad` | `ws_pad` | KEYED |
| 4 | `/k/{key}/ear/ws` | `ear.ws_watch` | KEYED |
| 5 | `/k/{key}/oscine/bridge` | `oscine.ws_bridge` | KEYED |
| 6 | `/k/{key}/ws/pad` | `ws_pad` | KEYED |

## MCP tools

**Connector (`mcp_connector.py`, mounted at `/mcp-connector/<key>`): 28**

`attach_room`, `await_run`, `canvas_read`, `canvas_snapshot`, `capture`, `close_room`, `create_room`, `delegate_task`, `fetch_message`, `list_pending`, `list_rooms`, `list_runs`, `memory_search`, `node_status`, `observatory_read`, `post_message`, `read_board`, `read_cogdoc`, `read_work_brief`, `rename_room`, `research_search`, `speak`, `speech_status`, `stage_sync`, `stage_view`, `stage_view_refresh`, `stop_speaking`, `write_board`

**Voice (`stage_voice_mcp.py`): 9**

`agents`, `artifact`, `board`, `deck`, `room_prefs`, `show`, `speak`, `speech_status`, `stop_speaking`

## Notes and cross-checks

- **Mount not in the table.** The connector is a `Mount("/mcp-connector")` sub-app (`stage.py:2593`), so its 28 tools are not HTTP route rows. They are counted separately above.
- **Generator's own counts** (print mode) reproduce these: 169 HTTP / 6 WS / 54 `/local`. 46 of 54 `/local` handlers check loopback inline; the other 8 rely on `guard.py` alone (the table's gap column marks them).
- **Live GET probes** (read-only, `127.0.0.1:7872`): `/local/rooms` 200, `/local/keys` 200, `/local/devices` 200, `/local/cog` 200, `/start` 200, `/health` 404 (not a route), `/v1/x` 404, `/mcp-connector/x/` 403 (auth gate, as designed). These confirm the served table is live, not just declared.
- **Kernel is not yet absorbing `/local`.** The kernel's `/v1` table (155 routes on origin/main) has no `/local` or keyed-room routes, so the migration has to *add* kernel surface for every `LOCAL`/`KEYED` route, not just rename existing ones.
- **Stage-side route drift** (method changes, the Nov 5 `GET /v1/identity/grants/current` issue) is outside this inventory; see `.cog/mem/working/stage-kernel-route-drift-2026-11-05.md`.

## Ambiguity and what was inferred

1. **b-1efcad's output spec was not recoverable.** The raw `GET /local/rooms/9a78c1/board` record for `b-1efcad` is `text: "Dispatched to a Haiku work thread."` with state `running`. There is no tagging text to truncate, so the card carried no spec beyond the brief. I used the workspace's existing tag sets (above).
2. **Head.** Brief says 'current deploy head'. I used `deploy/live-rook-ctx` (`71766f0`), which is the live Stage's branch and equals local HEAD. `main` was not compared; it may differ.
3. **Generator dependency.** `api_inventory.py` needs `standardwebhooks`, which is missing from the live `.venv` (`ModuleNotFoundError`). I ran it from a scratch venv, not the live one, and changed nothing there.
4. **Per-route disposition left open.** Assigning KA/PP/BUNDLE/EXT to each route needs the RFC's coupling analysis; this document supplies the inventory it will assign against.
