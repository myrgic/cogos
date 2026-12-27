# Stage connector and UI gap list, two tracks (2026-12-12)

| Field | Value |
|---|---|
| Status | Read-only survey. No code changed. Companion to `stage-into-the-kernel-amendment-two-tracks.md`. |
| Stage measured | `myrgic/stage-python` `611027f` (the 2026-12-12 freeze commit, step log Entry 1). The live `stage.py` (pid 4094910) runs from that checkout. |
| Kernel measured | `myrgic/cogos` `origin/main` `645b7e8` |
| Prior work folded in | Parity builds on unmerged branches `parity/room` `5ae9ac3`, `parity/work` `2af0f3c`, `parity/answers` `b86d5fd`, `parity/console-files` `b1d9ddf`, `parity/home` `7c433fe`. Their reviews are in the cog workspace under `.cog/run/reviews/parity-*-haiku-*.json`. Chaz, 19:42Z 2026-12-12, relayed via Cog on Duet: "Fold it in." (relayed at 19:49Z: `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064`) |
| Prior parity list | The Dec 8 parity table: 26 gap rows naming 30 tools. It is not in a repo file. Cog on Duet relayed it by area on 2026-12-12 at 19:49Z, as "26 connector gaps", at `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064`. The relay does not state the 30. Draft 2 pointed to a correction message that does not resolve. The 30 is counted from the prior names in the reconciliation table below: 30 tool names, plus the `refs` argument on `post_message`, which is not a tool. The parity builds that came from it are the branches above. Pointers resolve in the cog workspace with `scripts/cog ctx resolve <pointer>`. |
| Target map | The connector target map, made in Chaz's main chat as a Claude Doc. No document URL is available. Cog on Duet relayed its substance into Stage room 65e38d on 2026-12-12 at 19:51Z: `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321072` (about 70 tools in 10 families, with the marks Port, Gap, Merge, Kernel, New and Held). That relayed text is the version checked here. Where it disagrees with the code, the code wins and the row says **Disagreement**. |
| Author | Cog work thread b-497715 (Opus); draft 2 fixes by b-fa1630 (Opus), per review 1; draft 3 pointer fixes by b-eb37d6 (Opus), per review 2 |

## Headline

- **Track 1 (connector on the kernel, first):** the kernel's stage tool set is empty today (`MCPToolSetStage: {}`, `internal/engine/mcp_tool_sets.go:55-61`). So every one of the **29** connector tools on `mcp_connector.py` is missing there. The 0a inventory and RFC §9 say 28; the 29th, `fetch_attachment`, landed after `71766f0`. The 9 voice-server tools are missing too, as are the 30 gap names and the new families. Section T1 covers 52 rows, one per tool or tool pair, in the target map's 10 families. It marks **7 disagreements** with the map or the prior parity list (T1 #7, 11, 15, 18, 22, 24, 51) and **5 survey-only findings** (the reconciliation table's last 5 rows). Two of the findings (`fetch_attachment`, MCP Events) are the same items as disagreements #15 and #51, seen from the other list, so there are 10 distinct differences. The reconciliation rows marked **Disagreement** repeat T1 rows and are not counted again. Track 2 adds 1 more disagreement (T2.3 #9).
- **Track 2 (UI on the kernel's UI server, later):** of the 118 distinct routes in `stage.py`'s route table (51 keyed `/r/` routes, each with a `/k/` twin, plus 67 others), **64 are UI-only** with no connector tool. Another 13 are device-bound (Held off the connector by design), 12 are static assets, 12 are partial (a tool exists but covers less), 4 are covered, 4 are internal callbacks and 3 are OAuth client metadata documents. That leaves 6 rows in no bucket: 3 connector-facing ones (the `/mcp` door and the two inference API routes), 1 kernel callback (`/local/oauth-consent`), and the pad socket and home API rows, which are broken out in §T2.2 and §T2.3. The pad socket adds 34 client-to-server types (§T2.2) and the home API adds 13 `what` values (§T2.3). Track 2 does not block Track 1.
- **Places the connector does not go through the same path as the UI** (it either has its own path or reads a store directly): `list_runs` and `await_run` (board cards and process memory, not `/v1/runs`), `observatory_read` (raw scan of the kernel ledger files), `read_cogdoc` (direct file read), `capture` (direct inbox write), `memory_search` and `research_search` (subprocess to the `cog` CLI), `fetch_attachment` (its own file read and private-file gate, not `serve_file`), and `attach_room` bindings (a store only the connector has, with no RFC §8 row). The UI has the opposite case: the board route has ops the connector lacks (T1 #21).

## T1. Track 1: connector completeness on the kernel

Kernel column: every row is absent from the stage set at `645b7e8`. The column names the nearest kernel surface, which is either operator-only (`cog_*` and `mod3_*` on the unscoped server) or HTTP with no MCP tool. "Prior build" means an unmerged stage-python parity branch. Its code is prior art, not a dependency, and stage-python stays frozen.

### 1. Rooms

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 1 | `list_rooms` | Port | mcp_connector.py:2067 → `_rooms_payload` :1034 (in-process ROOMS) | `GET /v1/rooms` `serve_rooms.go:32` (HTTP, not an MCP tool) | — |
| 2 | `create_room` | Port | mcp_connector.py:2025 → `OPEN_ROOM` = `stage.open_room` `stage.py:1211` | `POST /v1/rooms` `serve_rooms.go:33` | Same call path as the UI (`/local/rooms` POST, `stage.py:1267`). The UI POST has `app`, `acp_session`, `source_session` and `private` args the tool lacks. |
| 3 | `attach_room` | Port | mcp_connector.py:1098; bindings persisted to `STATE/connector-bindings.json` (mcp_connector.py:77), 24 h TTL (:76) | none | The binding store is connector-only state. **RFC §8 has no row for it.** Bindings are 16-bit (`CW-` + 4 hex, :1163) and record `client`, which ADR `identity-notary-and-connector-projection` Decision 5 says should become 128-bit and seat-bound. The amendment (§6) keeps them in Python and opens a separate kernel namespace instead of moving them. |
| 4 | `rename_room` | Port | mcp_connector.py:2391 → `_rename` :1992 sets `room.title`, `save_rooms()` | no rename op: room ops are `create|set|append|archive` (`room_board.go:503`) | **Connector-only today**: no UI route renames a room. The desk `rename` (`desk.html:270`) names a paired *screen*. The kernel needs a room-metadata op. |
| 5 | `close_room` | Port | mcp_connector.py:2361 → `CLOSE_ROOM` = `stage.close_room` `stage.py:1829`; Chaz rooms raise a second factor (`_second_factor` :1931) | `archive` is a read (`serve_rooms.go:38`); no close op | The second factor is a pending item answered on a paired device: the *raise* ports, the *answer* is Held. |
| 6 | read_settings / write_setting | Gap | UI: `/local/settings`, `/local/rooms/{rid}/settings` → `api_settings` `stage.py:1529`; `/r/{key}/settings` → `settings.api_room` `settings.py:686`. Prior build: `connector_room.py:114,129` (parity/room `5ae9ac3`, approved) | none | The prior build calls `settings.put`, never `put_from_page`; page-only keys stay page-only (`stage.py:729-735`). |
| 7 | set_room_pref (+ voice `room_prefs`) | Gap + Merge | UI: socket `prefs` `stage.py:600`; `/local/rooms/{rid}/prefs` `api_prefs` `stage.py:1478`; voice `room_prefs` `stage_voice_mcp.py:119`. Prior build: `connector_room.py:86` | none | **Disagreement:** the prior build also made `read_room_prefs` (`connector_room.py:74`), which neither the prior parity list nor the target map names. Survey keeps it, because the UI GET exists. |
| 8 | read_room_context / write_room_context | Gap | UI: `/local/rooms/{rid}/context` `api_context` `stage.py:1508` (budget, `op: refocus`). Prior build: `connector_room.py:164,176` | none | — |
| 9 | `read_members` | Gap (read-only) | UI: `/local/rooms/{rid}/members` `api_members` `stage.py:1783`. Prior build: `connector_room.py:253` | no members op | The writes (add, remove, rotate-key, single_use) are Held. |
| 10 | `list_views` | Gap | UI: `/local/rooms/{rid}/views` `api_views` `stage.py:285`, `/r/{key}/views.json` `stage.py:265`. Prior build: `connector_room.py:240` | none | View writes (add, remove, reset) are not in the target map. Survey reads them as UI arrangement, so Track 2. |
| 11 | `desk_layout` | Gap (low) | UI: `/h/{hkey}/api/desk` GET/POST `stage.py:1084,1088`. Prior build: `read_desk` / `write_desk` `connector_home.py:495,510` (parity/home, **no review verdict on file**) | none | **Disagreement:** the target map has one name and the prior build has two. Survey reads desk layout as Track 2 (it arranges a UI) and keeps it only because the map lists it. |

### 2. Messages

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 12 | `stage_sync` | Port | mcp_connector.py:1205; reads `room.history` in process, `board_op("list")`, `work_status` | `GET /v1/rooms/{room}/entries` `serve_rooms.go:34`, `/wait` :39 | The cursor, the `kinds=final` filter and board-change hashing are connector logic. History stays in Python until the room moves. |
| 13 | `post_message` | Port (+files, refs) | mcp_connector.py:1435 → `_submit` :1897 → `room.submit` `rooms.py:1123`; rate limit `_post_rate_allow` :1420 | `POST /v1/rooms/{room}/entries` `serve_rooms.go:35` | Same path as the pad `chat` (`stage.py:623-634`) and `/local/rooms/{rid}/post` (`stage.py:1324`). The pad sends files and refs (`stage.py:624,632`); the tool sends neither. Prior build 4 added them (`parity/console-files` `b1d9ddf`, unmerged). |
| 14 | `fetch_message` | Port | mcp_connector.py:1282 | entries API | — |
| 15 | `fetch_attachment` | Port | mcp_connector.py:1293; opens `meta["path"]` from disk | `GET /v1/blobs/{digest}` `serve_blocks.go:44` | **Disagreement on the count:** this is the 29th connector tool. It landed after the 0a inventory (`71766f0`), so RFC §9's frozen list ("the phase 0a inventory is the frozen list") is one short. **Separate gate:** it reads the file itself and refuses private files, while the UI's `serve_file` (`stage.py:386`) serves private files to paired devices. |
| 16 | `upload_file` | Gap | UI: `/r/{key}/upload` `upload` `stage.py:354`. Prior build 4: `connector_console_files.py` (`b1d9ddf`) | blobs | Inherited review defect (build 4, request_changes): the tool and the HTTP route do not share validation and storage, though the commit said they did (`.cog/run/reviews/parity-console-files-haiku-f9d7ba3..b1d9ddf.json` finding 1). |
| 17 | `respond` | Gap | UI: socket `respond` `stage.py:717-721` (`flush_address` / `Room.respond` `rooms.py:1228`). Prior build: `connector_room.py:197` | none | Answer-type: needs an ownership check and once-only delivery (inherited constraint). |
| 18 | list_conversations / read_conversation | Gap; map says Kernel-4 alias | UI: `/h/{hkey}/api/sessions`, `session` `stage.py:1162,1166` → `list_sessions` `stage.py:888` (SQL over Hermes `state.db`), `session_messages` :932. Prior build: `connector_home.py:126,174` | `cog_list_conversations` `internal/conversations/mcp_tools.go:74`; `cog_read_conversation` `mcp_server.go:481` | **Disagreement:** an alias would not be an equivalent. The kernel tools read the observatory index and the per-session turn sidecar (`.cog/run/turns/<sid>.jsonl`). The Stage reads Hermes `state.db` sessions, filtered by `LISTED_SOURCES` and private-room visibility. Different store, filter and shape (amendment question A5). |
| 19 | `continue_conversation` | Gap | UI: `/h/{hkey}/api/continue` `stage.py:1169`. Prior build: `connector_home.py:197` | none | — |

### 3. Board

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 20 | `read_board` | Port | mcp_connector.py:1630 → `room.board_op("list")` | `GET /v1/rooms/{room}/board` `serve_rooms.go:37` | — |
| 21 | write_board (+ voice `board`) | Port + Merge | mcp_connector.py:2413; ops `add|set|done|remove`, 4 sections (:1810-1811) | `POST /v1/rooms/{room}/ops` `serve_rooms.go:36` (`create|set|append|archive`) | **Gap the map misses:** the UI route `/local/rooms/{rid}/board` (`api_board` `stage.py:1630`) also has `collect`, `ack`, `clear-done`, `force_state`, `self_note` and `fields`. The voice `board` (`stage_voice_mcp.py:164`) goes through that `/local` route. |
| 22 | list_pending (widened) | Port, widened | mcp_connector.py:2083 → `_pending_snapshot` :896 over `waiting_on_you.in_scope` | none | **Disagreement:** the tool is already cross-room (`_pending_snapshot` walks every visible room, :921-925). The widening is a *source* change (RFC §6.3 needs-you inbox, RFC question 5), not a scope change. |
| 23 | `answer_board_item` | Gap (plain items only) | UI: socket `board-answer` `stage.py:669` → `board_answer.handle` `board_answer.py:210`. Prior build: `connector_answers.py:108` (`b86d5fd`) | none | Inherited (answers review, request_changes): the ownership check compared against the shared `CONNECTOR_BY`, so one seat could answer another's thread. The claim was released after a delivery that may already have happened, so a double answer was possible. Approval waits, pair cards and drive cards were not explicitly refused. (The verdict's red test, finding 4, is a rename test, `test_rename_chaz_room_raises_and_does_not_rename`, that fails at the base too. It is not an answers defect.) |
| 24 | `answer_ask` | Gap (plain asks only) | UI: socket `answer` `stage.py:742-749` (`room.wait` futures). Prior build: `connector_answers.py:225` | none | **Disagreement:** the prior build also made `list_asks` (`connector_answers.py:213`). Neither list names it, but `answer_ask` cannot be used without it. Survey adds it. |
| 25 | `boards_overview` | Gap | UI: `/h/{hkey}/api/boards` GET `stage.py:1109`. Prior build: `connector_home.py:237` | none | The desk's card POST (`stage.py:1114`) is covered per room by `delegate_task`. |
| 26 | `read_collab` | Gap | UI: `/r/{key}/collab` `collab_api` `stage.py:318`; `/h/{hkey}/api/collab` :1111. Prior build: `connector_home.py:279` | none | The collab *approve* actions are Held. |

### 4. Work

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 27 | `delegate_task` | Port | mcp_connector.py:1663 → `room.work` `work.py:736` | `POST /v1/runs` `serve_runs.go:30` (Python uses it only behind `STAGE_RUNS_KERNEL`, off) | Same path as `/local/rooms/{rid}/work` (`stage.py:1413`). The UI route also takes `force`, `fork`, `runtime` and `force_tier`. |
| 28 | `list_runs` | Port | mcp_connector.py:1731; in-memory `_FRONT_RUNS` (:89) plus board cards (`_work_run_state` :1716) | `GET /v1/runs` `serve_runs.go:27` | **Does not use the shared API:** it reads board cards and process memory, not `/v1/runs`. Front-run state is inferred (docstring :1736). |
| 29 | `await_run` | Port | mcp_connector.py:1763; polls about every 1 s up to 55 s | `GET /v1/runs/events` :28 | Its docstring (:1775) says the kernel-run signal is off on this node. |
| 30 | `read_work_brief` | Port | mcp_connector.py:1338 | `GET /v1/runs/{id}` :29 | — |
| 31 | `stop_work` | Gap | UI: socket `work-stop` `stage.py:639`; `/local/rooms/{rid}/work {cancel}` `stage.py:1413`. Prior build: `connector_work.py:103` (`2af0f3c`, request_changes) | `POST /v1/runs/{id}/cancel` :33 | **Inherited, mandatory:** refuse a call that names no thread. `room.cancel_work(None)` stops every running thread, the owner's live turn included (work review finding 1). `all=True` also cancelled the owner's running threads (finding 2). |
| 32 | `worker_control` | Gap | UI: socket `worker` `stage.py:647` → `workerstage.supervisor_op` `workerstage.py:320`; `/local/rooms/{rid}/workers` :287. Prior build: `connector_work.py:143` | `/v1/runs/{id}/steer`, `/cancel` | Inherited: only `steer` was ownership-gated, not `pause`, `resume` or `stop` (finding 10). The steer check keyed on the shared attribution `by` (finding 5). |
| 33 | `list_workers` | Gap | UI: `/local/rooms/{rid}/workers` GET; socket `workers` push. Prior build: `connector_work.py:182` | `GET /v1/runs` | Inherited: it reshaped the socket envelope (finding 4). |
| 34 | list_agents / agent_op (+ voice `agents`) | Gap + Merge | UI: socket `agent` `stage.py:641`; `/local/rooms/{rid}/agents` `api_agents` `stage.py:1646` → `agent_op` `agents.py:770`; voice `agents` `stage_voice_mcp.py:146`. Prior build: `connector_work.py:199,233` | `cog_list_agents` `mcp_server.go:456` (operator set; kernel agents, not room agents) | Inherited: shape mismatch with the GET route (finding 3), and save-on-error differed (finding 7). `cog_list_agents` is not an alias. |
| 35 | read_lanes / read_elsewhere | Gap | UI: socket `lanes` `stage.py:653`, `elsewhere` :655 (detail only on paired screens). Prior build: `connector_work.py:254,269` | none | The review said the detail refusal was right (finding 8). |
| 36 | `run_console` | Gap (own owner checks) | UI: pad `chat` with `!`, `!k`, `/heartbeat` `stage.py:613-622` → `console.run` `console.py:386`. Prior build 4: `connector_console_files.py:79-84` refuses `!yolo`, `!mode`, `!restart`, `!work-stop` | none | Inherited test defect (build 4): `test_kernel_verbs_stay_gated_as_console_gates_them` monkeypatches `console.kernel_verbs`, so it never runs the real grant gate. The test checks nothing (finding 2). |

### 5. Memory/node

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 37 | `memory_search` | Port (Kernel-4 alias) | mcp_connector.py:391; subprocess `cog memory search` → daemon `GET /memory/search` (`scripts/cog:143`) | `cog_search_memory` `mcp_server.go:344` | It already reaches the kernel, but through a subprocess. The frozen result shape needs an adapter over the kernel tool. |
| 38 | `read_cogdoc` | Port (Kernel-4 alias) | mcp_connector.py:492; `open()` under `.cog/mem` | `cog_read_cogdoc` `mcp_server.go:349` | **Does not use the shared API:** a direct file read. The frozen shape (section selection, PDF refusal, `truncated`) needs an adapter. |
| 39 | `research_search` | Port | mcp_connector.py:456; `cog memory search` plus a filename-only PDF walk | `cog_search_memory` | — |
| 40 | `observatory_read` | Port | mcp_connector.py:602; reads `.cog/ledger/*/events.jsonl` and `.cog/run/*.jsonl` line by line (:541-580) | `cog_read_ledger` :407, `cog_search_traces` :506 | **Does not use the shared API:** a raw file scan of the kernel's own ledger, which the kernel serves. |
| 41 | `node_status` | Port | mcp_connector.py:385; subprocess `cog health` | `cog://kernel/status` (`mcp_kernel_status.go`), `cog_get_state` :364 | — |
| 42 | `capture` | Port | mcp_connector.py:2554; `O_EXCL` write into `.cog/mem/working/cogdot-inbox` (:2549), gated by `connector_seats.seat_has_cap` | `cog_ingest` :437 (membrane policy) | **Does not use the shared API:** it writes the inbox directly. |

### 6. Views

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 43 | stage_view / stage_view_refresh | Port | mcp_connector.py:2163, :2211; `ui://stage/view/v1` resource :2145 (+ OpenAI variant :2153); sources `genui.py:226-230` | no `ui://` resources (only `cogos://` and `cog://`, `mcp_server.go:588-617`) | RFC §9 keeps `ui://stage/view/v1` as an alias. |
| 44 | canvas_read / canvas_snapshot | Port | mcp_connector.py:1362, :1382 → `canvases.get` / `render_png` | none | — |
| 45 | canvas_list / canvas_write | Gap | UI: `/r/{key}/canvases`, `/canvas/{cid}` `canvases.py:445,472`; `/local/canvases` :533; `/local/rooms/{rid}/canvas` `stage.py:1560`. Prior build: `connector_home.py:317,344` | none | The prior home build needed five fix rounds for hidden-canvas leaks (`1a7be87`..`7c433fe`), so the visibility filter is load-bearing. |
| 46 | read_deck / write_deck (+ voice `deck`) | Gap + Merge | UI: `/r/{key}/deck` `deck.py:286`; `/local/rooms/{rid}/deck` `deck.py:330`; voice `deck` `stage_voice_mcp.py:90`. Prior build: `connector_home.py:404,436` | none | — |

### 7. UI artifacts

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 47 | ui_list, ui_open, ui_data, a2ui_action, ui_refresh (+ voice `artifact`, `show`) | New + Merge | voice `artifact`, `show` `stage_voice_mcp.py:78,111` → `/local/rooms/{rid}/artifact` `stage.py:1586` | `GET /v1/ui/artifacts` `serve.go:363` (HTTP); no MCP tools; no `ui://cogos/app/v1` | Planned by RFC §9. No precedent on the HTTP connector. |

### 8. Voice

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 48 | speak / speech_status / stop_speaking (+ voice copies) | Port + Merge | mcp_connector.py:1501, :1520, :1534 → `room.say` / `speech_status` / `speech_stop`; voice copies `stage_voice_mcp.py:62,131,139` → `/local/rooms/{rid}/say` `stage.py:1456` | `mod3_speak` / `mod3_stop` / `mod3_status` `mcp_modality_proxy.go:136-175` (operator set) | Not an alias: the kernel tools speak on the node, while the Stage tools speak *into a room*, with `to` audience routing over mod3. |
| 49 | `meeting_control` | Gap | UI: socket `meeting` `stage.py:707`; `/local/rooms/{rid}/meeting` `stage.py:1373`. Prior build: `connector_room.py:215` | none | — |

### 9. Declarations

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 50 | read_declaration, declare, commit, reconcile (+ workflow subset, shape open) | New | none | no MCP tools; `cog_write_config` / `cog_rollback_config` `mcp_server.go:496,501` are operator-only and edit `kernel.yaml`, not HCL | Bears on where slice 0.1 lives (b-873cc4). Flagged, not resolved. |

### 10. Events

| # | Tool | Mark (target map) | stage-python today (`mcp_connector.py` unless named) | Kernel today | Survey note / disagreement |
|---|---|---|---|---|---|
| 51 | `subscribe_events` | New | MCP Events protocol **methods**: `events/list|subscribe|unsubscribe` `mcp_events.py:700-708`; one event, `room.cog_message` (:46); webhook `deliver_event` :536; store `STATE/mcp_events.json` (:730) | `cog_tail_events` :417, `cog_read_events` :412 (operator) | **Disagreement:** the map calls this new. It exists today as protocol methods, and the frozen-contract rule (RFC §9) means `events/subscribe` must keep working as a method. A tool can be added beside it, not instead. |
| 52 | `read_presence` | New | UI only: `/local/people/presence` `stage.py:1682`; socket `presence` push | none | — |

### Held: never on the connector (out of Track 1 scope by design, not "not built yet")

| Held item | Where it lives in stage-python | Why it stays off |
|---|---|---|
| Pairing and devices | `/pair`, `/pair/{code}` `stage.py:794,808`; `/local/pair` :830; `/local/devices` `devices.py:507`; `/r/{key}/device*` `devices.py:447-497`; pad `answer` to a pairing card `stage.py:736` | trust root |
| Approvals (the grant-level act) | pad `answer` on `_approval_waits` `stage.py:742-745`; `/r/{key}/push/act` `push.py:341`; collab approve | trust root. They may be *projected* without projecting the grant; that design is coming from Duet (forward pointer) |
| Answering a pending item from elsewhere | pad `pending-answer` `stage.py:659`; `/local/pending` answer path refuses non-paired `stage.py:2221-2226` | second factor |
| Edit mode | pad `edit-mode` `stage.py:727`; console `!mode`, `!yolo` | what an agent may do unasked |
| Secret reveal | `/r/{key}/reveal*` `stage.py:2388`; `/local/rooms/{rid}/secret-reveal` :2407 | secret |
| Member add, role, rekey | `/local/rooms/{rid}/members` `stage.py:1783`; `/local/people` :1682 | trust root (`read_members` alone is on the connector) |
| Device-local surfaces | presence socket and beats; heard band (`/hear`, `vad`, `barge`, `heard-discard`); push-subscribe; app-rooms and app-pages | no meaning off a paired screen |
| Operator `cog_*` tools | the unscoped kernel server (`mcp_tool_sets.go:4-13`) | separate catalog. Verified: a named set is never the operator server (`serverForToolSet`, `mcp_tool_sets.go:163-170`), and an unrecognised set gets the shared empty server (`scopedLocked`, :188-200, fail closed) |
| Tool-set choice | `WithMCPToolSet` doc (`mcp_tool_sets.go:65-75`): never derived from caller input | **Not yet enforced by a caller:** no non-test code calls `WithMCPToolSet` at `645b7e8`, so the rule is documented but nothing wires it. The phase 1 listener route must, and the gate test lists the catalog per principal (RFC §9) |
| ACP `session/request_permission` | `Room.on_permission`; relayed only to the paired surface | no agent approves another agent |

### Inherited constraints from the parity builds (proposed as binding on the kernel versions, by this amendment)

These come from Haiku reviews of unmerged branches. Making them binding is this amendment's proposal, not a ruling.

1. **`stop_work` refuses a call that names no thread** (work review finding 1: a bare call stopped the owner's live turn). `all=True` must not cancel threads the caller does not hold (finding 2).
2. **Answer tools (`answer_board_item`, `answer_ask`, `respond`) check ownership and deliver once.** Ownership keys on the seat (`act.sub`), not the shared connector `by` (answers review finding 2; work finding 5). The claim must be held until delivery is known, and released only on a failure known to be *before* delivery (answers finding 3).
3. **`worker_control` gates every op, not only `steer`** (work finding 10).
4. **Result shapes match the UI route they mirror**, or the doc says why (work findings 3 and 4).
5. **Visibility filters on canvas, deck and desk are load-bearing** (parity/home took five fix rounds for hidden-id leaks).
6. **Review status of the prior builds:** build 3 (`parity/room`) was approved. Build 4 (`parity/console-files`) got request_changes: it overclaimed shared code (finding 1), and its test `test_kernel_verbs_stay_gated_as_console_gates_them` checks nothing (finding 2). Build 5's ordinal is not recorded in its commits; Duet's relay says it has no verdict, and the one branch with no review file on disk is `parity/home`, so this doc treats `parity/home` as **unreviewed**. `parity/work` and `parity/answers` got request_changes. The answers verdict's red test predates its range and is a rename test (finding 4). No parity branch is merged into the frozen `611027f`.

### Reconciliation against the prior parity list (26 gap rows, 30 names; source in the header)

| Prior name | Survey reading | Agrees? |
|---|---|---|
| list_conversations, read_conversation | gap. The map calls them kernel aliases, but the kernel tools read a different store (T1 #18) | **Disagreement with the map** |
| continue_conversation, boards_overview, read_collab | gap | yes |
| desk_layout | gap, but Track 2 in nature. The prior build has two tools, `read_desk` and `write_desk` | **Disagreement (shape and track)** |
| upload_file | gap | yes |
| refs on post_message | gap. Files too: the pad sends both | **Widened** |
| run_console, answer_board_item, answer_ask, respond | gap | yes. `answer_ask` also needs `list_asks`, which the prior build made and the list omits (**Disagreement**) |
| stop_work, worker_control, list_workers, agent_op, list_agents, read_lanes, read_elsewhere | gap | yes |
| set_room_pref, read_settings, write_setting, read_room_context, write_room_context, meeting_control | gap. The prior build also made `read_room_prefs` | **Disagreement (one more tool)** |
| list_views, canvas_list, canvas_write, read_deck, write_deck, read_members | gap | yes |
| (not on the list) `rename_room` | connector-only today, and the kernel has no rename op | **Survey finding** |
| (not on the list) board ops `collect`, `ack`, `clear-done`, `force_state`, `self_note`, `fields` | UI route has them, `write_board` does not (T1 #21) | **Survey finding** |
| (not on the list) `fetch_attachment` | the 29th connector tool, missing from the frozen list | **Survey finding** |
| (not on the list) MCP Events methods | exist today as protocol methods, not a tool (T1 #51) | **Survey finding** |
| (not on the list) `attach_room` binding store | connector state with no RFC §8 row | **Survey finding** |

## T2. Track 2: the UI. Routes with no connector equivalent (scopes Track 2 only)

Every row is one route in `stage.py`'s route table (`stage.py:2429-2569`, registration line first, handler definition second). A `/r/` row stands for its `/k/` twin as well. Status values: **UI-only** (no connector tool), **partial** (a tool covers part of it, named in the tool column), **covered**, **device-bound** (Held by design), **static** (assets the kernel serves as files), **internal** (callbacks, not a capability), and the connector-facing doors.

### T2.1 HTTP and websocket routes (118 distinct routes)

| # | Method | Route | Registered → handler | Status | Nearest connector tool | Note |
|---|---|---|---|---|---|---|
| 1 | POST | `/r/{key}/upload (+`/k/`)` | `stage.py:2431` → `upload` `stage.py:354` | UI-only | — | no connector tool attaches a file to a room; post_message is text-only |
| 2 | GET | `/r/{key}/dashboard/files/{fid} (+`/k/`)` | `stage.py:2432` → `serve_file` `stage.py:386` | partial | `fetch_attachment` (`mcp_connector.py:1293`) | connector reads only files attached to a message, refuses private files outright; UI serves private files to paired devices |
| 3 | GET | `/r/{key}/reveal (+`/k/`)` | `stage.py:2433` → `secret_reveal_api` `stage.py:2388` | device-bound | — | one-time secret reveal; deliberately browser+paired-device only |
| 4 | GET | `/r/{key}/reveal/{id} (+`/k/`)` | `stage.py:2434` → `secret_reveal_api` `stage.py:2388` | device-bound | — | same |
| 5 | GET | `/r/{key}/dashboard/energy-data/{name} (+`/k/`)` | `stage.py:2435` → `energy_data` `stage.py:2375` | UI-only | — | energy dashboard data |
| 6 | POST | `/r/{key}/hear (+`/k/`)` | `stage.py:2436` → `hear` `hearing.py:69` | device-bound | — | live audio in (STT); voice moves to mod3 per RFC §2 |
| 7 | GET | `/r/{key}/complete (+`/k/`)` | `stage.py:2437` → `complete_api` `stage.py:300` | UI-only | — | console completion popup |
| 8 | GET, POST | `/r/{key}/cog (+`/k/`)` | `stage.py:2438` → `cog_api` `stage.py:330` | partial | `node_status` (`mcp_connector.py:385`) | Cog widget state + POST ground-check; node_status is `cog health` only |
| 9 | GET, POST | `/r/{key}/collab (+`/k/`)` | `stage.py:2439` → `collab_api` `stage.py:318` | UI-only | — | collaborator feed + approve/show actions |
| 10 | GET | `/r/{key}/dashboard/vad/{f} (+`/k/`)` | `stage.py:2440` → `vad_static` `stage.py:197` | static | — | page asset |
| 11 | GET | `/r/{key}/dashboard/themes/{name} (+`/k/`)` | `stage.py:2441` → `theme_static` `stage.py:191` | static | — | page asset |
| 12 | GET | `/r/{key}/dashboard/art/{aid}/ (+`/k/`)` | `stage.py:2442` → `serve_artifact` `widgets.py:180` | UI-only | — | room artifact page; stage_view renders only genui sources, not artifacts |
| 13 | GET | `/r/{key}/dashboard/w/{wid}/{file} (+`/k/`)` | `stage.py:2443` → `serve_widget` `widgets.py:203` | static | — | builtin widget files |
| 14 | GET, POST | `/r/{key}/launcher (+`/k/`)` | `stage.py:2444` → `launcher_mod.api` `launcher.py:153` | UI-only | — | launcher list + POST opens an item into the room |
| 15 | GET | `/r/{key}/dashboard/{f} (+`/k/`)` | `stage.py:2445` → `static` `stage.py:208` | static | — | page shell |
| 16 | GET | `/r/{key}/monengine (+`/k/`)` | `stage.py:2446` → `monengine.redirect` `monengine.py:142` | UI-only | — | app redirect |
| 17 | GET | `/r/{key}/monengine/{path:path} (+`/k/`)` | `stage.py:2447` → `monengine.serve` `monengine.py:104` | UI-only | — | app + packs |
| 18 | GET | `/r/{key}/voicetest/voices (+`/k/`)` | `stage.py:2448` → `voicetest.voices` `voicetest.py:48` | UI-only | — | mod3 voice list (voice track, mod3) |
| 19 | GET, POST | `/r/{key}/voicetest/synth (+`/k/`)` | `stage.py:2449` → `voicetest.synth` `voicetest.py:67` | UI-only | — | mod3 synth test (voice track, mod3) |
| 20 | GET | `/r/{key}/avatar-pack/{pack}/{f} (+`/k/`)` | `stage.py:2450` → `avatar_packs.serve` `avatar_packs.py:51` | static | — | avatar model files |
| 21 | GET | `/r/{key}/jevlab/runs (+`/k/`)` | `stage.py:2451` → `jevlab.runs` `jevlab.py:78` | UI-only | — | JevLab ladder runs, live |
| 22 | GET, PUT, POST | `/r/{key}/settings (+`/k/`)` | `stage.py:2452` → `settings.api_room` `settings.py:686` | UI-only | — | room + owner settings read/write; no connector tool |
| 23 | GET, POST | `/r/{key}/deck (+`/k/`)` | `stage.py:2453` → `deck.api` `deck.py:286` | UI-only | — | notes deck list/add/update/delete/keep |
| 24 | GET | `/r/{key}/deck/{f} (+`/k/`)` | `stage.py:2454` → `deck.serve` `deck.py:314` | UI-only | — | note png/json |
| 25 | GET, POST | `/r/{key}/canvases (+`/k/`)` | `stage.py:2455` → `canvases.api_list` `canvases.py:445` | partial | `canvas_read` (`mcp_connector.py:1362`) | connector reads one canvas; cannot list or create |
| 26 | GET, PUT, POST | `/r/{key}/canvas/{cid} (+`/k/`)` | `stage.py:2456` → `canvases.api_one` `canvases.py:472` | partial | `canvas_read` (`mcp_connector.py:1362`) | connector reads; cannot PUT/POST ops |
| 27 | GET | `/r/{key}/canvas/{cid}/bg (+`/k/`)` | `stage.py:2457` → `canvases.api_bg` `canvases.py:513` | partial | `canvas_snapshot` (`mcp_connector.py:1382`) | snapshot renders whole canvas; no bg image read |
| 28 | GET, POST | `/r/{key}/surface (+`/k/`)` | `stage.py:2458` → `surface.api` `surface.py:71` | UI-only | — | Surface drawing get/save |
| 29 | GET | `/r/{key}/layouts (+`/k/`)` | `stage.py:2459` → `layouts_mod.api_list` `layouts.py:360` | UI-only | — | layout specs list |
| 30 | GET, POST | `/r/{key}/layouts/{name} (+`/k/`)` | `stage.py:2460` → `layouts_mod.api_one` `layouts.py:367` | UI-only | — | layout spec get/put |
| 31 | GET | `/r/{key}/oracles (+`/k/`)` | `stage.py:2461` → `oracles.redirect` `oracles.py:411` | UI-only | — | app redirect |
| 32 | GET, HEAD, PUT | `/r/{key}/oracles/{path:path} (+`/k/`)` | `stage.py:2462` → `oracles.serve` `oracles.py:339` | UI-only | — | app + PUT packs |
| 33 | GET | `/r/{key}/oscine (+`/k/`)` | `stage.py:2463` → `oscine.redirect` `oscine.py:179` | UI-only | — | app redirect |
| 34 | GET | `/r/{key}/studio (+`/k/`)` | `stage.py:2464` → `studio_proxy.redirect` `studio_proxy.py:238` | UI-only | — | app redirect |
| 35 | GET, HEAD, POST | `/r/{key}/studio/{path:path} (+`/k/`)` | `stage.py:2465` → `studio_proxy.serve` `studio_proxy.py:172` | UI-only | — | studio sidecar proxy |
| 36 | GET | `/r/{key}/ear (+`/k/`)` | `stage.py:2466` → `ear_mod.api` `ear.py:276` | UI-only | — | ear hub status (voice track, mod3) |
| 37 | WS | `/r/{key}/ear/ws (+`/k/`)` | `stage.py:2467` → `ear_mod.ws_watch` `ear.py:288` | device-bound | — | WS live ear frames |
| 38 | WS | `/r/{key}/oscine/bridge (+`/k/`)` | `stage.py:2468` → `oscine.ws_bridge` `oscine.py:186` | device-bound | — | WS Oscine bridge |
| 39 | GET | `/r/{key}/oscine/{path:path} (+`/k/`)` | `stage.py:2469` → `oscine.serve` `oscine.py:129` | UI-only | — | Oscine app + API |
| 40 | POST | `/r/{key}/shot/{req} (+`/k/`)` | `stage.py:2471` → `shot_mod.upload` `shot.py:246` | device-bound | — | a screen uploads its picture on request |
| 41 | GET | `/r/{key}/device (+`/k/`)` | `stage.py:2472` → `devices.http_status` `devices.py:497` | device-bound | — | is this browser paired |
| 42 | POST | `/r/{key}/device/request (+`/k/`)` | `stage.py:2473` → `devices.http_request` `devices.py:447` | device-bound | — | ask to pair this screen |
| 43 | POST | `/r/{key}/device/label (+`/k/`)` | `stage.py:2474` → `devices.http_label` `devices.py:479` | device-bound | — | name this screen |
| 44 | GET | `/r/{key}/push (+`/k/`)` | `stage.py:2475` → `push.api_status` `push.py:310` | UI-only | — | push status / VAPID public key |
| 45 | POST | `/r/{key}/push/subscribe (+`/k/`)` | `stage.py:2476` → `push.api_subscribe` `push.py:321` | device-bound | — | store a push subscription |
| 46 | POST | `/r/{key}/push/act (+`/k/`)` | `stage.py:2477` → `push.api_act` `push.py:341` | UI-only | — | act on a notification button (an approval path) |
| 47 | GET | `/r/{key}/v/ (+`/k/`)` | `stage.py:2478` → `view_open` `stage.py:247` | static | — | view chooser |
| 48 | GET | `/r/{key}/views.json (+`/k/`)` | `stage.py:2479` → `views_json` `stage.py:265` | UI-only | — | views list for frame.js |
| 49 | GET | `/r/{key}/board.json (+`/k/`)` | `stage.py:2480` → `board_json` `stage.py:273` | covered | `read_board` (`mcp_connector.py:1630`) | same room.board_op list path |
| 50 | GET | `/r/{key}/v/{vid} (+`/k/`)` | `stage.py:2481` → `view_open` `stage.py:247` | static | — | view redirect |
| 51 | WS | `/r/{key}/ws/pad (+`/k/`)` | `stage.py:2482` → `ws_pad` `stage.py:456` | see §T2.2 | — | the pad socket: every C2S type is listed separately below |
| 52 | GET | `/mcp` | `stage.py:2499` → `oauth_gate.GATE` `oauth_gate.py:330` | connector door | — | Track 1 (OAuth door) |
| 53 | GET, OPTIONS | `/connector/inference/v1/models` | `stage.py:2502` → `eclipse_inference.models` `eclipse_inference.py:275` | connector-API | — | seat-facing OpenAI-compatible API, Track 1 not UI |
| 54 | POST, OPTIONS | `/connector/inference/v1/chat/completions` | `stage.py:2503` → `eclipse_inference.chat` `eclipse_inference.py:287` | connector-API | — | same |
| 55 | POST | `/share` | `stage.py:2508` → `share_mod.handler` `share.py:110` | device-bound | — | PWA share target |
| 56 | GET | `/app.webmanifest` | `stage.py:2509` → `app_mod.manifest` `app.py:56` | static | — |  |
| 57 | GET | `/start` | `stage.py:2510` → `app_mod.start` `app.py:60` | static | — |  |
| 58 | GET | `/sw.js` | `stage.py:2511` → `push_sw` `stage.py:2422` | static | — |  |
| 59 | GET | `/app-icons/{f}` | `stage.py:2512` → `app_mod.icon` `app.py:64` | static | — |  |
| 60 | POST | `/pair` | `stage.py:2513` → `pair_new` `stage.py:794` | device-bound | — | keyboardless screen pairing code |
| 61 | GET | `/pair/{code}` | `stage.py:2514` → `pair_poll` `stage.py:808` | device-bound | — | pairing long-poll |
| 62 | POST | `/local/pair` | `stage.py:2515` → `api_pair` `stage.py:830` | UI-only | — | bind a pairing code (CLI) |
| 63 | GET, POST | `/local/devices` | `stage.py:2516` → `devices.api_local` `devices.py:507` | UI-only | — | paired devices list/approve/revoke/label/drive-always |
| 64 | POST | `/local/connector-enroll` | `stage.py:2517` → `connector_enroll.api_local` `connector_enroll.py:183` | UI-only | — | create/revoke/rotate connector enroll URL: connector administration has no connector tool |
| 65 | POST | `/local/guest-connector` | `stage.py:2518` → `guest_connector.api_local` `guest_connector.py:382` | UI-only | — | grant/revoke/rooms/status for guest connector keys |
| 66 | GET, POST | `/local/pending` | `stage.py:2519` → `local_pending` `stage.py:2209` | partial | `list_pending` (`mcp_connector.py:2083`) | connector lists; cannot add, and answers are deliberately paired-device only |
| 67 | POST | `/local/oauth-consent` | `stage.py:2520` → `local_oauth_consent` `stage.py:2230` | kernel callback | — | kernel AS -> Stage notice; moves with OAuth pages |
| 68 | GET, POST | `/local/push` | `stage.py:2521` → `push.api_local` `push.py:372` | UI-only | — | push admin |
| 69 | POST | `/local/rooms/{rid}/monengine` | `stage.py:2522` → `monengine.api_send` `monengine.py:170` | UI-only | — | send a pack to paired screens |
| 70 | POST | `/local/rooms/{rid}/oracles` | `stage.py:2523` → `oracles.api_send` `oracles.py:559` | UI-only | — | send/field/pin |
| 71 | POST | `/local/rooms/{rid}/oscine` | `stage.py:2524` → `oscine.api_send` `oscine.py:286` | UI-only | — | send a song / list |
| 72 | POST | `/local/rooms/{rid}/ear` | `stage.py:2525` → `ear_mod.api_local` `ear.py:377` | UI-only | — | ear status/snapshot/send |
| 73 | POST | `/local/rooms/{rid}/secret-reveal` | `stage.py:2526` → `secret_reveal_local` `stage.py:2407` | UI-only | — | arm a one-time reveal |
| 74 | GET, POST | `/local/rooms/{rid}/screenshot` | `stage.py:2527` → `shot_mod.api_local` `shot.py:347` | UI-only | — | request a paired screen picture |
| 75 | GET, POST | `/local/rooms/{rid}/drive` | `stage.py:2528` → `drive.api_local` `drive.py:239` | UI-only | — | drive a paired screen |
| 76 | GET, POST | `/local/rooms/{rid}/statusboard` | `stage.py:2529` → `statusboard.api_local` `statusboard.py:179` | UI-only | — | status board canvas push |
| 77 | GET | `/local/github/summons` | `stage.py:2530` → `ghsummons.api_summons` `ghsummons.py:234` | UI-only | — | GitHub summons list |
| 78 | GET, POST | `/local/dev/{what}` | `stage.py:2531` → `api_dev` `stage.py:2090` | UI-only | — | health/status/guard/reload/checkpoint (ops) |
| 79 | GET, POST | `/local/rooms` | `stage.py:2532` → `api_rooms` `stage.py:1267` | partial | `list_rooms` (`mcp_connector.py:2067`) | list covered; POST open covered by create_room except app rooms, acp_session, source_session, private/discord flags |
| 80 | GET, POST | `/local/cog` | `stage.py:2533` → `cog_api` `stage.py:330` | partial | `node_status` (`mcp_connector.py:385`) | all-rooms Cog widget state |
| 81 | GET | `/local/home` | `stage.py:2534` → `lambda` `stage.py:2534` | UI-only | — | owner home link |
| 82 | GET, POST | `/h/{hkey}/api/{what}` | `stage.py:2536` → `home_api` `stage.py:1067` | see §T2.3 | — | home API: each `what` listed separately below |
| 83 | GET | `/h/{hkey}/{f:path}` | `stage.py:2537` → `home_static` `stage.py:974` | static | — | home pages |
| 84 | GET, POST | `/local/rooms/{rid}/say` | `stage.py:2538` → `api_say` `stage.py:1456` | covered | `speak` (`mcp_connector.py:1501`) | speak/speech_status/stop_speaking reach room.say/speech_status/speech_stop; `voice` and `log` args not exposed |
| 85 | POST | `/local/rooms/{rid}/post` | `stage.py:2539` → `api_post` `stage.py:1324` | covered | `post_message` (`mcp_connector.py:1435`) | both reach room.submit; github-replied event form not exposed |
| 86 | GET, POST | `/local/rooms/{rid}/work` | `stage.py:2540` → `api_work` `stage.py:1413` | partial | `delegate_task` (`mcp_connector.py:1663`) | start covered; cancel, steer, force, fork, runtime, force_tier not exposed |
| 87 | POST | `/local/rooms/{rid}/worker-end` | `stage.py:2541` → `workerstage.api_worker_end` `workerstage.py:173` | internal | — | supervisor callback, not a user capability |
| 88 | POST | `/local/rooms/{rid}/worker-note` | `stage.py:2542` → `workerstage.api_worker_note` `workerstage.py:232` | internal | — | worker -> front line |
| 89 | GET, POST | `/local/rooms/{rid}/workers` | `stage.py:2543` → `workerstage.api_workers` `workerstage.py:287` | UI-only | — | worker runs start/attach/steer/pause/resume/stop/tail/diff/status |
| 90 | GET, POST | `/local/rooms/{rid}/meeting` | `stage.py:2544` → `api_meeting` `stage.py:1373` | UI-only | — | meeting start/stop/set/board/tasks |
| 91 | GET, POST | `/local/rooms/{rid}/heartbeat` | `stage.py:2545` → `api_heartbeat` `stage.py:1353` | UI-only | — | room heartbeat read/command |
| 92 | POST | `/local/rooms/{rid}/bubble` | `stage.py:2546` → `api_bubble` `stage.py:1305` | internal | — | drives the reply bubble (agent-side) |
| 93 | POST | `/local/rooms/{rid}/strike` | `stage.py:2547` → `api_strike` `stage.py:1290` | internal | — | strike unresolved handles (agent-side) |
| 94 | POST | `/local/rooms/{rid}/ask` | `stage.py:2548` → `api_ask` `stage.py:1670` | UI-only | — | ask a screen a question and wait |
| 95 | GET, POST | `/local/rooms/{rid}/prefs` | `stage.py:2549` → `api_prefs` `stage.py:1478` | UI-only | — | reply/speech/text routing prefs (voice server has room_prefs; HTTP connector has none) |
| 96 | GET, POST | `/local/rooms/{rid}/context` | `stage.py:2550` → `api_context` `stage.py:1508` | UI-only | — | context budget + refocus |
| 97 | GET, PUT, POST | `/local/settings` | `stage.py:2551` → `api_settings` `stage.py:1529` | UI-only | — | owner-global settings |
| 98 | GET, PUT, POST | `/local/rooms/{rid}/settings` | `stage.py:2552` → `api_settings` `stage.py:1529` | UI-only | — | room settings |
| 99 | GET, POST | `/local/rooms/{rid}/artifact` | `stage.py:2553` → `api_artifact` `stage.py:1586` | UI-only | — | artifact put/ref/show (voice server has artifact/show; HTTP connector has none) |
| 100 | GET, POST | `/local/rooms/{rid}/deck` | `stage.py:2554` → `api_deck` `stage.py:1578` | UI-only | — | deck list/show/transcribe/keep (voice server has deck) |
| 101 | GET | `/local/canvases` | `stage.py:2555` → `canvases.api_local` `canvases.py:533` | partial | `canvas_read` (`mcp_connector.py:1362`) | listing not exposed |
| 102 | POST | `/local/rooms/{rid}/canvas` | `stage.py:2556` → `api_canvas` `stage.py:1560` | UI-only | — | Cog draws on a canvas |
| 103 | GET | `/local/rooms/{rid}/surface` | `stage.py:2557` → `api_surface` `stage.py:1544` | UI-only | — | surface metadata |
| 104 | GET, POST | `/local/rooms/{rid}/layouts` | `stage.py:2558` → `api_layouts` `stage.py:1552` | UI-only | — | layout put/delete |
| 105 | GET, POST | `/local/rooms/{rid}/board` | `stage.py:2559` → `api_board` `stage.py:1630` | partial | `write_board` (`mcp_connector.py:2413`) | connector ops add|set|done|remove over 4 sections (mcp_connector.py:1810-1811); this route also has collect, ack, clear-done, force_state, self_note, fields |
| 106 | GET, POST | `/local/rooms/{rid}/agents` | `stage.py:2560` → `api_agents` `stage.py:1646` | UI-only | — | agents list/digest/recycle/mode (voice server has agents) |
| 107 | GET, POST | `/local/rooms/{rid}/views` | `stage.py:2561` → `api_views` `stage.py:285` | UI-only | — | views add/remove/reset |
| 108 | GET | `/local/rooms/{rid}/complete` | `stage.py:2562` → `complete_api` `stage.py:300` | UI-only | — | console completion |
| 109 | GET, POST | `/local/rooms/{rid}/checklist` | `stage.py:2563` → `api_board` `stage.py:1630` | partial | `write_board` (`mcp_connector.py:2413`) | alias of board |
| 110 | POST | `/local/rooms/{rid}/close` | `stage.py:2564` → `api_close` `stage.py:1819` | covered | `close_room` (`mcp_connector.py:2361`) | both reach stage.close_room (stage.py:1829); connector adds second factor on Chaz rooms |
| 111 | GET, POST | `/local/rooms/{rid}/members` | `stage.py:2565` → `api_members` `stage.py:1783` | UI-only | — | members add/remove/rotate-key/single_use |
| 112 | GET | `/local/keys` | `stage.py:2566` → `api_keys_check` `stage.py:1775` | UI-only | — | keys check vs kernel |
| 113 | GET | `/local/board-check` | `stage.py:2567` → `api_board_check` `stage.py:1767` | UI-only | — | board cache vs kernel board |
| 114 | GET, POST | `/local/people` | `stage.py:2568` → `api_people` `stage.py:1682` | UI-only | — | people add/link/rekey/remove/role |
| 115 | GET | `/local/people/presence` | `stage.py:2569` → `api_people` `stage.py:1682` | UI-only | — | who is on the stage now |
| 116 | GET,HEAD | `/oauth/clients/dsh` | `stage.py:2507` → `oauth_clients.make_handler` (`oauth_clients.py`) | OAuth CIMD | — | client metadata document the kernel AS fetches; moves with the OAuth pages (RFC §6 row "OAuth and CIMD") |
| 117 | GET,HEAD | `/oauth/clients/cog-duet` | `stage.py:2507` → `oauth_clients.make_handler` (`oauth_clients.py`) | OAuth CIMD | — | client metadata document the kernel AS fetches; moves with the OAuth pages (RFC §6 row "OAuth and CIMD") |
| 118 | GET,HEAD | `/oauth/clients/cog-codex` | `stage.py:2507` → `oauth_clients.make_handler` (`oauth_clients.py`) | OAuth CIMD | — | client metadata document the kernel AS fetches; moves with the OAuth pages (RFC §6 row "OAuth and CIMD") |

### T2.2 Pad socket client-to-server types (`ws_pad`, `stage.py:456`; dispatch chain `stage.py:560-749`)

| # | C2S type | `stage.py` line | Track | Connector tool | Note |
|---|---|---|---|---|---|
| 1 | `view` | `stage.py:565` | device-local | — | Held (presence socket) |
| 2 | `follow` | `stage.py:570` | UI-only | — | Follow a person's screen. Owner only. |
| 3 | hello / device | `stage.py:578` | device-local | — | Held |
| 4 | `visibility` | `stage.py:593` | device-local | — | Held |
| 5 | `settings` | `stage.py:596` | device-local | — | Per-screen settings |
| 6 | `prefs` | `stage.py:600` | covered by Track 1 gap | `set_room_pref` (T1 #7) | The UI also writes a board decision line (`stage.py:604`). The kernel tool must do the same, or the two paths diverge. |
| 7 | tap / key / here | `stage.py:607` | device-local | — | Held (presence) |
| 8 | `beat` | `stage.py:610` | device-local | — | Held |
| 9 | chat (`/heartbeat`) | `stage.py:613` | Track 1 gap | `run_console` (T1 #36) |  |
| 10 | chat (`!`, `!k`) | `stage.py:620` | Track 1 gap | `run_console` | `!yolo`, `!mode`, `!restart`, `!work-stop` stay paired-screen (edit mode is Held) |
| 11 | chat (text, files, refs) | `stage.py:623` | partial | `post_message` (`mcp_connector.py:1435`) | No files or refs (T1 #13) |
| 12 | pending (chips) | `stage.py:635` | device-local | — | A screen's unsent attachments |
| 13 | `work-stop` | `stage.py:639` | Track 1 gap | `stop_work` (T1 #31) | Inherited: refuse a call with no thread |
| 14 | `agent` | `stage.py:641` | Track 1 gap | `agent_op` (T1 #34) |  |
| 15 | `worker` | `stage.py:647` | Track 1 gap | `worker_control` (T1 #32) |  |
| 16 | lanes detail | `stage.py:653` | Track 1 gap | `read_lanes` (T1 #35) | Detail stays paired-only |
| 17 | elsewhere detail | `stage.py:655` | Track 1 gap | `read_elsewhere` | Detail stays paired-only |
| 18 | `replay` | `stage.py:657` | device-local | — | Re-plays a spoken line to this screen |
| 19 | `pending-answer` | `stage.py:659` | **Held** | — | Answering a pending item from elsewhere |
| 20 | `board-answer` | `stage.py:669` | Track 1 gap (plain only) | `answer_board_item` (T1 #23) |  |
| 21 | `board` | `stage.py:679` | covered | `write_board` (`mcp_connector.py:2413`) |  |
| 22 | `heard-discard` | `stage.py:683` | device-local | — | Held (heard band) |
| 23 | `ink` | `stage.py:693` | UI-only | — | Stroke relay between screens. Never stored. |
| 24 | `game` | `stage.py:697` | UI-only | — | Two-screen game relay |
| 25 | `meeting` | `stage.py:707` | Track 1 gap | `meeting_control` (T1 #49) |  |
| 26 | `respond` | `stage.py:717` | Track 1 gap | `respond` (T1 #17) |  |
| 27 | `vad` | `stage.py:722` | device-local | — | Held (audio) |
| 28 | `barge` | `stage.py:725` | device-local | — | Held (audio) |
| 29 | `edit-mode` | `stage.py:727` | **Held** | — | Edit mode |
| 30 | `setting-put` | `stage.py:729` | UI-only, by design | — | Page-only owner settings; `write_setting` must keep refusing them |
| 31 | answer (pairing card) | `stage.py:736` | **Held** | — | Pairing |
| 32 | answer (drive card) | `stage.py:738` | **Held** | — | Paired-screen drive |
| 33 | `drive-result` | `stage.py:740` | device-local | — |  |
| 34 | answer (ask / approval) | `stage.py:742` | split | `answer_ask` (T1 #24) for plain asks; approvals **Held** | Inherited: ownership check plus once-only delivery |

### T2.3 Home API `what` values (`home_api`, `stage.py:1067`)

| # | `what` | `stage.py` line | Track | Note |
|---|---|---|---|---|
| 1 | `stamp` | `stage.py:1082` | static | — |
| 2 | `desk GET/POST` | `stage.py:1084, 1088` | T1 gap `desk_layout` (low) | Read as Track 2 by the survey |
| 3 | `home POST` | `stage.py:1098` | partial | `create_room` + `post_message` cover it; there is no find-or-make-Home tool |
| 4 | `boards GET` | `stage.py:1109` | T1 gap `boards_overview` |  |
| 5 | `collab` | `stage.py:1111` | T1 gap `read_collab`; approve actions Held |  |
| 6 | `boards POST` | `stage.py:1114` | covered per room | `delegate_task` |
| 7 | `push / push-subscribe` | `stage.py:1130, 1132` | device-local, Held |  |
| 8 | `device-label / devices` | `stage.py:1134, 1136` | Held (devices) |  |
| 9 | `app-rooms / app-room` | `stage.py:1140, 1145` | device-local, Held per target map | **Disagreement:** `app-room` POST opens a room (Oscine, Studio), which is a room op rather than a device op. The survey would put it on `create_room` as an `app` arg; it is listed as Held because the map says so. |
| 10 | `rooms GET/POST` | `stage.py:1152, 1155` | covered | `list_rooms`, `create_room` |
| 11 | `sessions / session` | `stage.py:1162, 1166` | T1 gap `list_conversations` / `read_conversation` | See T1 #18 |
| 12 | `continue` | `stage.py:1169` | T1 gap `continue_conversation` |  |
| 13 | `close` | `stage.py:1188` | covered | `close_room` |

## Method and limits

- Routes were enumerated from the route list literal at `stage.py:2429-2569` by script, and every handler was resolved to its definition line. The three `/oauth/clients/*` rows come from a comprehension (`stage.py:2507`) and were added by hand from `oauth_clients.CLIENTS`. The total (51 × 2 + 67 = 169 HTTP and websocket rows) matches the 0a inventory once the `/k/` twins are counted and the 6 rows removed since `71766f0` are subtracted. Those 6 are `/push/receipt`, `/push/phone`, `/push/banner`, `/push/test`, `/local/rooms/{rid}/archive` and `/local/archived`; the live process answers 404 on `/local/archived` and `/push/test`, so they are gone from the running code too.
- The connector tools were enumerated from the `@mcp.tool` decorators in `mcp_connector.py` (29) and `stage_voice_mcp.py` (9). The kernel tools were enumerated from `Name:` literals under `internal/engine/mcp_*.go` and `internal/conversations/mcp_tools.go` at `645b7e8`.
- Line numbers are at `611027f` and drift; names do not.
- The deeper payloads (the board item schema and the sync cursor shape) are not diffed field by field here. That is phase 1's replay test (RFC §9).
