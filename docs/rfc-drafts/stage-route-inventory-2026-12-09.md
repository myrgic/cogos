# Stage route inventory (2026-12-09)

| Field | Value |
|---|---|
| Status | Inventory, read-only. No code changed. |
| Stage head measured | `stage-python` `deploy/live-rook-ctx` @ `71766f0` (2026-12-08 18:33 -05:00). Local HEAD is identical. `main` was not measured. |
| Live process | `stage.py` pid 3478047, started 2026-12-08 18:50, after the deploy commit. |
| Supersedes | The Oct 23 counts (119 HTTP / 6 WS / 41 MCP tools), which are stale. |
| Method | `tools/api_inventory.py` (the stage's own generator) run in print mode only, from a scratch venv with the stage's deps. MCP tools read from the live FastMCP registries. |
| Kernel cross-check | `origin/main` @ `6e82191`: 159 unique `s.route(mux, ...)` patterns across 171 call sites (`git grep` on origin/main). |

## Headline

- **HTTP routes served: 169.** WebSocket routes: 6. Total route rows: 175. The full table is below.
- **`/local/*` (laptop-node-only, Stage's internal API): 54 rows.** This is the surface a kernel must absorb or replace.
- **MCP tools: 28 on the connector** (`mcp_connector.py`, `@mcp.tool()`), **9 on the voice server** (`stage_voice_mcp.py`). Total 37. These are not HTTP route rows. The connector is a `Mount` at `/mcp-connector` (`stage.py:2593`). The only MCP-related HTTP row is `/mcp`, the OAuth gate.
- Keyed `/r/`, `/k/` and `/h/` routes: 104 rows. Each `/r/` route has a `/k/` twin (`/k/` is a legacy alias kept for the first link sent 2026-10-04), so the keyed count is roughly double the distinct handler count. Measured in the table: 51 `/r/`, 51 `/k/`, 2 `/h/` (the home key).

## Tagging (inferred; see Ambiguity)

Each row gets one **surface tag**:

- `LOCAL`: `/local/*`, laptop-node-only, gated by `guard.py` loopback checks.
- `KEYED`: `/r/`, `/k/`, `/h/` with a room, owner, or guest key.
- `PUBLIC`: unkeyed through the tunnel (manifest, start, share, service worker, push, pair codes, OAuth-free bits).
- `MCP`: `/mcp`, the OAuth Bearer gate.
- `KA-CANDIDATE`: `/connector/inference/v1/*`, OpenAI-compatible, the shape a kernel API would take.
- `EXT`: `/oauth/clients/*` CIMD metadata, which the kernel fetches.

The migration map's dispositions (KA / PP / BUNDLE / EXT, from `.cog/mem/working/stage-to-myrgic-migration-map.md`) are **not** assigned per route here. That is the RFC's job, since it needs the coupling analysis.

## Counts by surface tag

| Tag | Rows | Meaning |
|---|---|---|
| LOCAL | 54 | laptop-node-only /local/* (guard.py loopback gate) |
| KEYED | 104 | room/owner/guest key (/r, /k, /h) |
| PUBLIC | 11 | unkeyed through the tunnel |
| MCP | 1 | /mcp OAuth-bearer gate |
| KA-CANDIDATE | 2 | /connector/inference/v1/* (kernel-shaped) |
| EXT | 3 | /oauth/clients/* CIMD metadata |
| **total** | **175** | = 169 HTTP + 6 WS |

## Full route table (175 rows)

| # | tag | method | route | handler | CLI | gap |
|---|---|---|---|---|---|---|
| 1 | KEYED | POST | `/r/{key}/upload` | `upload` | — | browser/guest route (not a CLI target) |
| 2 | KEYED | GET | `/r/{key}/dashboard/files/{fid}` | `serve_file` | — | browser/guest route (not a CLI target) |
| 3 | KEYED | GET | `/r/{key}/reveal` | `secret_reveal_api` | — | browser/guest route (not a CLI target) |
| 4 | KEYED | GET | `/r/{key}/reveal/{id}` | `secret_reveal_api` | — | browser/guest route (not a CLI target) |
| 5 | KEYED | GET | `/r/{key}/dashboard/energy-data/{name}` | `energy_data` | — | browser/guest route (not a CLI target) |
| 6 | KEYED | POST | `/r/{key}/hear` | `hearing.hear` | — | browser/guest route (not a CLI target) |
| 7 | KEYED | GET | `/r/{key}/complete` | `complete_api` | — | browser/guest route (not a CLI target) |
| 8 | KEYED | GET,POST | `/r/{key}/cog` | `cog_api` | — | browser/guest route (not a CLI target) |
| 9 | KEYED | GET,POST | `/r/{key}/collab` | `collab_api` | — | browser/guest route (not a CLI target) |
| 10 | KEYED | GET | `/r/{key}/dashboard/vad/{f}` | `vad_static` | — | browser/guest route (not a CLI target) |
| 11 | KEYED | GET | `/r/{key}/dashboard/themes/{name}` | `theme_static` | — | browser/guest route (not a CLI target) |
| 12 | KEYED | GET | `/r/{key}/dashboard/art/{aid}/` | `widgets.serve_artifact` | — | browser/guest route (not a CLI target) |
| 13 | KEYED | GET | `/r/{key}/dashboard/w/{wid}/{file}` | `widgets.serve_widget` | — | browser/guest route (not a CLI target) |
| 14 | KEYED | GET,POST | `/r/{key}/launcher` | `launcher.api` | — | browser/guest route (not a CLI target) |
| 15 | KEYED | GET | `/r/{key}/dashboard/{f}` | `static` | — | browser/guest route (not a CLI target) |
| 16 | KEYED | GET | `/r/{key}/monengine` | `monengine.redirect` | — | browser/guest route (not a CLI target) |
| 17 | KEYED | GET | `/r/{key}/monengine/{path:path}` | `monengine.serve` | — | browser/guest route (not a CLI target) |
| 18 | KEYED | GET | `/r/{key}/voicetest/voices` | `voicetest.voices` | — | browser/guest route (not a CLI target) |
| 19 | KEYED | GET,POST | `/r/{key}/voicetest/synth` | `voicetest.synth` | — | browser/guest route (not a CLI target) |
| 20 | KEYED | GET | `/r/{key}/avatar-pack/{pack}/{f}` | `avatar_packs.serve` | — | browser/guest route (not a CLI target) |
| 21 | KEYED | GET | `/r/{key}/jevlab/runs` | `jevlab.runs` | — | browser/guest route (not a CLI target) |
| 22 | KEYED | GET,POST,PUT | `/r/{key}/settings` | `settings.api_room` | — | browser/guest route (not a CLI target) |
| 23 | KEYED | GET,POST | `/r/{key}/deck` | `deck.api` | — | browser/guest route (not a CLI target) |
| 24 | KEYED | GET | `/r/{key}/deck/{f}` | `deck.serve` | — | browser/guest route (not a CLI target) |
| 25 | KEYED | GET,POST | `/r/{key}/canvases` | `canvases.api_list` | — | browser/guest route (not a CLI target) |
| 26 | KEYED | GET,POST,PUT | `/r/{key}/canvas/{cid}` | `canvases.api_one` | — | browser/guest route (not a CLI target) |
| 27 | KEYED | GET | `/r/{key}/canvas/{cid}/bg` | `canvases.api_bg` | — | browser/guest route (not a CLI target) |
| 28 | KEYED | GET,POST | `/r/{key}/surface` | `surface.api` | — | browser/guest route (not a CLI target) |
| 29 | KEYED | GET | `/r/{key}/layouts` | `layouts.api_list` | — | browser/guest route (not a CLI target) |
| 30 | KEYED | GET,POST | `/r/{key}/layouts/{name}` | `layouts.api_one` | — | browser/guest route (not a CLI target) |
| 31 | KEYED | GET | `/r/{key}/oracles` | `oracles.redirect` | — | browser/guest route (not a CLI target) |
| 32 | KEYED | GET,PUT | `/r/{key}/oracles/{path:path}` | `oracles.serve` | — | browser/guest route (not a CLI target) |
| 33 | KEYED | GET | `/r/{key}/oscine` | `oscine.redirect` | — | browser/guest route (not a CLI target) |
| 34 | KEYED | GET | `/r/{key}/studio` | `studio_proxy.redirect` | — | browser/guest route (not a CLI target) |
| 35 | KEYED | GET,POST | `/r/{key}/studio/{path:path}` | `studio_proxy.serve` | — | browser/guest route (not a CLI target) |
| 36 | KEYED | GET | `/r/{key}/ear` | `ear.api` | — | browser/guest route (not a CLI target) |
| 37 | KEYED | DELETE,GET,POST,PUT | `/r/{key}/oscine/{path:path}` | `oscine.serve` | — | browser/guest route (not a CLI target) |
| 38 | KEYED | POST | `/r/{key}/shot/{req}` | `shot.upload` | — | browser/guest route (not a CLI target) |
| 39 | KEYED | GET | `/r/{key}/device` | `devices.http_status` | — | browser/guest route (not a CLI target) |
| 40 | KEYED | POST | `/r/{key}/device/request` | `devices.http_request` | — | browser/guest route (not a CLI target) |
| 41 | KEYED | POST | `/r/{key}/device/label` | `devices.http_label` | — | browser/guest route (not a CLI target) |
| 42 | KEYED | GET | `/r/{key}/push` | `push.api_status` | — | browser/guest route (not a CLI target) |
| 43 | KEYED | POST | `/r/{key}/push/subscribe` | `push.api_subscribe` | — | browser/guest route (not a CLI target) |
| 44 | KEYED | POST | `/r/{key}/push/act` | `push.api_act` | — | browser/guest route (not a CLI target) |
| 45 | KEYED | GET | `/r/{key}/v/` | `view_open` | — | browser/guest route (not a CLI target) |
| 46 | KEYED | GET | `/r/{key}/views.json` | `views_json` | — | browser/guest route (not a CLI target) |
| 47 | KEYED | GET | `/r/{key}/board.json` | `board_json` | — | browser/guest route (not a CLI target) |
| 48 | KEYED | GET | `/r/{key}/v/{vid}` | `view_open` | — | browser/guest route (not a CLI target) |
| 49 | KEYED | POST | `/k/{key}/upload` | `upload` | — | browser/guest route (not a CLI target) |
| 50 | KEYED | GET | `/k/{key}/dashboard/files/{fid}` | `serve_file` | — | browser/guest route (not a CLI target) |
| 51 | KEYED | GET | `/k/{key}/reveal` | `secret_reveal_api` | — | browser/guest route (not a CLI target) |
| 52 | KEYED | GET | `/k/{key}/reveal/{id}` | `secret_reveal_api` | — | browser/guest route (not a CLI target) |
| 53 | KEYED | GET | `/k/{key}/dashboard/energy-data/{name}` | `energy_data` | — | browser/guest route (not a CLI target) |
| 54 | KEYED | POST | `/k/{key}/hear` | `hearing.hear` | — | browser/guest route (not a CLI target) |
| 55 | KEYED | GET | `/k/{key}/complete` | `complete_api` | — | browser/guest route (not a CLI target) |
| 56 | KEYED | GET,POST | `/k/{key}/cog` | `cog_api` | — | browser/guest route (not a CLI target) |
| 57 | KEYED | GET,POST | `/k/{key}/collab` | `collab_api` | — | browser/guest route (not a CLI target) |
| 58 | KEYED | GET | `/k/{key}/dashboard/vad/{f}` | `vad_static` | — | browser/guest route (not a CLI target) |
| 59 | KEYED | GET | `/k/{key}/dashboard/themes/{name}` | `theme_static` | — | browser/guest route (not a CLI target) |
| 60 | KEYED | GET | `/k/{key}/dashboard/art/{aid}/` | `widgets.serve_artifact` | — | browser/guest route (not a CLI target) |
| 61 | KEYED | GET | `/k/{key}/dashboard/w/{wid}/{file}` | `widgets.serve_widget` | — | browser/guest route (not a CLI target) |
| 62 | KEYED | GET,POST | `/k/{key}/launcher` | `launcher.api` | — | browser/guest route (not a CLI target) |
| 63 | KEYED | GET | `/k/{key}/dashboard/{f}` | `static` | — | browser/guest route (not a CLI target) |
| 64 | KEYED | GET | `/k/{key}/monengine` | `monengine.redirect` | — | browser/guest route (not a CLI target) |
| 65 | KEYED | GET | `/k/{key}/monengine/{path:path}` | `monengine.serve` | — | browser/guest route (not a CLI target) |
| 66 | KEYED | GET | `/k/{key}/voicetest/voices` | `voicetest.voices` | — | browser/guest route (not a CLI target) |
| 67 | KEYED | GET,POST | `/k/{key}/voicetest/synth` | `voicetest.synth` | — | browser/guest route (not a CLI target) |
| 68 | KEYED | GET | `/k/{key}/avatar-pack/{pack}/{f}` | `avatar_packs.serve` | — | browser/guest route (not a CLI target) |
| 69 | KEYED | GET | `/k/{key}/jevlab/runs` | `jevlab.runs` | — | browser/guest route (not a CLI target) |
| 70 | KEYED | GET,POST,PUT | `/k/{key}/settings` | `settings.api_room` | — | browser/guest route (not a CLI target) |
| 71 | KEYED | GET,POST | `/k/{key}/deck` | `deck.api` | — | browser/guest route (not a CLI target) |
| 72 | KEYED | GET | `/k/{key}/deck/{f}` | `deck.serve` | — | browser/guest route (not a CLI target) |
| 73 | KEYED | GET,POST | `/k/{key}/canvases` | `canvases.api_list` | — | browser/guest route (not a CLI target) |
| 74 | KEYED | GET,POST,PUT | `/k/{key}/canvas/{cid}` | `canvases.api_one` | — | browser/guest route (not a CLI target) |
| 75 | KEYED | GET | `/k/{key}/canvas/{cid}/bg` | `canvases.api_bg` | — | browser/guest route (not a CLI target) |
| 76 | KEYED | GET,POST | `/k/{key}/surface` | `surface.api` | — | browser/guest route (not a CLI target) |
| 77 | KEYED | GET | `/k/{key}/layouts` | `layouts.api_list` | — | browser/guest route (not a CLI target) |
| 78 | KEYED | GET,POST | `/k/{key}/layouts/{name}` | `layouts.api_one` | — | browser/guest route (not a CLI target) |
| 79 | KEYED | GET | `/k/{key}/oracles` | `oracles.redirect` | — | browser/guest route (not a CLI target) |
| 80 | KEYED | GET,PUT | `/k/{key}/oracles/{path:path}` | `oracles.serve` | — | browser/guest route (not a CLI target) |
| 81 | KEYED | GET | `/k/{key}/oscine` | `oscine.redirect` | — | browser/guest route (not a CLI target) |
| 82 | KEYED | GET | `/k/{key}/studio` | `studio_proxy.redirect` | — | browser/guest route (not a CLI target) |
| 83 | KEYED | GET,POST | `/k/{key}/studio/{path:path}` | `studio_proxy.serve` | — | browser/guest route (not a CLI target) |
| 84 | KEYED | GET | `/k/{key}/ear` | `ear.api` | — | browser/guest route (not a CLI target) |
| 85 | KEYED | DELETE,GET,POST,PUT | `/k/{key}/oscine/{path:path}` | `oscine.serve` | — | browser/guest route (not a CLI target) |
| 86 | KEYED | POST | `/k/{key}/shot/{req}` | `shot.upload` | — | browser/guest route (not a CLI target) |
| 87 | KEYED | GET | `/k/{key}/device` | `devices.http_status` | — | browser/guest route (not a CLI target) |
| 88 | KEYED | POST | `/k/{key}/device/request` | `devices.http_request` | — | browser/guest route (not a CLI target) |
| 89 | KEYED | POST | `/k/{key}/device/label` | `devices.http_label` | — | browser/guest route (not a CLI target) |
| 90 | KEYED | GET | `/k/{key}/push` | `push.api_status` | — | browser/guest route (not a CLI target) |
| 91 | KEYED | POST | `/k/{key}/push/subscribe` | `push.api_subscribe` | — | browser/guest route (not a CLI target) |
| 92 | KEYED | POST | `/k/{key}/push/act` | `push.api_act` | — | browser/guest route (not a CLI target) |
| 93 | KEYED | GET | `/k/{key}/v/` | `view_open` | — | browser/guest route (not a CLI target) |
| 94 | KEYED | GET | `/k/{key}/views.json` | `views_json` | — | browser/guest route (not a CLI target) |
| 95 | KEYED | GET | `/k/{key}/board.json` | `board_json` | — | browser/guest route (not a CLI target) |
| 96 | KEYED | GET | `/k/{key}/v/{vid}` | `view_open` | — | browser/guest route (not a CLI target) |
| 97 | MCP |  | `/mcp` | `oauth_gate.?` | — | browser/guest route (not a CLI target) |
| 98 | KA-CANDIDATE | GET,OPTIONS | `/connector/inference/v1/models` | `eclipse_inference.models` | — | browser/guest route (not a CLI target) |
| 99 | KA-CANDIDATE | OPTIONS,POST | `/connector/inference/v1/chat/completions` | `eclipse_inference.chat` | — | browser/guest route (not a CLI target) |
| 100 | EXT | GET | `/oauth/clients/dsh` | `oauth_clients.make_handler.client_metadata` | — | browser/guest route (not a CLI target) |
| 101 | EXT | GET | `/oauth/clients/cog-duet` | `oauth_clients.make_handler.client_metadata` | — | browser/guest route (not a CLI target) |
| 102 | EXT | GET | `/oauth/clients/cog-codex` | `oauth_clients.make_handler.client_metadata` | — | browser/guest route (not a CLI target) |
| 103 | PUBLIC | POST | `/share` | `share.handler` | — | browser/guest route (not a CLI target) |
| 104 | PUBLIC | GET | `/app.webmanifest` | `app.manifest` | — | browser/guest route (not a CLI target) |
| 105 | PUBLIC | GET | `/start` | `app.start` | — | browser/guest route (not a CLI target) |
| 106 | PUBLIC | GET | `/sw.js` | `push_sw` | — | browser/guest route (not a CLI target) |
| 107 | PUBLIC | GET | `/app-icons/{f}` | `app.icon` | — | browser/guest route (not a CLI target) |
| 108 | PUBLIC | GET,POST | `/push/receipt` | `push.api_receipt` | — | browser/guest route (not a CLI target) |
| 109 | PUBLIC | POST | `/push/phone` | `push.api_phone` | — | browser/guest route (not a CLI target) |
| 110 | PUBLIC | POST | `/push/banner` | `push.api_banner` | — | browser/guest route (not a CLI target) |
| 111 | PUBLIC | POST | `/push/test` | `push.api_test` | — | browser/guest route (not a CLI target) |
| 112 | PUBLIC | POST | `/pair` | `pair_new` | — | browser/guest route (not a CLI target) |
| 113 | PUBLIC | GET | `/pair/{code}` | `pair_poll` | — | browser/guest route (not a CLI target) |
| 114 | LOCAL | POST | `/local/pair` | `api_pair` | `pair` | — |
| 115 | LOCAL | GET,POST | `/local/devices` | `devices.api_local` | `device` | — |
| 116 | LOCAL | POST | `/local/connector-enroll` | `connector_enroll.api_local` | `connector-revoke`, `connector-rotate`, `connector-url` | — |
| 117 | LOCAL | POST | `/local/guest-connector` | `guest_connector.api_local` | `guest-connector` | — |
| 118 | LOCAL | GET,POST | `/local/pending` | `local_pending` | `pending` | — |
| 119 | LOCAL | POST | `/local/oauth-consent` | `local_oauth_consent` | — | no CLI |
| 120 | LOCAL | GET,POST | `/local/push` | `push.api_local` | `push` | — |
| 121 | LOCAL | POST | `/local/rooms/{rid}/monengine` | `monengine.api_send` | `monengine` | guard.py alone |
| 122 | LOCAL | POST | `/local/rooms/{rid}/oracles` | `oracles.api_send` | `oracles` | guard.py alone |
| 123 | LOCAL | POST | `/local/rooms/{rid}/oscine` | `oscine.api_send` | `oscine` | guard.py alone |
| 124 | LOCAL | POST | `/local/rooms/{rid}/ear` | `ear.api_local` | `ear` | guard.py alone |
| 125 | LOCAL | POST | `/local/rooms/{rid}/secret-reveal` | `secret_reveal_local` | `secret-reveal` | — |
| 126 | LOCAL | GET,POST | `/local/rooms/{rid}/screenshot` | `shot.api_local` | `screen`, `screenshot` | guard.py alone |
| 127 | LOCAL | GET,POST | `/local/rooms/{rid}/drive` | `drive.api_local` | `drive` | guard.py alone |
| 128 | LOCAL | GET,POST | `/local/rooms/{rid}/statusboard` | `statusboard.api_local` | `statusboard` | guard.py alone |
| 129 | LOCAL | GET,POST | `/local/rooms/{rid}/archive` | `api_archive` | `archive` | — |
| 130 | LOCAL | GET | `/local/archived` | `api_archived_list` | `archived` | — |
| 131 | LOCAL | GET | `/local/github/summons` | `ghsummons.api_summons` | — | no CLI |
| 132 | LOCAL | GET,POST | `/local/dev/{what}` | `api_dev` | `checkpoint`, `dev`, `guard`, `reload`, `restart-plan` | — |
| 133 | LOCAL | GET,POST | `/local/rooms` | `api_rooms` | `handoff`, `open`, `rooms`, `screen` | — |
| 134 | LOCAL | GET,POST | `/local/cog` | `cog_api` | — | no CLI |
| 135 | LOCAL | GET | `/local/home` | `<lambda>` | `home` | — |
| 136 | KEYED | GET,POST | `/h/{hkey}/api/{what}` | `home_api` | — | browser/guest route (not a CLI target) |
| 137 | KEYED | GET | `/h/{hkey}/{f:path}` | `home_static` | — | browser/guest route (not a CLI target) |
| 138 | LOCAL | GET,POST | `/local/rooms/{rid}/say` | `api_say` | `say`, `speech` | — |
| 139 | LOCAL | POST | `/local/rooms/{rid}/post` | `api_post` | `post` | — |
| 140 | LOCAL | GET,POST | `/local/rooms/{rid}/work` | `api_work` | `work` | — |
| 141 | LOCAL | POST | `/local/rooms/{rid}/worker-end` | `workerstage.api_worker_end` | — | no CLI |
| 142 | LOCAL | POST | `/local/rooms/{rid}/worker-note` | `workerstage.api_worker_note` | — | no CLI |
| 143 | LOCAL | GET,POST | `/local/rooms/{rid}/workers` | `workerstage.api_workers` | — | no CLI; guard.py alone |
| 144 | LOCAL | GET,POST | `/local/rooms/{rid}/meeting` | `api_meeting` | `meeting` | — |
| 145 | LOCAL | GET,POST | `/local/rooms/{rid}/heartbeat` | `api_heartbeat` | `hb`, `heartbeat` | — |
| 146 | LOCAL | POST | `/local/rooms/{rid}/bubble` | `api_bubble` | `bubble` | — |
| 147 | LOCAL | POST | `/local/rooms/{rid}/strike` | `api_strike` | `strike` | — |
| 148 | LOCAL | POST | `/local/rooms/{rid}/ask` | `api_ask` | `ask` | — |
| 149 | LOCAL | GET,POST | `/local/rooms/{rid}/prefs` | `api_prefs` | `room` | — |
| 150 | LOCAL | GET,POST | `/local/rooms/{rid}/context` | `api_context` | `room` | — |
| 151 | LOCAL | GET,POST,PUT | `/local/settings` | `api_settings` | — | no CLI |
| 152 | LOCAL | GET,POST,PUT | `/local/rooms/{rid}/settings` | `api_settings` | — | no CLI |
| 153 | LOCAL | GET,POST | `/local/rooms/{rid}/artifact` | `api_artifact` | `artifact` | — |
| 154 | LOCAL | GET,POST | `/local/rooms/{rid}/deck` | `api_deck` | `deck` | — |
| 155 | LOCAL | GET | `/local/canvases` | `canvases.api_local` | `canvas` | — |
| 156 | LOCAL | POST | `/local/rooms/{rid}/canvas` | `api_canvas` | `canvas` | — |
| 157 | LOCAL | GET | `/local/rooms/{rid}/surface` | `api_surface` | — | no CLI |
| 158 | LOCAL | GET,POST | `/local/rooms/{rid}/layouts` | `api_layouts` | `layout` | — |
| 159 | LOCAL | GET,POST | `/local/rooms/{rid}/board` | `api_board` | `board` | — |
| 160 | LOCAL | GET,POST | `/local/rooms/{rid}/agents` | `api_agents` | `agents` | — |
| 161 | LOCAL | GET,POST | `/local/rooms/{rid}/views` | `api_views` | `views` | — |
| 162 | LOCAL | GET | `/local/rooms/{rid}/complete` | `complete_api` | — | no CLI |
| 163 | LOCAL | GET,POST | `/local/rooms/{rid}/checklist` | `api_board` | `checklist` | — |
| 164 | LOCAL | POST | `/local/rooms/{rid}/close` | `api_close` | `close` | — |
| 165 | LOCAL | GET,POST | `/local/rooms/{rid}/members` | `api_members` | `members` | — |
| 166 | LOCAL | GET | `/local/keys` | `api_keys_check` | `keys` | — |
| 167 | LOCAL | GET | `/local/board-check` | `api_board_check` | `board` | — |
| 168 | LOCAL | GET,POST | `/local/people` | `api_people` | `people` | — |
| 169 | LOCAL | GET | `/local/people/presence` | `api_people` | `people` | — |
| 170 | KEYED | WS | `/r/{key}/ear/ws` | `ear.ws_watch` | — | page socket (not a CLI target) |
| 171 | KEYED | WS | `/r/{key}/oscine/bridge` | `oscine.ws_bridge` | — | page socket (not a CLI target) |
| 172 | KEYED | WS | `/r/{key}/ws/pad` | `ws_pad` | — | page socket (not a CLI target) |
| 173 | KEYED | WS | `/k/{key}/ear/ws` | `ear.ws_watch` | — | page socket (not a CLI target) |
| 174 | KEYED | WS | `/k/{key}/oscine/bridge` | `oscine.ws_bridge` | — | page socket (not a CLI target) |
| 175 | KEYED | WS | `/k/{key}/ws/pad` | `ws_pad` | — | page socket (not a CLI target) |

## MCP tools

**Connector, 28 tools** (`mcp_connector.py`, mounted at `/mcp-connector/<key>`): `attach_room`, `await_run`, `canvas_read`, `canvas_snapshot`, `capture`, `close_room`, `create_room`, `delegate_task`, `fetch_message`, `list_pending`, `list_rooms`, `list_runs`, `memory_search`, `node_status`, `observatory_read`, `post_message`, `read_board`, `read_cogdoc`, `read_work_brief`, `rename_room`, `research_search`, `speak`, `speech_status`, `stage_sync`, `stage_view`, `stage_view_refresh`, `stop_speaking`, `write_board`

**Voice, 9 tools** (`stage_voice_mcp.py`): `agents`, `artifact`, `board`, `deck`, `room_prefs`, `show`, `speak`, `speech_status`, `stop_speaking`

## Cross-checks

- **Generator counts reproduce** (print mode): 169 HTTP, 6 WS, 54 `/local`, 46 of 54 `/local` handlers check loopback inline. The eight that rely on `guard.py` alone are marked in the gap column.
- **Kernel route table** (origin/main): 159 unique patterns, 171 call sites. The kernel registers **no** `/local/*` route and **no** `/r/`, `/k/` or `/h/` route.
- **Kernel stage-UI code does handle these prefixes.** It registers no routes, but `internal/engine/serve_stage_ui_guard.go` implements the `/local` and keyed-prefix logic (`:263` `guardListPath = "/local/dev/guard"`, `:383-388` `/local` detection, `:457` prefixes `/r/ /k/ /h/ /pair/`, `:500` POST `/local/dev/guard` handled). `serve_stage_ui_keys.go:199` applies the same keyed prefixes. So the kernel enforces guard and key rules for these surfaces, but it does not route them.
- **Live GET probes** (read-only, `127.0.0.1:7872`): `/local/rooms` 200, `/local/keys` 200, `/local/devices` 200, `/local/cog` 200, `/start` 200, `/v1/x` 404, `/mcp-connector/x/` 403 (auth gate). The served table is live, not only declared.

## Ambiguity and what was inferred

1. **b-1efcad's output spec was not recoverable.** The raw board record `GET /local/rooms/9a78c1/board` gives `text: "Dispatched to a Haiku work thread."`, state `running`. The card has no tagging spec, so I used the workspace's own tag sets (above).
2. **Head.** I used `deploy/live-rook-ctx` at `71766f0`, which is the live Stage's branch and equals local HEAD. `main` was not compared.
3. **Generator dependency.** `api_inventory.py` needs `standardwebhooks`, which is missing from the live `.venv` (`ModuleNotFoundError`). I ran it from a scratch venv. The live venv was not touched.
4. **Per-route disposition is open.** KA / PP / BUNDLE / EXT is left to the RFC; this doc supplies the inventory it will assign against.
