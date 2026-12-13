---
type: rfc-draft
slug: rfc-stage-into-the-kernel-amendment-two-tracks
title: "Amendment 1 to Stage into the kernel: connector first, UI as its own later track"
status: draft
amends: "docs/rfc-drafts/stage-into-the-kernel.md"   # every changed clause is listed in §2 "Supersedes"
scope: "Changes the definition of done, the phase order, the overlap safety argument and the binding store. No code or live config changes."
relates:
  - "docs/rfc-drafts/stage-connector-gap-list-2026-12-12.md"   # the evidence: Track 1 and Track 2 gap lists
  - "docs/migrations/stage-into-the-kernel-step-log.md"
author: "Cog work thread b-497715 (Opus), 2026-12-12; draft 2 by work thread b-fa1630 (Opus), 2026-12-12; draft 3 by work thread b-eb37d6 (Opus), 2026-12-12; draft 4 by work thread b-010b1f (Opus), 2026-12-13"
---

# Amendment 1: connector first, UI as its own later track

> **Draft 4. Do not merge.** On 2026-12-13 at 00:40Z Chaz allowed the Python Stage to go down during the migration (§5, banner). §5's live per-room flip was written for the opposite case, and so were the parts of §4 and §6 that serve it. They are superseded and need a rewrite (draft 5). No review of drafts 1 to 4, including review 4 of draft 3, approves the migration mechanism. §5.0 sketches the replacement.
>
> Draft 1 (`d95be5f`), draft 2 (`659eca1`) and draft 3 (`e697f00`) each failed a fresh review; §11 lists what changed. This amendment changes more of the RFC than its §2 and §10: §2 "Supersedes" lists every clause it changes. Where this amendment and the RFC disagree, this amendment is the one under review. The tool-by-tool evidence is in the companion file `stage-connector-gap-list-2026-12-12.md` and is not repeated here.

## 1. What Chaz said

These are Chaz's words, relayed via Cog on Duet on 2026-12-12. They were relayed, not countersigned, and the standing rulings file has no entry for them yet. Each pointer resolves in the cog workspace with `scripts/cog ctx resolve <pointer>`. They are internal conversation records, not public URLs.

> 19:20Z: "I want to have the connector become the full-featured core of the whole apparatus, and the default UI to be only one way of configuring it."
> (Quoted in the dispatch brief to work thread b-497715: `conv:hermes-cog/b0fd9ce4-5286-4e5a-905d-d3b20e7b04b7#m2308030`.)

> 19:35Z: "I think it should probably move into the kernel's UI, but I think maybe that is a separate thing from moving the connector over there. ... the main thing is like to get rid of Stage Python, which currently is the UI and the connector. We need to replicate both the UI and the connector. And the first most important thing is the connector itself. And then we honestly don't even need a UI at first because we already can just use the existing interfaces that we already have the connector attached to."
> (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2310608`.)

> 19:42Z, on the earlier stage-python parity builds: "Fold it in."
> (Relayed by Cog on Duet at 19:49Z: `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064`.)

## 2. Supersedes

Each row is a clause of the merged RFC whose meaning this amendment changes. I swept the RFC section by section. The rows marked † were not on the review's list.

| RFC clause | Change |
|---|---|
| §2, "Done means Python gone" and the "What leaves the Stage" row for Stage core ("The kernel, as a Stage module beside the kernel's UI server") | Done is reached through two tracks (§3). The UI's home is open (§9 A1). The rule that a UI never gets a path the connector lacks is new. |
| §5.2 last paragraph, "so phase 4 needs no SDK fork" † | The `ui://` resources and `stage_view` land in phase 3 (native tools), not in the RFC's phase 4. The SDK finding itself is unchanged. |
| §6, Voice row, "they join the kernel's Stage tools in phase 4" | They join in phase 3, merged into their families (gap list T1 #7, 21, 34, 46, 47). |
| §6, needs-you inbox row, "Lands in phase 3, before Home moves" | Lands in phase 4. Home moves in U3b, last. |
| §6.3, "It ships in phase 3, before the Home room moves" † | Same: phase 4, before U3b. |
| §8, ownership-record bullet: "Python reads it (cached, short TTL) and refuses a write to anything the kernel owns" | Frozen stage-python has no code that reads the record, and none can be added. All fencing is kernel-side, and Python is fenced by parking the room (§5). |
| §8, boards bullet: "The boards step ends the dual write by making Python a reader of the kernel board" † | Frozen Python cannot become a reader of the kernel board. Its board cache is `room.board`, and kernel-first writes also wait on a studio grant re-minted with the room scope (`board_sync.py:29-31`). The dual write instead ends per room, when the room parks (§5). |
| §8, table row "Share keys and people": "import the bindings", writer "Kernel" | Connector bindings are not imported. Python's 16-bit bindings stay in Python's file, with Python as their only writer. New bindings to kernel-owned rooms go in a kernel store that satisfies the binding ADR (§6). |
| §8, table row "History lines": "then Python appends through the kernel" † | Frozen Python cannot append through the kernel. After its room parks, Python does not write that room at all, and the import reads the park's archive envelope plus the room's archived rooms.json record (§5, step 3). |
| §8, table rows "Approvals" and "Push": "Python until the approvals (push) group flips" † | Approvals split by room, like history. Python writes approvals for the rooms it still owns, and the kernel writes them for the rooms it owns. The stores are disjoint per room. The push group still flips as a group in phase 4. |
| §8, last paragraph: "A room moves as a unit: freeze its writes ..., set the room's owner to the kernel ..., which moves its pad socket" | Replaced by the five-step flip in §5. The pad socket still moves with the room, so phase 4 now depends on U2 (§4.2). |
| §9, "In phase 4, `stage.myrgic.com`'s `/mcp` and `/mcp-connector/{key}` become owned prefixes" | They become owned in phase 2 if A2 is resolved toward forwarding (§4.1). The token continuity check moves from the RFC's phase 4 to phase 1. |
| §9, "MCP events subscriptions are empty today, so there are no subscribers to carry over" † | No longer true. `STATE/mcp_events.json` held one live `room.cog_message` subscription when measured on 2026-12-12. A room's subscriptions move with that room in phase 4 (§4). |
| §10, the intro ("every flip is a change to the owned-prefix list or the ownership record") and the phase table | Replaced by §4. A room flip also includes a park on the Python side. |
| §11, "Two writers on one store", fallback "Python refuses writes it does not own" | The fallback is now the kernel-side fence plus the park (§5). |
| §11, "Pad socket drops on flip", "phase 1 checks that the client reconnects" † | The pad-socket conformance test moves to U2, which comes before the first phase 4 flip. |
| §11, "Live line diverged from main", "reconcile before phase 1" † | Overtaken by the freeze at `611027f`. The replay compares against what actually runs. |
| §11, "the retirement date is set once phases 1 to 4 are done" | Now: once phases 1 to 4 and U1 to U3 are done. |
| §11, rollback of a stateful flip (and §1's "also exports its state back") † | Rolling back a parked room needs a stage.py restart under the freeze (§5, "Rollback"). |
| §13 Q1 to Q3, Q8 and Q10 | Q1 to Q3 now affect only U2. Q8's caching rule is moot because Python never reads the record. Q10 is overtaken by the freeze. See §9. |

These clauses are unchanged, and stay binding: §5.1 (the three phase 0 seam changes), §7's fates and its fail-safe-first rule for rows 3, 4, 9 and 17, §9's continuity conditions (hostname, path, issuer, tool contract) and its per-caller scoping, and §12.

## 3. New definition of done (replaces the RFC's §2 headline)

**Done means Python gone, reached through two tracks:**

- **Track 1, the connector, comes first.** Everything a person or seat can do on the Stage today can be done through the kernel's `/mcp` stage tool set, through the same kernel API any UI will use. Nothing is left that only a UI path can do, except the Held list (§7). During Track 1 the interface is the connector clients that already exist (Claude, ChatGPT, the Duet seats, Hermes over ACP).
- **Track 2, the UI, comes later.** The Stage's screens move onto the kernel's UI server and consume the same API as the connector. The shape of that move is open (§9 A1).
- **stage-python retires only when both tracks are done.** RFC phase 5 keeps the same content.

The rule behind both tracks: **a slice that adds a capability lands it in the kernel API and on the connector first. A UI consumes that API and never gets a parallel path.** Held items (§7) are the only capabilities a UI may have that the connector never gets.

**Where the tracks join.** Draft 1 said nothing in Track 1 waits on Track 2. That is true for phases 1 to 3, the connector itself. It is false for phase 4, where room state moves: the room's pad socket and its approval answers move with it, and both are Track 2 work (§4.2). Connector parity comes first. Room state moves only once screens can follow it.

## 4. Phase order

**The call:** split the work into two tracks with their own phases, and put connector parity (phases 1 to 3) ahead of the room moves. Doing connector-equivalents before UI-equivalents *inside* each existing phase does not work, for these reasons:

1. **stage-python is frozen** (step log Entry 1, Chaz 17:48Z). During the overlap the Python UI cannot be changed to read a kernel API, so a phase has no "UI half" that could follow its connector half. A UI port only exists once Track 2 exists. Kernel-first boards and runs are not an exception either. The flags exist in frozen code (`STAGE_BOARD_KERNEL`, `STAGE_RUNS_KERNEL`), but kernel-first board writes are refused until the studio grant is re-minted with the room scope (`board_sync.py:29-31`). Turning boards on is a grant change plus a flag flip, not the flag flip alone.
2. **The pad socket hub is the largest port** (RFC §13 Q1). It is pure UI. In RFC phase 3 it sat in front of every room move. Here it gates only phase 4, the room moves, and not the connector work.

### 4.1 A2: forward Python-owned rooms through the kernel door, or not

A2 is open. Chaz decides it. **This amendment proposes forwarding.** The phase table below is written for that answer, and the native-only order follows it.

**Forwarding:** the kernel answers `/mcp` and `/mcp-connector/{key}`, serves natively what it owns, and forwards the rest to Python by the room ownership record (`serve_stage_ownership.go`, #768). The forwarded call carries the caller's own bearer token or key, so Python's gate still sees the real seat. The attribution rules of ADR `identity-notary-and-connector-projection` survive unchanged.

Why I propose it:

1. **Under the freeze it is the only incremental route.** A seat holds one connector, on `stage.myrgic.com` (RFC §9 continuity). Once a room moves to the kernel, something on that hostname must answer the seat for that room. Frozen Python cannot hand the call on: the RFC's "Python appends through the kernel" needed new Python code. So either the kernel door routes per room (forwarding), or every room moves in the same window as the door flip. The second is the one-cutover plan RFC §4 rejected, now at the scale of 102 open rooms (rooms.json, measured 2026-12-12).
2. **Forwarding gives every native tool an oracle.** Phase 3's gate replays each native tool against its forwarded twin on the same door. Without forwarding, the replay can only run against Python on another hostname.
3. **The flip writes no Stage state.** In phase 2 the kernel writes no room state: every room-state call is forwarded, and bindings stay Python's (§6). Rolling back is removing the owned prefix. **It is not stateless at the MCP layer, though.** Python's FastMCP server runs stateful: `mcp.streamable_http_app()` (`mcp_connector.py:2639`) with `stateless_http` left off (`FastMCP("cogos-node")`, `mcp_connector.py:344`). Each MCP session is created by `initialize` and carried in `Mcp-Session-Id`. An unknown id gets 404 "Session not found" (SDK `streamable_http_manager.py:287`, `:311`). Draft 3 also said the SDK accepts a session only with the credential that created it. That is wrong for this deployment. The SDK compares a requestor taken from `scope["user"]`, and only when that holds an `AuthenticatedUser` (`streamable_http_manager.py:274-288`). Python's gate puts the principal in `scope["cog.principal"]` instead (`oauth_gate.py:227`, `mcp_connector.py:237`), so the requestor is None on every request, and anyone holding a live session id passes. Review 4 confirmed this with a test. I confirmed it by reading the code in the live venv. The enroll door also binds a session id to a person at token consumption, in memory only (`connector_enroll.bind_session`, `mcp_connector.py:2693-2706`). So forwarding one tool call at a time, with no session behind it, fails. The forwarder pins sessions one to one (phase 1, "Session pinning" below). Rolling back the prefix ends the kernel-side sessions, so callers re-initialize, as they do today after a stage.py restart.

Its costs, which §5 and §6 take on: the kernel has to fence by itself, because Python never checks the record, and it has to route on bindings that only Python's file holds.

**What phase 1 forwards, and how.** Python's `/mcp` serves more than tools. As measured at `611027f`, it serves 29 connector tools, 8 resources (`mcp_connector.py:2145-2299`), 1 prompt (`stage_status`, `:2319`) and the MCP Events methods (answered ahead of the SDK, `mcp_events.py:701-760`). The 8 resources are two `ui://` documents (`ui://stage/view/v1` and `ui://stage/view/v1.skybridge`), `stage://rooms` and `stage://pending`, and 4 templates under `stage://room/{room_id}/` (`board`, `message/{message_id}`, `threads`, `thread/{agent_id}`). Review 2 counted 3 templates. There are 4.

- **Default forward.** The forwarder forwards every JSON-RPC method the kernel does not answer natively. That covers `tools/*`, `resources/*`, `resources/templates/list`, `prompts/*` and `events/*`, so nothing Python serves today goes unserved after the phase 2 door flip. A method moves off forwarding only when its native twin passes replay (phase 3).
- **The forwarder sits in front of the Go SDK, not inside it.** The kernel's `mcp.NewStreamableHTTPHandler` (go-sdk v1.5.0, `mcp_tool_sets.go:157`) checks every incoming method against its own method table before any handler runs. It answers an unknown method such as `events/subscribe` with HTTP 400 (`streamable.go:1142`, `checkRequest` in `shared.go:184-187`). So no SDK extension point can add `events/*`. The forwarder is a raw HTTP layer ahead of the SDK handler. It reads each JSON-RPC POST body and batch, hands the methods the kernel owns natively to the SDK handler, and proxies everything else to Python on the pinned upstream session. **`initialize` is answered by the forwarder.** In phases 1 and 2 it relays Python's `initialize` result, including the `events: {}` capability that `mcp_events.install` patches in (`mcp_events.py:711-720`), because every capability is still Python's. A capability moves to the kernel's own answer only when its last method has gone native.
- **Per-item routing** is the same as for tools (§5, F1). A `stage://room/{room_id}/...` read routes by its `room_id`. `stage://rooms`, `stage://pending` and `stage_status` are cross-room and merge both sides, like `list_rooms`. The two `ui://` documents and `stage_view` are room-less. They are forwarded in phase 2 and become native in phase 3, so `ui://stage/view/v1` is never unserved, and RFC §9's tool-contract condition holds through every phase.
- **Session pinning.** The kernel ends the caller's MCP session itself. When a caller sends `initialize`, the kernel opens one matching upstream session on Python, sending the caller's own credential. It keeps `caller session id → upstream session id` in memory and forwards every request on that caller session with the upstream id. One upstream session is never shared between callers. The SDK does not enforce this (see reason 3), so the pinning does. It is defense in depth: Python's session ids are 128-bit `uuid4` bearer handles, and the pin keeps each caller's principal on its own upstream session. **Credential retention.** To open and re-open the upstream session, the kernel holds the caller's bearer token or connector key in memory for the life of the caller's session. It never writes it to disk. It drops it when the session ends, when the token expires, or after 30 idle minutes, which is Python's own session idle timeout (`DEFAULT_SESSION_IDLE_TIMEOUT`, SDK `streamable_http_manager.py:42`), whichever comes first. A spent enroll token is not retained. For an enroll path, the first upstream request consumes the token, exactly as now, and Python's binding attaches to the upstream session. If Python answers 404 for a pinned session (Python restarted), the kernel re-initializes upstream once with the same credential. If that fails, the kernel ends the caller's session, and the caller re-initializes. For an enroll caller, whose token is already spent, the result is the same as a Python restart today: the session is gone and the person re-enrolls (`connector_enroll.SESSIONS` is memory only, `connector_enroll.py:136-139`).
- **Which tools need session state.** None of the 29 tool bodies, the 8 resources or the prompt use session-scoped features. A grep at `611027f` finds no server-to-client notification, sampling, elicitation or progress call. Their only per-request input is the principal read from the request scope (`_request_principal`, `mcp_connector.py:241-250`). So session state is a transport property, and pinning covers all of it. No tool needs to be scoped out of phase 1.
- **Phase 1's gate adds two checks:** a session-pinning test (two callers, interleaved calls, a forced Python restart in the middle), and a resource replay (`resources/list`, `resources/templates/list`, each `resources/read`, `prompts/get stage_status`) field by field.

**If A2 is resolved native-only instead,** kernel tools serve only kernel-owned rooms, and the door stays on Python until no room is left there. The order becomes:

0 → 1 (shadow, with replay against Python's production `/mcp` from the second hostname) → 3 (native tools built and replayed on the second hostname only) → U2 and U3a → **one window: the door flip, plus every room's park, import and flip** → U1, U3b and 5.

Phase 2 disappears as a separate step and merges into a single cutover after phase 3. Phase 4's one-room-at-a-time property is lost, because a room on the kernel is unreachable from a seat's connector until the door flips. U2 and U3a must finish before that window rather than before the first room.

### 4.2 Phase table (assumes A2 is resolved toward forwarding)

"Was" names the RFC phase each piece comes from.

| Phase | Track | Work | Was | Exit gate |
|---|---|---|---|---|
| 0. Get ready | both | **Unchanged.** HCL declaration, one restarter, keys import and slice 0.1, exactly as in the RFC. | 0 | As in the RFC |
| 1. Connector shadow | 1 | Wire per-caller scoping: a listener route that calls `WithMCPToolSet` with the set chosen from the *resolved principal*. No caller does this at `645b7e8`. The set exists (`mcp_tool_sets.go:55-61`), but nothing reaches it. Add the multi-host guard. Fill the stage set with a forwarding entry for every one of the 29 connector tools (not 28, see gap list T1 #15), the 8 resources, the `stage_status` prompt and the MCP Events methods, with session pinning (§4.1, "What phase 1 forwards"). Build the door fence (§5, F1) and the binding resolver (§6) here. Run it on the second hostname. Do the token continuity check here rather than in the RFC's phase 4. Replay every tool, resource and the prompt against both servers. | 1 (minus pad test), 4 (token check) | Replay matches field by field. The session-pinning test passes. Listed as each kind of caller, the catalog shows no operator tool. A token held by a real seat introspects. **Fence test:** with a test subject set to kernel in the shadow's ownership record, a write-type call for it is never forwarded (Python's request count for it stays flat). |
| 2. Connector door flip | 1 | `/mcp` and `/mcp-connector/{key}` become kernel-owned prefixes. No room is kernel-owned yet, so every room-state call is forwarded. Bindings stay in Python's file, with Python as their only writer (§6). `events/*` methods, resources and the prompt are forwarded, on pinned sessions. | 4 (flip), pulled ahead | Every seat's connector works unchanged. `resources/read ui://stage/view/v1` answers through the door. No external caller sees an operator tool. `events/subscribe` keeps working. **Cutover coordinated with Chaz** (RFC §7 row 22; standing ruling `coordinate-cutover`). Rollback, removing the prefix, is rehearsed once. |
| 3. Native connector tools, by family | 1 | In order: memory and node (the Kernel-4 aliases plus shape adapters); the inference proxy with JevLab's calls (row 27); boards (studio grant re-minted with the room scope, then kernel-first, plus board boot import, row 21); work as runs (rows 6, 7, 8); then the Gap and New families from the gap list, each with its inherited constraints. **Rule for this phase:** a native tool may answer for a Python-owned room only when it is room-less, or when it *reads* state the kernel already holds as the authority. A write to a Python-owned room's state stays forwarded until that room flips. The native `stage_sync` follows the `automatic-connector-lifecycle` ruling (§8). Track-neutral loops ride here for scheduling only: model catalog (15, 16), usage warnings (13), repo board view (19). The two `ui://` documents and `stage_view` go native here (room-less), after their replay passes. **Restart under the freeze:** turning boards kernel-first sets `STAGE_BOARD_KERNEL=1` (`board_sync.py:43`, `:65`), and work as runs sets `STAGE_RUNS_KERNEL` (`work.py:317`). Both are read from frozen Python's own environment, which is loaded only at process start from `STATE/stage.env` (`restart-stage.sh:95`). So each needs a stage.py restart, which drops every Python socket. This assumes the freeze covers code and not operations like environment changes and restarts. A7 asks Chaz to confirm. | 2 (inference, boards, loops), 3 (runs) | Each native tool's replay matches its forwarded twin. Each restart is announced and coordinated like phase 2's cutover. |
| 4. Room state onto the kernel, one at a time | 1, joins 2 | **Needs U2 first. For a room that raises approvals, it also needs U3a** (see the dependency notes below the table). Per room, the five-step flip with park (§5). Also in this phase: **the room's front-turn runtime on kernel managed sessions** (new, see below; A4); approvals with hold and YOLO expiry, *projected* to the connector but never granted (rows 3, 4); session lifecycle (rows 9, 17); the needs-you inbox as `list_pending`'s source; kernel bindings for the room open (§6); its MCP Events subscriptions move with it (A6); push as a group. | 3 (minus screens) | Count and last-id checks against both import sources pass (§5, step 3), and every field in the rooms.json record is either imported or on the named drop list. Fail-safe tests for rows 3, 4, 9 and 17 pass. **Park test:** the drain refuses a room whose `busy()` is true. After the park, a direct write to the room on `127.0.0.1:7872` is refused as archived. Over a quiet stretch, `pad-events.jsonl` shows no new line for that room, **and the room's rooms.json record is byte-identical** to the one the import read. Reverse export is rehearsed on a test room before the first real room. |
| U1. Static UI and apps | 2 | Static UI, avatar packs, MonEngine, energy (as a UI artifact), oracles, Oscine and studio bridges (rows 23, 24), the OAuth consent page and CIMD documents, the pairing and devices pages. | 2 (UI groups) | Each group is owned with no 502s for a quiet stretch. |
| U2. Room screens | 2 | Pad socket hub, presence, heartbeat and pointer check (row 11), and the pad-socket conformance test with a forced reconnect. | 1 (pad test), 3 (screens) | The client is seen reconnecting. Every Track 1 tool the screen uses goes through the same kernel API. |
| U3a. Paired answer surface | 2 | The paired-device answer surface for approvals and pending items. It is Held from the connector, so only a UI can carry it. Pulled ahead of the rest of Track 2 (A3). | 3 (Home), part | A held approval for a kernel-owned test room is answered from a paired screen, and an expired hold stays a deny. |
| U3b. Home | 2 | Home last. | 3 (Home) | Every room, Home included, is on the kernel. |
| 5. Retire Python | both | Unchanged: voice and ear to mod3, Discord into the plugin (rows 1, 14), retire rows 2, 5, 10, 12 and 18. Python's binding namespace closes (§6). | 5 | Nothing routes to :7872. |

**Dependencies, stated once:**

- Phases 0 → 1 → 2 → 3 run in order. U1 can start any time after phase 0.
- U2 needs phase 1's second hostname for its conformance test.
- **Phase 4 needs phase 3** for the native writes a kernel-owned room uses, **and U2**. RFC §8 moves the pad socket with the room. A kernel-owned room with no kernel pad socket would either 502 every browser, or keep Python writing it, which breaks the one-writer rule. A thin pad-socket forwarder ahead of U2 does not get around this. The socket's `chat`, `board`, `respond` and `answer` messages write room state (gap list T2.2), so forwarding them to Python is exactly the second writer the fence exists to stop.
- **Phase 4 also needs U3a for any room that raises approvals.** That is about half the rooms, not an edge case. Of 102 open rooms, 62 have at least one `approval:` line in their history, and 51 have one that a person answered (not YOLO, not the judge, not a timeout). Measured in rooms.json on 2026-12-12. Every room with a running agent can raise one: both agent clients hand ACP `session/request_permission` to `Room.on_permission` (`acp_client.py:117`, `kernel_session.py:686`, `rooms.py:1731`).
- Phase 4 needs A4 decided. U3b needs phase 4. Phase 5 needs phase 4 and U3b.

**Something the RFC is missing, which phase 4 needs:** the room's front turn. Today `post_message` calls `Room.submit` (`rooms.py:1123`). Python then runs Cog's turn over ACP or kernel managed sessions and streams the reply into the room's history. That turn loop is neither UI nor a connector tool. For a kernel-owned room the kernel has to run it, or `post_message` writes a line that nobody answers. RFC §7's 28 loops do not list it, because it runs per request, not as a background loop.

## 5. Fencing under the freeze (replaces RFC §8's Python-side check)

> **SUPERSEDED BY CHAZ'S 00:40Z DECISION (2026-12-13).** His words, relayed by Cog on Duet to work thread b-010b1f: *"Yes. I don't care if the current stage goes down in the meantime, either. As long as you can give me a connector afterward that works without regression."* The relay came with no conversation pointer. It needs one, and a standing-ruling entry taken from his own words (§12). Python Stage downtime during the migration is now explicitly allowed. The live flip in the rest of this section was written for the opposite case: the zero-downtime per-room park, the settle check, the abort and rollback split, keeping share links alive through a park, and the work-thread race. It must be rewritten as the snapshot cutover sketched in §5.0. Until draft 5 does that, §5 after §5.0, phase 4 in §4.2, §6 "Expiry", and A7 and A8 describe a mechanism nobody should build.

### 5.0 Sketch: snapshot cutover (replaces the live flip once rewritten)

This is a sketch. It has not been reviewed.

1. **Parity first, on the second hostname, before any downtime.** "Without regression" is checked here. Track 1 phases 1 and 3 build the kernel connector and replay every tool, resource and the prompt against Python. They then replay again against a kernel loaded from a rehearsal copy of the snapshot (step 3). The downtime starts only after both replays pass.
2. **Stop.** Announce the stop. Record what it kills from `/local/dev/status` `alive`, which runs `jobs.alive_in` over every room (`stage.py:1971-1983`, `jobs.py:408-436`). That covers the front turn, work threads, background delegations, hearing and speech. Use it rather than `busy()`, which misses the last three (review 4 #1 and #6, still useful here). Then stop stage.py and its supervisor. Once the process has exited, nothing can write. No settle check is needed. The check is "the pid is gone", then a hash of every file.
3. **Snapshot.** Copy the whole `STATE` tree, the files themselves rather than a ledger append, with a sha256 manifest per file. The 8 MiB append cap and `a1c4ef` (about 27 MiB) stop mattering. As measured on 2026-12-13 around 00:36Z, the tree holds `rooms.json` (138 rooms, 102 open), `pad-events.jsonl`, `uploads/` (669 MiB in 65 directories, 54 named by room id), `artifacts/` (47, 36 by room), `canvases/` (30, 19 MiB, keyed by canvas id with `home_room` inside), `decks/` (9), `layouts/`, `approval_holds.json`, `kanban-cursors.json`, `devices.json` (trusted devices, and per-room `single_use` enrollment), `guest-connectors.json`, `secret-reveals.json`, `heartbeats.json`, `oracles-pins.json`, `repo-board-state.json`, `mcp_events.json`, `connector-bindings.json`, `keys-sync.json`, `people.json`, `settings.json` and `stage.env`. The import's closed list is over this whole tree, not just the top-level keys of `rooms.json` (review 4 #8).
   - **Secrets.** `rooms.json` holds raw key values (`key`, `member_keys`), and so do `people.json` home keys and the env and grant files. Any snapshot copied off `STATE` is the redacted form: each key value is replaced by its sha256 plus a vault item name, and the raw value goes to the vault under that name. The kernel's share-link store imports by hash only (`ShareLinkStore.Import`, `serve_share_links.go:201`), so existing share URLs keep resolving with no plaintext in the snapshot and no re-mint. A key we choose not to carry is re-minted, and its holder gets a new link.
   - The original `STATE` stays on disk untouched, as the rollback.
4. **Kernel up, empty.** The door (`/mcp`, `/mcp-connector/{key}`) and the listener flip to the kernel. The connector answers, but no room exists yet. This is the downtime Chaz accepted.
5. **Import, later.** Rooms, history, boards, pad events, files and the per-room side stores are imported from the snapshot through the closed list. Every file, and every `rooms.json` key, is either imported or on a reviewed drop list. **Each room's share-link hashes go into the kernel key store as part of that room's import, and a test resolves the room's key on the kernel afterwards** (review 4 #3's test, in this form). `CW-` bindings are not imported: callers re-attach and get `KB-` bindings (§6). Approval holds still pending at the stop expire as deny (fail safe, RFC §7 rows 3 and 4).
6. **Rollback.** Before the kernel's first write, rollback means restarting Python on the untouched `STATE`. After the kernel has written, rollback either loses those writes or needs a reverse export. Draft 5 must say which.
7. **Re-mint every room key, after the cutover.** Chaz, 2026-12-13 01:07Z (relayed by Cog on Duet), on room keys that were typed into message text in 12 live rooms (the second blind review's finding): "These are all our own keys, they are irrelevant if we're about to move everything over, and we can always re-mint afterwards too". So once the import (step 5) is done and the kernel owns the key store, every room key is re-minted on the kernel, and the old values are revoked there. Holders get new links, the same path as a key we chose not to carry (step 3). This also retires any key value that leaked into history, board or pad-event text, which the closed-list import otherwise carries over as plain message content. Until the re-mint is done, **the snapshot file, and any rehearsal copy, stays private on Eclipse**: mode 0600 under `STATE`'s owner, not synced, not pushed and not copied to another node.

**A hazard that survives from review 4 #3.** Python's key mirror revokes in the kernel every link it acked earlier whose surface its current state no longer holds (`reconcile`, `keys_sync.py:345-364`; the boot pass `_adopt`, `:410-430`). It is on in production (`STAGE_KEYS_SYNC=1` in the live process). Its ack file holds 126 links covering all 102 open rooms. So Python must never boot with the mirror on against a reduced or redacted `STATE`, and once the kernel owns the key store, the mirror stays off for good. Otherwise one Python boot can revoke the links the kernel imported.

**Questions the sketch raises for Chaz (draft 5 must answer them):**

- **The browser UI goes down with Python.** Pad pages, Home and every `/r/{key}` screen stay down until Track 2 (U1 to U3) lands, unless the order changes. "A connector without regression" may be all Chaz needs. If so, the browser UI is an accepted regression, and draft 5 says so plainly.
- **Approvals have no answer surface.** Answers are Held off the connector (§7), and U3a is UI. Of 102 open rooms, 51 have had a person answer an approval. Until U3a lands, an agent that asks permission in a kernel room can only time out to deny.
- **The front turn (A4)** must run on the kernel before an imported room answers `post_message`.
- **A2 likely falls.** Forwarding's first reason ("the only incremental route", §4.1) no longer holds. The native-only order in §4.1 is close to this sketch, so phase 2's forwarding door, session pinning and F1's per-room routing may not be needed at all. §4.1's corrections in draft 4 (the forwarder sits in front of the SDK, and the true basis for pinning) stand only if A2 still resolves toward forwarding.

**What this makes moot:** phase 4's per-room flip, F3 (the park), the settle check, the abort and rollback split, `CW-` expiry across a flip, A7's restart question (restarts are now allowed), A8's false "Room closed" line (a stop posts nothing; the Discord mirror simply stops), and the 8 MiB cap.

**The freeze, named (review 4 #9).** The freeze is stage-python `611027f` (2026-12-12 12:50 -0500). That is the code the live process runs: `stage.py` was checked out back to `611027f` at 18:13:56, the server restarted at 18:14:35 as pid 263196, and `/local/rooms/{rid}/archive` answers 404 on `127.0.0.1:7872` at about 00:36Z. Two branches contradict draft 3's "`unarchive_room` has no HTTP route". `deploy/live-rook-ctx` (`d443242`) is not a descendant of `611027f` (its merge base is `67d81c3`). `fix/archive-on-live` (`d9a19aa`) does descend from `611027f`. Both add `/local/rooms/{rid}/archive`, whose `op=revoke` calls `unarchive_room` and refuses archive on `alive_in`. Neither branch is deployed. Under the pivot this matters only as a fact about what is frozen.

### 5.1 The live flip as written in draft 3 (superseded, kept for the record)


The merged RFC's one-writer argument depends partly on Python: "Python reads it (cached, short TTL) and refuses a write to anything the kernel owns." Frozen stage-python at `611027f` has no code that reads the ownership record, and the freeze means none can be added. The kernel half is built: `StageKernelMayWrite` (`serve_stage_ownership.go:45`) fails closed when the store is unavailable (`stage_ownership.go`, header). **So every fence for every phase 2 and phase 4 flip is on the kernel side, plus one Python action that already exists in frozen code: closing the room.**

What the kernel checks, by layer:

- **F1, the door** (`/mcp`, `/mcp-connector/{key}`). Each tool call is resolved to its room: by its `binding_id` (§6), its `room_id` argument, or none for a room-less tool. Then it is checked against the ownership record. That check happens in-process, on every call, with no cache: the kernel holds the record, so RFC Q8's caching rule does not apply here.
  - If the room is owned by python, the call is forwarded. If it is owned by kernel, it is answered natively, and a kernel-owned room's call is **never** forwarded.
  - If the record store is unavailable, a write-type call is refused with 503 on both paths, and a read may still forward. While the store is in doubt, no write lands anywhere.
  - Cross-room tools (`list_rooms`, `list_pending`, `boards_overview`) merge their reads from both sides. `create_room` creates a room on Python until the first room flips. After that, where new rooms are born is a reloadable setting that phase 4 turns to kernel.
- **F2, the listener** (`/r/{key}/*`, `/k/{key}/*`, the socket, and `/local/rooms/{rid}/*` when it comes through :7873). The listener resolves the key to its room from the kernel key store (`serve_stage_ui_keys.go`). If the room is kernel-owned or draining, the listener serves the request from the kernel or answers 502. It never proxies it to Python.
- **F3, the park.** F1 and F2 cover only traffic that passes through the kernel. Python also writes rooms from its own loops (heartbeat, YOLO expiry, work queue, Discord poll), and local tools reach it directly on `127.0.0.1:7872` (`stage.py:2585`; `stage-cli.py:221`, `stage_voice_mcp.py:32`, `console.py:30`). Neither path passes through the kernel. The only fence that frozen code offers for these is to make the room not exist in Python. Closing a room archives it (`stage.close_room`, `stage.py:1829`, then `rooms.archive_room`, `rooms.py:1938`). The room's state is appended to the kernel ledger as one envelope (`archive_envelope`, `rooms.py:1929`: declaration, full history, board and pad events) and read back and verified byte for byte. The room then leaves `ROOMS` and its keys leave `BY_KEY`. From then on every Python write path refuses it by construction: `room_or_404` (`common.py:262-287`), the connector's `_room` (`mcp_connector.py:644-663`) and the pad socket's key lookup. Python's loops find rooms through `ROOMS` (for example `yolo.py:46`), which the room has left. **One path survives the park: a work thread that is already running.** It holds the `Room` object itself, not a `ROOMS` lookup, so it keeps writing. That is why the drain refuses a busy room (step 1 below). The park test in phase 4's gate checks all of this rather than assuming it.

**The flip, per room:**

1. **Drain:** the room joins the kernel's reloadable draining set. F1 and F2 now refuse writes for it. Its open sockets stay connected to Python for the moment. **Precondition, checked before the room joins the set and again just before step 2: the room is not busy on Python.** `close_room` (`stage.py:1829-1870`) ends the front agent process and the seat proxy, but it never touches `work_threads`, `work_task` or the run tasks. A running work thread holds the `Room` object directly, so it keeps appending to `room.history` (`rooms.py:806`) after the room has left `ROOMS` and `BY_KEY`. `save_rooms` still writes archived rooms (`common.py:296`), and a finishing thread calls `self.submit` (`work.py:1962`). So the park is refused while `Room.busy()` is true (`rooms.py:1071-1073`: a live front worker, a live `work_task`, or any `work_threads`), or while the room's work queue is not empty, because queued tasks start in freed slots. The kernel reads both through existing loopback routes: `busy_rooms` on `/local/dev/status` (`stage.py:2108-2109`) and `queued` on `GET /local/rooms/{rid}/work` (`work.py:662`). A busy room waits until its threads finish, or someone stops them explicitly with `POST /local/rooms/{rid}/work {"cancel": true, "all": true}` (`stage.py:1420-1421`). The kernel never cancels work on its own.
2. **Park:** the kernel calls Python's `/local/rooms/{rid}/close` on loopback. Python archives the room, verifies the envelope, closes the room's sockets with 4410 (`stage.py:1853`) and ends its agent process. There is a window between the second busy check and the archive in which a frozen Python loop could start a turn. The settle check in step 3 catches it.
3. **Import, from two sources.** The archive envelope alone loses room state. `archive_envelope` (`rooms.py:1929-1935`) holds only the declaration (title, owner, members, key, prefs), the history, the board and the pad events. So the kernel reads two sources:
   - **The envelope**, already in its own ledger: history, board and pad events, verified by its content hash.
   - **The room's full rooms.json record**, the one with `archived: true` and `archive_tombstone` (`Room.to_json`, `rooms.py:536-559`). The kernel reads it from the file on disk. It carries what the envelope drops: `acp_session` and `past_sessions` (the room's Cog session), `work_queue`, `files`, `artifacts`, `member_keys`, `thread_id` (the Discord thread A8 depends on), `edit_mode` and `yolo_until`, the agents and turns (`agents_json`), `views`, `feed`, `session_host` and the kernel sequence numbers, `caps`, `field`, `digest_mode`, `last_canvas`, `last_discord_mid` and the rest of `to_json`.
   - **Settle check:** the record is read twice, a quiet stretch apart. If the two reads differ, or the record's `history` and `board` differ from the envelope's, something wrote the room after the park. The flip aborts and the room stays drained, owned by no writer, until it is rolled back to Python (see "Rollback" below, which needs a restart) and the cause is found.
   - **Checks:** counts and the last rev are checked against the envelope for history and board. Every top-level key of the record is either imported or on a named, reviewed drop list. A key that is on neither list fails the import, so a field added later cannot be dropped silently.
4. **Flip:** `room:<id>` is set to kernel in the ownership record, as a compare-and-set on its fence number.
5. **Reopen:** F1 and F2 serve the room from the kernel, and the room leaves the draining set. Browsers reconnect by themselves: `pad.js` reconnects after any close (`pad.js:1664-1666`) and lands on the kernel hub.

Draft 3 said writes are refused only between steps 1 and 5, "a few seconds". That no longer holds: the window includes waiting for work to drain, the settle stretch, two reads of `rooms.json` and an append of up to 8 MiB (review 4 #7). The point is moot under §5.0, where the whole Stage is down.

**Costs of the park, named:**

- `close_room` also posts "Room closed; the stage link no longer works." in a mirrored room's Discord thread and archives that thread (`discord_bridge.py:118-126`). For a room that is moving, that message is false, and its mirror stops until the Discord plugin lands in phase 5. 53 of the 102 open rooms have a thread. See A8.
- Local tools that call `127.0.0.1:7872` directly are refused for a parked room. They fail closed rather than writing twice. Serving them for kernel-owned rooms needs a kernel `/local` surface or repointing them (`STAGE_URL`, `STAGE_LOCAL` are environment settings, not code). That is phase 4 work and is not designed here.
- **Size.** The envelope goes to the kernel in one ledger append, which is capped at 8 MiB (`maxLedgerAppendBody`, `serve_ledger_append.go:66`). An archive that fails leaves the room exactly as it was (`rooms.py:1938-1970`), so an oversized room fails safe: it stays on Python. As measured on 2026-12-12, 1 of 102 open rooms is over the cap: `a1c4ef`, about 27 MiB, 22 MiB of it pad events. That room needs the cap raised for the `room-archive` bucket, or its pad events archived first (RFC Q3). The table's park test covers this.
- **Rollback** of a parked room cannot happen without a restart under the freeze. `unarchive_room` (`rooms.py:1989`) has no HTTP route, and stage.py only imports it (`stage.py:86`). So a rollback goes: drain the room on the kernel, stop stage.py, reverse-export the kernel's tail into its rooms.json record and clear `archived`, then start stage.py. That restart drops every Python socket. The RFC's gate "reverse export rehearsed on a test room" now rehearses this. See A7.

This assumes the freeze covers code and not operations. Closing a room through its existing route, stopping its work threads through theirs, changing environment settings and restarting stage.py (for a rollback here, and for the phase 3 flags in §4.2) are all treated as allowed. A7 asks Chaz to confirm.

## 6. Connector bindings: two namespaces, one writer each

A forwarded tool (`stage_sync`, `post_message`, `write_board` and the rest) carries a `binding_id`. Python resolves it only from its own `BINDINGS`, loaded from `STATE/connector-bindings.json` (`mcp_connector.py:69-79`, `_room` at `:644-663`). Frozen Python cannot read a kernel store. So the move cannot be a cutover from one store to another. Bindings split into two namespaces, each with exactly one writer:

- **`CW-` bindings, Python's.** Today's format: `CW-` plus 4 hex digits, which is 16 bits (`mcp_connector.py:1163`, `:1881`). Python stays their only writer for as long as it runs. Every tool that mints one is forwarded to Python until the first room flips: `attach_room`, `create_room`, `continue_conversation`. The kernel only *reads* the file, to route. Python writes it atomically (tmp then `os.replace`, `:181-191`) and saves new binds and drops at once, so a fresh binding is on disk before its first use. The kernel reloads the file when its mtime changes.
- **`KB-` bindings, the kernel's.** Opened in phase 4, minted only by a native `attach_room` (or create) for a kernel-owned room, and written only by the kernel. **They are designed to Decision 5 of ADR `identity-notary-and-connector-projection`, which is still a draft. If the ADR changes, this design follows it.** That means 128 random bits, bound to `(seat, client_id)`, and checked on every use. The seat is `act.sub` from the caller's resolved principal. Until the kernel seat registry exists (that ADR's P1), the binding is bound to `client_id` and records the seat it saw, and a call whose seat differs is refused.

**Routing** is by prefix, so no lookup is ambiguous:

- A `KB-` binding resolves only in the kernel store.
- A `CW-` binding resolves from Python's file while its room is Python-owned, and from the kernel's copy once its room has flipped (see "Expiry" below). The kernel applies F1 to the room it names: forward if python owns it, answer natively if the kernel does.
- For a `CW-` binding that names a kernel-owned room, the kernel checks the `client` field Python recorded against the caller's `client_id`. These counts are volatile, point-in-time readings: a restart prunes entries more than 24 hours old (review 4 saw 288 fall to 200). Review 2 counted 7 of 286 with no client. Draft 3 counted 7 of 288 (2 without the field, 5 with `client: null`). At 2026-12-13 00:36Z there were 216 entries, 2 without the field and 0 null. On the OAuth door, an entry without a client is refused (fail closed). A `guest` binding resolves only for that guest, as in `_room`.

**The share-key door has no `client_id`.** On `/mcp-connector/{key}` (and the enroll path) Python sets no request principal, so `_client_id()` returns None (`mcp_connector.py:253-257`; `:2725` drops any principal on those paths). Every binding minted there records `client: null`. Under the rules above, that door would have no path to a kernel-owned room, and RFC §9 keeps it. So both namespaces get one explicit exception, for those doors only:

- **Door credential in place of `client_id`.** On the key door, the kernel uses `door = "key:" + sha256(key)` where the OAuth door uses `client_id`. The key door already admits only a key that resolves to the principal `claude-web` (`_key_path_allowed`, `mcp_connector.py:2499-2511`), so the seat is `claude-web`. A `KB-` binding minted there is bound to `(claude-web, door)` and checked on every use like any other. On the enroll door, the token is single-use, so there is no lasting door credential. A `KB-` binding minted there is bound to the caller's kernel MCP session id (§4.1, "Session pinning") and ends with that session. Python's enroll sessions are memory-only too, so this loses nothing.
- **A null-client `CW-` binding** naming a kernel-owned room is honoured only when the call arrives on the key door or the enroll door. It is refused on the OAuth door. This is no weaker than today. Python treats a `CW-` binding as a bearer handle and does not check its client (`_room`, `mcp_connector.py:644-663`), and the key in the URL is itself a full bearer credential for that door.
- **Security notes.** The key is in the URL path, so any binding on this door is only as strong as the key. Rotating the key ends every `KB-` binding bound to it, because the hash no longer matches, and the caller re-attaches. The kernel stores only the hash, never the key. The exception applies on the key and enroll doors only. A call on the OAuth door never falls back to it.

**Expiry of a `CW-` binding once its room is kernel-owned.** Python's 24-hour expiry slides only when Python sees a use (`BINDING_TTL_S`, `mcp_connector.py:74-76`, `:634-637`). For a kernel-owned room, Python never sees one. On a restart, `_load_bindings` also drops entries whose stored `ts` is more than 24 hours old (`:211-212`), and its next save removes them from the file the kernel reads. So the kernel does not rely on Python's file for these:

- At step 4 of a room's flip, the kernel copies every `CW-` entry that names the room from Python's file into its own table, keyed by binding id. That table already holds per-binding sync state.
- From then on, a `CW-` binding for that room resolves only from the kernel's copy. It is honoured for at most 24 hours from the flip, with no sliding refresh, and then refused with "re-attach". A re-attach mints a `KB-` binding.
- Python cannot mint a new `CW-` binding for a parked room, because the room is not in `ROOMS`. So the copy is complete at the flip.

**Per-binding sync state** for both namespaces (the board hash Python keeps on each binding today, and the per-binding ack cursor of §8) lives in a kernel table keyed by binding id. The kernel never writes Python's file.

**Rollback** of a room drops the room's `KB-` bindings. Python cannot read them, so those callers get "unknown binding, call attach_room first" and re-attach.

**Phase 5 closes the `CW-` namespace.** Its entries are 16-bit and not seat-bound, so importing them as `KB-` bindings would break Decision 5. Each room's `CW-` bindings already have a fixed end, 24 hours after that room's flip (above). The namespace closes 24 hours after the last room flips, when the last of them has ended. A later `CW-` binding is refused with "re-attach". This replaces the RFC §8 plan to "import the bindings".

## 7. Held: off the connector for every client, permanently

This is a deliberate exclusion, not a gap. The Held list:

- pairing and devices;
- approvals at the grant level;
- answering a pending item from elsewhere;
- edit mode;
- secret reveal;
- member add, role and rekey;
- the device-local surfaces (presence socket, heard band, push-subscribe, app rooms and app pages);
- the operator `cog_*` tools, which live on a separate catalog.

Over ACP, `session/request_permission` is relayed only to the already-paired surface. No agent approves another agent.

The tool set is chosen from the resolved principal, never from caller input, and an unknown set gets zero tools. The fail-closed half is in code (`scopedLocked`, `mcp_tool_sets.go:188-200`). The "chosen from the principal" half is only documented until phase 1 adds the caller.

**Forward pointer:** approvals may be *projected*, shown as having happened along with their state, without projecting the grant. Duet is bringing a design for this. Phase 4's approval work waits for it, and this amendment does not reconstruct it.

## 8. Prior art this amendment builds on

- **Ruling `automatic-connector-lifecycle`** (cog workspace `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md`, 2026-12-06). It makes room sync and bidirectional wake one event-driven protocol. Required properties: stable event IDs, deduplication, ack/replay, a per-binding cursor that advances on ack, and loop prevention. The floor is a `room_delta` folded into every room tool's result. The ruling records this as a plan, not built, and `mcp_connector.py` at `611027f` has no `room_delta`. Bearing:
  - **Phase 3, native `stage_sync`:** it first replays identically to the frozen tool, which keeps the rev-based cursor of `_digest_history` (`mcp_connector.py:773-794`: changes since a rev, so an edited line resurfaces). Only after that replay passes does it add the ruling's `room_delta` and ack cursor, as additive fields. The cursor is kept per binding in the kernel's sync-state table (§6).
  - **A6, the Events family:** the ruling says proactive wake is a *detected* capability, not to be claimed until it is seen working. `subscribe_events` must keep the four event classes the ruling names distinct.
- **ADR `identity-notary-and-connector-projection`** (cog workspace `architecture/adrs/`, draft). Decision 5 governs the `KB-` store (§6). The wire attribution in Decision 3 is why forwarding sends the caller's own credential (§4.1).
- **Rulings `adr-by-slug`** (ADRs and RFCs are named by slug, not number) and **`coordinate-cutover`** (phase 2's gate).

Was the two-track principle itself already written down? Not as a definition of done anywhere I searched. I searched this RFC, the cogos ADRs (`docs/adrs/`), the cog workspace ADRs and RFCs (`architecture/`), the standing rulings, the insights and `cog memory search`. The closest precedents:

| Where | What it says | Why it is not this principle |
|---|---|---|
| ADR `identity-notary-and-connector-projection`, Context, last paragraph | "Chaz's steer (2026-11-28): the Stage connector protocol is the universal interface for the Stage, and everything is to be wired through it." | Same direction, but the ADR uses it only to put identity at the connector first. It sets no parity rule or definition of done. |
| Chaz, 2026-11-29 ("design north star", in Cog's user profile): "any interface for everything" | Every surface is a complete window onto the same Cog. | A product principle. It sets no migration gate. |
| Cog workspace `.cog/mem/semantic/projects/stage-v2-phase-zero-charter.cog.md` (2026-12-03), and its report `.cog/mem/working/2026-12-03-connector-first-class-phase-zero.md` §5 | The "connector as first-class" campaign. | It recommended keeping the connector inside stage-python as a package, marked "recommendation only, not adopted". Chaz's words in §1 supersede it, **pending a standing-ruling entry taken from his own words** (owner and pointers in §12). |
| This RFC §2 and §9: "One connector. Stage tools and UI tools share the kernel's one `/mcp`." | One endpoint. | One endpoint is not the same as parity. Nothing in the RFC says the UI may not keep paths the connector lacks. |

## 9. Open questions added to §13

Chaz decides these. Where a slice waits on one, it is named.

- **A1. Does stage-ui feed the kernel's UI server, or stay a separate client of the kernel API?** Open, and not decided here. It blocks the *shape* of U1 to U3, not their order. No Track 1 slice waits on it.
- **A2. Forward, or native-only, for Python-owned rooms?** Open. This amendment proposes forwarding (§4.1, with both orders). It blocks phase 2 and fixes the order of everything after phase 1.
- **A3. Approvals for a kernel-owned room.** Answers are Held off the connector, and about half the open rooms raise approvals (§4.2). The options are to keep those rooms on Python until all of Track 2 is done, or to pull U3a, the paired answer surface, ahead of the rest of Track 2. The table assumes the second. It blocks phase 4 for any room that raises approvals.
- **A4. Who owns the room front-turn runtime on the kernel** (§4.2)? It is related to RFC Q4 but separate from it. Q4 owns session leases and idle detach; A4 owns running Cog's turn for a room. It blocks phase 4.
- **A5. Conversations: which store is the truth?** Stage's `list_sessions` reads Hermes `state.db` (`stage.py:888`), while the kernel's `cog_list_conversations` reads the observatory index. The target map aliases the two, but they differ (gap list T1 #18). It blocks the native `list_conversations` and `read_conversation` in phase 3.
- **A6. `subscribe_events` as a tool, the existing `events/*` methods, or both?** The survey says both, because the methods are part of the frozen contract (gap list T1 #51). Shaped by the lifecycle ruling (§8). It blocks the Events family in phase 3, and the move of a room's subscriptions in phase 4.
- **A7. What does the freeze cover?** This amendment assumes it covers code only, so these operational steps are allowed: closing a room through its existing route (the park), stopping a room's work threads through their existing route before a park, changing `STATE/stage.env`, and restarting stage.py, both for a rollback (§5) and to turn on `STAGE_BOARD_KERNEL` and `STAGE_RUNS_KERNEL` (phase 3, §4.2). If Chaz would accept one exception to the code freeze, a loopback-only unarchive route would make rollback restart-free. **It blocks phase 3 (the boards and runs families) and phase 4.** The rest of phase 3 needs no restart.
- **A8. The Discord mirror of a moved room.** Parking posts a false "Room closed" line in the room's thread and stops its mirror until phase 5 (§5). The options are to hold mirrored rooms (53 of 102) on Python until the Discord plugin, to pull the plugin's sender half ahead of phase 4, or to accept the gap with a corrected line. It blocks phase 4 for mirrored rooms.

How the RFC's own §13 questions fall under this order:

- Q1 to Q3 (pad hub, presence, pad events) now affect U2, and through U2, phase 4.
- Q4 (session lifecycle) blocks phase 4.
- Q5 (needs-you source) blocks the widening of `list_pending` and the inbox work in phase 4.
- Q6 (Discord) is phase 5, and touches A8.
- Q7 (second hostname and one connector) blocks phase 1.
- Q8 (ownership record) is built (#768). Its caching question is moot, because Python never reads the record (§5).
- Q9 (per-caller scoping) is answered by the code: one `*mcp.Server` per named set (`mcp_tool_sets.go`).
- Q10 (live-line reconciliation) is overtaken by the freeze at `611027f`.

**Numbering caveat.** The relayed target map numbers its own open questions 1 to 8, and says its question 7 ("the orphaned Python parity builds") is answered by "Fold it in". I have not seen that list. In this RFC's §13, question 7 is the second-hostname question, which is still open. The two numberings are different lists and should not be merged.

**Other connections, flagged and not resolved:**

- **Declarations family and slice 0.1.** The target map's Declarations family (`read_declaration`, `declare`, `commit`, `reconcile`, plus a workflow subset whose shape is open) would make node declarations first-class kernel MCP tools. That supports the kernel reading its own node declaration natively in Go, which b-873cc4 is testing. Where slice 0.1 lives is b-873cc4's call.
- **Prior parity builds.** Following "Fold it in", their findings become proposed constraints on the kernel versions (gap list, "Inherited constraints"). None of their code is merged into frozen stage-python, and nothing there needs further action.

## 10. Evidence

`docs/rfc-drafts/stage-connector-gap-list-2026-12-12.md`, measured at stage-python `611027f` and cogos `645b7e8`:

- **Track 1:** 52 rows in 10 families, plus the Held list, the inherited review constraints, and a reconciliation table against the prior parity list (26 gap rows naming 30 tools). It marks 7 Track 1 disagreements with the target map or the prior list (T1 #7, 11, 15, 18, 22, 24, 51) and 5 findings neither had. Two of those findings, `fetch_attachment` and the MCP Events methods, are the same items as disagreements #15 and #51, seen from the other list, so Track 1 has 10 distinct differences.
- **Track 2:** all 118 distinct routes (64 UI-only, 12 partial), 34 pad-socket message types and 13 home API values, each with `file:line` on both sides. It marks 1 Track 2 disagreement (T2.3 #9, `app-room`).

Measurements added in draft 2, from live state files on 2026-12-12 (stage-python `STATE`):

- rooms.json: 138 rooms, 102 open. 62 have an `approval:` line and 51 a person-answered one. 53 have a Discord thread.
- connector-bindings.json, point-in-time and volatile (restarts prune entries more than 24 hours old): 283 entries, 178 used within 24 hours (draft 2). Draft 3: 288 entries, 7 with no `client`. 2026-12-13 00:36Z: 216 entries, 2 with no `client`.
- mcp_events.json: 1 subscription.

## 11. Review log

- **Review 1 (fresh context, Opus, on `d95be5f`): FAIL.** `conv:hermes-cog/77d1182f-a87c-4c0a-a95e-59b73b40aece#m2316558`. Dispositions:

| # | Finding | Disposition in draft 2 |
|---|---|---|
| 1 | A2 quietly decided | §4.1: forwarding is *proposed*, with reasons. The native-only order is written out. A2 stays open. |
| 2 | Pad-socket coupling hidden | §3 "Where the tracks join", and §4.2: phase 4 depends on U2 and, for approval rooms, on U3a. The claim that most rooms raise approvals was checked against code and live state (51 to 62 of 102). A thin forwarder was rejected, with the reason given. |
| 3 | Binding store contradiction | §6: two namespaces with one writer each, prefix routing, a kernel read-only view of Python's file, and the phase 5 close. |
| 4 | Under-declared scope | §2 Supersedes, with 20 rows. The sweep added 9 the review did not list (†). Draft 2 said 11 here, which was wrong. |
| 5 | Freeze breaks Python-side fencing | §5: fences F1, F2 and F3 (park), the five-step flip, and their costs. |
| 6 | "13 disagreements" | Recounted: 7 Track 1 and 1 Track 2 disagreements, plus 5 findings, of which 2 overlap. Fixed here and in the gap list. |
| 7 | Charter supersession stated as fact | §8: "pending a standing-ruling entry". The rulings file is not edited here (see the report). |
| 8 | `automatic-connector-lifecycle` missed | §8, with its bearing on phase 3 and A6. |
| 9 | 128-bit `(seat, client_id)` bindings | §6, `KB-` store. |
| 10 | ADR by number | Slugs throughout. |
| 11 | Cutover gate dropped | Phase 2 gate. |
| 12 | Unpointed sources | §1 and the gap list header carry conversation pointers. The target map's Claude Doc has no URL available. |
| 13 | Boards "only a flag flip" | §4 reason 1, and §2 (boards bullet). |
| 14 to 17 (NIT) | | Applied in the gap list (14, 15, 17) and in §9 A4 (16). |

- **Review 2 (fresh context, Opus, on `659eca1`): FAIL.** Its findings reached this draft through the dispatch brief to work thread b-eb37d6 (room 65e38d). Dispositions:

| # | Finding | Disposition in draft 3 |
|---|---|---|
| 1 (MUST) | Work threads keep writing after the park | §5 F3 names the surviving path. Flip step 1: the drain refuses a room whose `busy()` is true or whose work queue is not empty, checked twice, and only an explicit stop clears it. Phase 4's park test also checks that the rooms.json record is unchanged. |
| 2 (MUST) | The envelope drops room state | §5 step 3: two-source import (envelope plus the archived rooms.json record), a settle check, and a closed list of imported or dropped keys. |
| 3 (MUST) | Resources and MCP session state | §4.1 reason 3 corrected (stateful FastMCP). New §4.1 "What phase 1 forwards": default forward of every method, including the 8 resources (review 2 said 7) and the prompt, per-item routing, `ui://` forwarded from phase 2 and native in phase 3, and one-to-one session pinning. No tool needs session-scoped features, so none is scoped out. |
| 4 (MUST) | A7 also blocks phase 3 | Phase 3 row flags the restarts for `STAGE_BOARD_KERNEL` and `STAGE_RUNS_KERNEL`. §9 A7 blocks phase 3 (boards and runs) and phase 4. |
| 5 | Dead message pointers | `#m2315526` and `#m2316135` replaced by `#m2321064` (19:49Z) and `#m2321072` (19:51Z), here and in the gap list. |
| 6 | Null-client count, and no `client_id` on the key door | §6: 7 null-client entries. An explicit key-door and enroll-door exception, with security notes. |
| 7 | `CW-` expiry for a kernel-owned room | §6 "Expiry": copied to the kernel at the flip, fixed 24 hours from the flip, no sliding refresh. |
| 8 | Unowned rulings loop | §12 names the owner and the corrected pointers. |
| NIT | † count | 9, not 11 (§11, review 1 row 4). |

- **Review 4 (fresh context, Sonnet, on `e697f00`): FAIL.** This was the first review to complete on draft 3. The verdict is recorded at cog workspace `.cog/run/reviews/cogos-776-e697f00-round4.json`. Chaz's 00:40Z pivot arrived while draft 4 was being written. Dispositions:

| # | Finding | Disposition in draft 4 |
|---|---|---|
| 1 (MUST) | Settle check uses `busy()`, misses hearing, speech, meetings and delegations | Verified (`rooms.py:1071-1073` against `jobs.py:408-436`). Moot as a park precondition. Kept in §5.0 step 2: `alive_in` lists what a stop kills. One correction: `alive_in` has no `meeting_on` term. |
| 2 (MUST) | Abort and rollback conflated, no retry bound, `CW-` across rollback | Moot: there is no live flip. §5.0 step 6 leaves draft 5 to define rollback before and after the kernel's first write. |
| 3 (MUST) | The park lets the key mirror revoke the room's kernel links | Verified (`keys_sync.py:102`, `:363-364`; `archive_room` never calls `request()`). Measured: 0 of the 36 archived rooms keep an acked link. The park is moot. The hazard survives as the mirror-off rule in §5.0, and per-room key import with a resolve test is §5.0 step 5. |
| 4 | events/* cannot be built inside the Go SDK | Verified (go-sdk v1.5.0). §4.1: the forwarder sits in front of the SDK handler and answers `initialize`. |
| 5 | Session pinning's justification is false | Verified (`scope["user"]` is never set). §4.1 reason 3 corrected. Pinning is now defense in depth, with credential retention bounded. |
| 6 | `alive_in`, not `busy()` | Same as #1. |
| 7 | "A few seconds" | Withdrawn (§5.1), and moot. |
| 8 | The closed import list misses per-room state | Applied in §5.0 step 3, over the whole `STATE` tree, measured. |
| 9 | Freeze not named, and a newer branch adds an unarchive route | §5.0, "The freeze, named": `611027f` is what runs live. Both branches that add the route are named, and neither is deployed. |
| 10 (NIT) | "Satisfies" a draft ADR | Softened (§6). |
| 11 (NIT) | Volatile binding counts | Dated as point-in-time (§6, §10). |

- **Draft 4 has not been re-reviewed, and it should not be reviewed as a migration design.** The next round is draft 5, which rewrites §5 (and phase 4, §6 "Expiry", A2, A7 and A8) around §5.0. Review that.

## 12. Open loops this amendment does not close

- **Standing-ruling entry for the charter supersession (§8).** Owner: Cog, through the front thread of Stage room 65e38d, the next time the cog workspace is touched for this migration. Close condition: an entry in `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md` taken from Chaz's own words. A Duet relay may be recorded as `Quote check: attested-by-duet`, as the `automatic-connector-lifecycle` entry was. Sources: 19:20Z `conv:hermes-cog/b0fd9ce4-5286-4e5a-905d-d3b20e7b04b7#m2308030`, 19:35Z `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2310608`, and the 19:49Z and 19:51Z relays `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064` and `#m2321072`. This cogos PR does not edit the rulings file.
- **Ruling entry and pointer for the 00:40Z pivot (§5 banner).** Owner: the front thread of Stage room 65e38d. Close condition: a conversation pointer to Chaz's words, and a standing-ruling entry ("Python Stage downtime during migration is allowed; the goal is a connector without regression").
- **Draft 5, the rewrite around §5.0.** Owner: the front thread, by redispatching this card. Close condition: §5, phase 4, §6 "Expiry" and A2, A7 and A8 rewritten for the snapshot cutover, then a fresh review by a different model.
