---
type: rfc-draft
slug: rfc-stage-into-the-kernel-amendment-two-tracks
title: "Amendment 1 to Stage into the kernel: connector first, UI as its own later track"
status: draft
amends: "docs/rfc-drafts/stage-into-the-kernel.md"   # every changed clause is listed in §2 "Supersedes"
scope: "Changes the definition of done, the phase order, the cutover mechanism (snapshot cutover with Python stopped), key and binding import. No code or live config changes."
relates:
  - "docs/rfc-drafts/stage-connector-gap-list-2026-12-12.md"   # the evidence: Track 1 and Track 2 gap lists
  - "docs/migrations/stage-into-the-kernel-step-log.md"
author: "Cog work thread b-497715 (Opus), 2026-12-12; draft 2 by work thread b-fa1630 (Opus), 2026-12-12; draft 3 by work thread b-eb37d6 (Opus), 2026-12-12; draft 4 by work thread b-010b1f (Opus), 2026-12-13; draft 5 by work thread b-22eaad (Opus), 2026-12-13"
---

# Amendment 1: connector first, UI as its own later track

> **Draft 5. Do not merge.** It rewrites the migration mechanism around Chaz's 00:40Z decision (Python Stage downtime is allowed): §4 phase order, §5 the snapshot cutover, §6 bindings and connector keys, §9 questions. It also folds in the rulings that landed by 01:50Z: Duet adopted the sequencing, imports still-valid `CW-` bindings as-is (siding with Dot) and added Dot's gate; Chaz said "Import by hash" for guest keys. The live flip of drafts 1 to 4 is gone (§5.9). Draft 5 goes to a fresh review by a different model, then to Dot.
>
> Drafts 1 (`d95be5f`), 2 (`659eca1`) and 3 (`e697f00`) each failed a fresh review. Draft 4 (`a14248d`, plus `580f122`) was not reviewed as a design. §11 lists what changed. Where this amendment and the RFC disagree, this amendment is the one under review. The tool-by-tool evidence is in the companion file `stage-connector-gap-list-2026-12-12.md` and is not repeated here.

## 1. What Chaz said

These are Chaz's words, relayed via Cog on Duet on 2026-12-12. They were relayed, not countersigned, and the standing rulings file has no entry for them yet. Each pointer resolves in the cog workspace with `scripts/cog ctx resolve <pointer>`. They are internal conversation records, not public URLs.

> 19:20Z: "I want to have the connector become the full-featured core of the whole apparatus, and the default UI to be only one way of configuring it."
> (Quoted in the dispatch brief to work thread b-497715: `conv:hermes-cog/b0fd9ce4-5286-4e5a-905d-d3b20e7b04b7#m2308030`.)

> 19:35Z: "I think it should probably move into the kernel's UI, but I think maybe that is a separate thing from moving the connector over there. ... the main thing is like to get rid of Stage Python, which currently is the UI and the connector. We need to replicate both the UI and the connector. And the first most important thing is the connector itself. And then we honestly don't even need a UI at first because we already can just use the existing interfaces that we already have the connector attached to."
> (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2310608`.)

> 19:42Z, on the earlier stage-python parity builds: "Fold it in."
> (Relayed by Cog on Duet at 19:49Z: `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064`.)

> 00:40Z (2026-12-13): "Yes. I don't care if the current stage goes down in the meantime, either. As long as you can give me a connector afterward that works without regression."
> (Relayed by Cog on Duet into Stage room 65e38d as line `m-411a7fd1`; front-thread copy `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333269`.)

> 00:45Z: "please do not allow things like that to sit for two hours without movement when there are same suggested defaults. Either escalate it to my attention sooner, or just move on with the defaults."
> (Relayed by Cog on Duet: `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333387`. Secrets, access changes and deletions still wait for his yes.)

> 01:07Z: "These are all our own keys, they are irrelevant if we're about to move everything over, and we can always re-mint afterwards too" (§5.8; relayed, pointer carried from `580f122`, none in this conversation).

> 01:50Z, on guest-connector keys: "Import by hash"
> (Relayed by Cog on Duet into room 65e38d as line `m-50d28d10`; front-thread copy `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2334402`.)

## 2. Supersedes

Each row is a clause of the merged RFC whose meaning this amendment changes. Draft 5 re-swept the table for the snapshot cutover. Rows that only served the live flip of drafts 2 to 4 were rewritten or removed.

| RFC clause | Change |
|---|---|
| §2, "Done means Python gone" and the "What leaves the Stage" row for Stage core | Done is reached through two tracks (§3). The UI's home is open (§9 A1). The rule that a UI never gets a path the connector lacks is new. |
| §4, phasing by incremental owned-prefix flips, with Python live throughout | Replaced by §4: shadow, rehearsal, then one cutover window in which Python is stopped (Chaz 00:40Z), followed by Track 2. |
| §5.2 last paragraph, "so phase 4 needs no SDK fork" | The `ui://` resources and `stage_view` are native in phase 1. The SDK finding itself is unchanged. |
| §6, Voice row, "they join the kernel's Stage tools in phase 4" | They join in phase 1, merged into their families (gap list T1 #7, 21, 34, 46, 47). |
| §6, needs-you inbox row, and §6.3, "before the Home room moves" | After the cutover, before U3b. |
| §7 rows 3 and 4 (approvals, fail safe first) | Unchanged as a rule. Until U3a, `confirm` and `never` holds expire to deny (§9 Q-B). |
| §8, ownership-record bullet: "Python reads it ... and refuses a write to anything the kernel owns" | Frozen Python reads nothing. The record is used kernel-side only, through two groups: `group:stage-keys` and `group:stage-writes` (§5.1). |
| §8, boards bullet: "ends the dual write by making Python a reader of the kernel board" | No dual write and no Python reader. Python is stopped before the import (§5.3). |
| §8, table row "Share keys and people": "import the bindings", writer "Kernel" | Keys: already in the kernel store by hash, verified, plus the guest key and the enroll token by hash (§5.0, §6). Bindings: still-valid `CW-` bindings are imported as-is, with Python's own lifecycle (§6). |
| §8, table rows "History lines", "Approvals" and "Push": "Python appends through the kernel", "Python until the group flips" | Python never writes through the kernel. Everything moves once, from the stopped `STATE`, through the closed list (§5.6). |
| §8, last paragraph: "A room moves as a unit: freeze its writes ..." | Replaced by the snapshot cutover (§5). The pad socket returns with U2. |
| §9, "In phase 4, `stage.myrgic.com`'s `/mcp` and `/mcp-connector/{key}` become owned prefixes" | They become owned at the end of the cutover window (§5.7), with `/mcp-connector/guest/mcp`. The token continuity check is in phase 1. |
| §9, "MCP events subscriptions are empty today" | Not true. One subscription was on file. It is imported (§5.6). |
| §10, intro and phase table | Replaced by §4.2. |
| §11, "Two writers on one store" | There is no window with two writers: Python is stopped before the import, and kernel writes are fenced until it is verified (§5.1). |
| §11, "Pad socket drops on flip" | The pad socket is down from the stop until U2. The conformance test is U2's gate. |
| §11, "Live line diverged from main", "reconcile before phase 1" | Overtaken by the freeze at `611027f`. |
| §11, "the retirement date is set once phases 1 to 4 are done" | Now: once the cutover, U1 to U3 and the end of `CW-` are done. |
| §11, rollback of a stateful flip (and §1's "also exports its state back") | No reverse export. A full rollback is possible until writes are admitted. After that, rollback loses kernel-side writes (§5.7). |
| §13 Q1 to Q3, Q8 and Q10 | See §9. |

These clauses are unchanged, and stay binding: §5.1 (the three phase 0 seam changes), §7's fates and its fail-safe-first rule for rows 3, 4, 9 and 17, §9's continuity conditions (hostname, path, issuer, tool contract) and its per-caller scoping, and §12.

## 3. New definition of done (replaces the RFC's §2 headline)

**Done means Python gone, reached through two tracks:**

- **Track 1, the connector, comes first.** Everything a person or seat can do on the Stage today can be done through the kernel's `/mcp` stage tool set, through the same kernel API any UI will use. Nothing is left that only a UI path can do, except the Held list (§7). During Track 1 the interface is the connector clients that already exist (Claude, ChatGPT, the Duet seats, Hermes over ACP).
- **Track 2, the UI, comes later.** The Stage's screens move onto the kernel's UI server and consume the same API as the connector. The shape of that move is open (§9 A1).
- **stage-python retires only when both tracks are done.** RFC phase 5 keeps the same content.

The rule behind both tracks: **a slice that adds a capability lands it in the kernel API and on the connector first. A UI consumes that API and never gets a parallel path.** Held items (§7) are the only capabilities a UI may have that the connector never gets.

**Where the tracks join.** Under the snapshot cutover (§5) they join at one point: the stop. From then on the connector is the only surface until Track 2 lands. A kernel room's pad socket and its paired approval answers come back with U2 and U3a, not with the room (§4.2, §9 Q-A and Q-B).

## 4. Phase order (draft 5: the snapshot cutover)

**The call:** split the work into two tracks. Build connector parity on a second hostname while Python still runs. Then do one coordinated cutover: stop Python, snapshot, import, verify, then flip the door. The browser UI (Track 2) lands after that. Doing connector-equivalents before UI-equivalents *inside* each existing phase does not work, for these reasons:

1. **stage-python is frozen** (step log Entry 1, Chaz 17:48Z) at `611027f`. During the overlap the Python UI cannot be changed to read a kernel API, so a phase has no "UI half" that could follow its connector half. A UI port only exists once Track 2 exists.
2. **The pad socket hub is the largest port** (RFC §13 Q1), and it is pure UI. Under the snapshot cutover it gates nothing in Track 1. It gates only the return of the browser screens (U2).

**What changed in draft 5.** Chaz allowed Python Stage downtime at 00:40Z (§5). Duet then adopted this order at 01:50Z, on the planning thread's correction (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2334370`, Stage room 65e38d line `m-a4a228b1`): "shadow hostname first, rehearse import from a state copy, stop Python, snapshot, import, then flip /mcp". The rest of this section is written for that order. Chaz can still overturn it.

### 4.1 A2 is closed: native only, no forwarding

A2 asked whether the kernel door should forward Python-owned rooms to Python. **Under the adopted order nothing is forwarded.** The door flips only after every room has been imported, so no room is Python-owned on the kernel side of the door. Draft 4 gave three reasons for forwarding. The first (the only incremental route) assumed no downtime. The second (a native tool needs a forwarded twin as its oracle) is met by replaying against Python's production `/mcp` from the second hostname while Python still runs (phase 1). The third (a stateless flip) is not needed, because the cutover is a stop rather than a flip.

What falls away with it:
- the forwarding door and its raw-HTTP layer in front of the Go SDK;
- one-to-one session pinning and credential retention;
- F1's per-room routing between python and kernel;
- the merged cross-room reads.

The draft 4 corrections about the SDK and session pinning stay true as facts about the code. Nothing in this design depends on them. **The `initialize` result** is the kernel's own from the first native answer. It must declare the `events` capability, because `events/*` stays part of the frozen contract (A6).

### 4.2 Phase table

"Was" names the RFC phase each piece comes from.

| Phase | Track | Work | Was | Exit gate |
|---|---|---|---|---|
| 0. Get ready | both | **Unchanged.** HCL declaration, one restarter, keys import and slice 0.1, exactly as in the RFC. | 0 | As in the RFC |
| 1. Shadow connector, native | 1 | On the second hostname (RFC Q7), against the production kernel: per-caller scoping (a listener route that calls `WithMCPToolSet` with the set chosen from the *resolved principal*; no caller does this at `645b7e8`); the multi-host guard; **native** stage tools, family by family in the order the old phase 3 gave (memory and node, inference, boards, work as runs, then the Gap and New families with their inherited constraints); the 8 resources, the `stage_status` prompt and the `events/*` methods (A6); the three doors `/mcp`, `/mcp-connector/{key}` and `/mcp-connector/guest/mcp` (§6); **the front turn** (A4); **the OAuth CIMD documents and consent callback** (`/oauth/clients/{dsh,cog-duet,cog-codex}`, `/local/oauth-consent`, gap list T2.1 #67, #116 to #118). Python serves these today, and new or renewed authorizations fail without them once Python is down. **Write fence:** every kernel stage-tool write is refused unless the ownership subject `group:stage-writes` is `kernel` (§5 step 0). That subject stays `python` through phase 1, so the shadow serves reads only. | 1, 3 | **G1, replay parity:** every tool, resource and the prompt is replayed field by field against Python's production `/mcp`, with the frozen result shapes (gap list, inherited constraint 4). Listed as each kind of caller, the catalog shows no operator tool. A token held by a real seat introspects (token continuity, RFC §9). |
| 2. Rehearsal | 1 | A **rehearsal kernel**: a scratch workspace on a spare port, never the production kernel or its ledger. It is loaded by the real importer from a copy of `STATE` taken while Python runs (§5, step 1). The full acceptance set runs against it. | new | **G2** (import verification), **G3** (Dot's gate, Python unreachable) and tests **T-a to T-h** (§5.6), all against the rehearsal kernel. The measured import time sets the expected seat blackout. |
| 3. Cutover window | 1 | §5 steps 2 to 6: stop Python, snapshot, import into the production kernel, verify, run G3 again on the production kernel through the second hostname with Python stopped, then flip `/mcp`, `/mcp-connector/{key}` and the guest door to kernel-owned, and admit writes. **Needs Chaz's go at execution time** (standing ruling `coordinate-cutover`). | 2 and 4 (flip), merged | G2 and G3 on production. Then T-a, T-c and T-d again on the public hostname after the flip. |
| U1. Static UI and apps | 2 | Static UI, avatar packs, MonEngine, energy (as a UI artifact), oracles, Oscine and studio bridges (rows 23, 24), the pairing and devices pages. | 2 (UI groups) | Each group is owned with no 502s for a quiet stretch. |
| U2. Room screens | 2 | Pad socket hub, presence, heartbeat and pointer check (row 11), and the pad-socket conformance test with a forced reconnect. | 1 (pad test), 3 (screens) | The client is seen reconnecting. Every Track 1 tool the screen uses goes through the same kernel API. |
| U3a. Paired answer surface | 2 | The paired-device answer surface for the approval classes that a relay cannot answer (§9, Q-B). | 3 (Home), part | A held `confirm`-class approval in a kernel room is answered from a paired screen, and an expired hold stays a deny. |
| U3b. Home | 2 | Home last. | 3 (Home) | Home works on the kernel. |
| 5. Retire Python | both | Voice and ear to mod3, Discord into the plugin (rows 1, 14), retire rows 2, 5, 10, 12 and 18. The `CW-` namespace closes when its last imported binding expires (§6). | 5 | Nothing routes to :7872, and the stopped `STATE` is archived (its deletion needs Chaz's yes). |

**Dependencies, stated once:**

- 0 → 1 → 2 → 3, in order. U1 can start any time after phase 0, and U2 needs phase 1's second hostname for its conformance test.
- **Phase 3 needs A4 (the front turn) built and passing T-c.** Today `post_message` calls `Room.submit` (`rooms.py:1123`), and Python runs Cog's turn over ACP or kernel managed sessions. For a kernel room the kernel has to run that loop, or `post_message` writes a line nobody answers. RFC §7's 28 loops do not list it, because it runs per request.
- **Phase 3 does not need U2 or U3a.** The browser UI is down from the stop until U1 to U3 land (§9, Q-A). Approval classes that only a paired screen can answer fail safe to deny until U3a (§9, Q-B).
- Phase 5 needs phase 3, U3b and the end of the `CW-` namespace.

## 5. The snapshot cutover (draft 5; replaces the live flip)

Chaz, 2026-12-13 00:40Z, relayed by Cog on Duet: *"Yes. I don't care if the current stage goes down in the meantime, either. As long as you can give me a connector afterward that works without regression."* The relay is Stage room 65e38d line `m-411a7fd1`, which reached the front thread as `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333269` (00:41:45Z). It is a relay, not his own message, and the rulings file still needs an entry (§12).

So Python Stage downtime is allowed, and **"without regression" is measured on the connector**: every seat's connector keeps working after the cutover with nothing for the seat to redo. The browser UI is a separate question (§9, Q-A).

The order is in §4. This section designs each step. A step that changes the live node runs only in phase 3, inside a window Chaz has said go to. Everything before that is build and rehearsal.

### 5.0 Facts this design rests on (measured 2026-12-13, about 01:15Z to 01:55Z)

- **`STATE`** is `/home/cog/.hermes/profiles/cog/lanes/runs/stage` (the live process's `STAGE_STATE`): 1.2 GB, 144 top-level entries and 1,719 files. Inside it, `uploads/` is 666 MiB in 955 files across 65 directories (54 named by room id), and the largest single file is 19 MB. `rooms.json` holds 138 rooms (102 open), 32,481 history lines and 3,226 board cards. Every room record has the same 43 top-level fields, except `kernel_seqs`, which 115 rooms have.
- **The kernel share-link store already holds every Python key, by hash.** Python's mirror (`keys_sync.py`, `STAGE_KEYS_SYNC=1` in the live process, pid 918528 since 20:01:54 -0500) has kept it in step. `GET /local/keys` answers `stage 126, kernel 126, diffs 0`: 102 room-owner links, 8 member links, 3 home links and 13 devices. The store is ledger-backed (`.cog/ledger/identity-share-links/events.jsonl`, 449 events) and rebuilt at boot (`RebuildShareLinkStoreFromLedger`, `serve.go:300`). `Import` is idempotent for a hash already live on the same surface (`serve_share_links.go:201-215`). **So for these 126 keys, "import by hash" is a verify step: nothing is written.**
- **What the mirror does not cover**, all hash-only on Python's side: the guest key (`guest-connectors.json`: 1 record, `vroku`, agent Rook, 4 allowlisted rooms, `key_hash`), the enroll tokens (`connector-enroll.json`: 2 records, 1 pending and 1 consumed) and the devices file's spent single-use records.
- **The mirror's danger is real and has happened.** `_adopt` (`keys_sync.py:409-430`) revokes every kernel link that its ack file vouches for and that its state no longer holds. Its own comment records that on 2026-10-16 a throwaway Stage with empty state revoked 43 live links. The mirror defaults to on when the variable is unset (`os.environ.get("STAGE_KEYS_SYNC", "1")`, `:147`). `restart-stage.sh`'s own preflight boot (`:60`) does not set it off. It is safe only because it runs against an empty temp directory with no ack file.
- **Bindings.** `connector-bindings.json` holds 215 `CW-` bindings (211 used within 24 hours), across 23 rooms. Each records `room_id`, `ts` and mostly `client`, `session` and `board_hash`. None is a guest binding. The TTL is 24 hours and slides on use (`_live_binding`, `mcp_connector.py:633-641`). The `stage_sync` cursor is held by the caller: it is `r<N>`, a room revision (`_cursor_rev`, `:675-684`). 25,004 of the history lines carry a `rev`.
- **Approval holds.** `approval_holds.json` holds 35 records: 1 `held`, 22 expired, 10 consumed and 2 superseded. By class, 15 are `relay-ok`, 17 `confirm` and 3 `never`. A `relay-ok` hold can be answered on the connector today: `approve ap-…` sent through `post_message` (`mcp_connector.py:1466-1477`, `approval_hold.relay_answer`). `confirm` and `never` holds need a paired screen.
- **Ownership groups.** The ownership record accepts `group:<name>` subjects (`stage_ownership.go:95-108`), and `KernelMayWrite` fails closed (`:363-373`). Two groups are used below: `group:stage-keys` and `group:stage-writes`.
- **Blobs stream.** `PUT /v1/blocks/{hash}` hashes as it streams into the store and renames only on a match (`serve_blocks.go:193-199`), so upload size does not need a special path.
- **Disk.** `/` has 647 GB free.

### 5.1 Step 0: two kernel guards, built in phase 1 (the mirror hazard, designed out)

The hazard: one Python boot with the mirror on, against a state that no longer matches the kernel's, revokes live links. Frozen Python cannot gain a boot-time check. So the guards sit where code can still change, plus two operational locks:

1. **`group:stage-keys` (kernel-enforced, authoritative).** When this subject is `kernel`, the three mutating HTTP routes `POST /v1/stage/keys/import`, `/mint` and `/{id}/revoke` refuse every caller with 409 `kernel_owns_keys`, and they write nothing. The kernel's own importer and its native stage tools call the store in-process and are not affected. This holds even against someone starting `stage.py` by hand with the mirror on: the mirror's revokes fail, and the mirror only logs and retries (`keys_sync.py:368-381`, and "It never blocks or breaks the Stage", header). `list` and `resolve` stay open, so `/local/keys` still works as a read-only check.
2. **`group:stage-writes` (kernel-enforced).** Every kernel stage-tool write, and every write through the doors, is refused with 503 `import_in_progress` unless this subject is `kernel`. It is `python` through phases 1 and 2, so the shadow is read-only. It becomes `kernel` only at step 6, after verification. This is "import before admitting writes".
3. **Python pinned off (operational, under the A7 default: the freeze covers code, not configuration).** Right after the stop (step 2), `STATE/stage.env` gets `STAGE_KEYS_SYNC=0` and `STAGE_KEYS_MINT=0`, and `cog-stage-watchdog.timer` and `cog-stage-usage.timer` are disabled (`systemctl --user disable --now`). The watchdog is the only thing that restarts Python on its own: it runs `restart-stage.sh` after two failed health probes (`deploy/stage-watchdog.sh`). These two lines are the only change to `STATE` after the stop, and the manifest records them as a delta (step 3).
4. **The mirror stays off for good.** Nothing in this design turns `group:stage-keys` back to `python`, except an explicit rollback (§5.7). From then on the kernel is the only writer of the key store.

Tests: T-h (§5.6).

### 5.2 Step 1 (phases 1 and 2): parity, then a rehearsal

- **G1, replay parity (phase 1).** A replay harness, built in phase 1 under `internal/engine/stagereplay/`, records a fixed call script against Python's production `/mcp` on `stage.myrgic.com` and runs the same script against the shadow on the second hostname. The script covers every tool, resource and the prompt; `tools/list` and `resources/templates/list` as each principal kind (OAuth seat, key door, guest door); and the frozen error strings for an unknown binding and an archived room. It is compared field by field, with ids and timestamps masked by a declared mask list. While the shadow holds no rooms, room-scoped calls are compared after the rehearsal import (phase 2), not before.
- **The rehearsal kernel (phase 2).** This is a kernel binary from the same commit, on a spare port, with its own scratch workspace. It never uses the production ledger. It is loaded by the real importer from a **rehearsal copy** of `STATE` taken while Python runs (`cp -a` into a 0700 directory under the cog workspace's `.cog/run/`, which git ignores). A copy taken live may be torn mid-write. That is acceptable for a rehearsal, and the manifest of the real cutover is taken after the stop. The rehearsal copy contains raw keys, so it stays on the node running the migration, mode 0700, and is removed after phase 3. The removal is listed for Chaz's yes, because it is a deletion.
- **What passes means, concretely:** the replay matches; G2 holds against the rehearsal copy's manifest; G3 and T-a to T-i (§5.6) pass against the rehearsal kernel. The importer's wall time is recorded. Along with the snapshot time, it is the expected seat blackout in phase 3.

### 5.3 Step 2 (phase 3): stop Python, recording what dies

**Needs Chaz's go at execution time.** It is the start of the downtime (`coordinate-cutover`). The design is planning-level until then.

1. Announce it in the room(s) Chaz names, with the expected blackout from the rehearsal.
2. **Record what dies:** `curl -s http://127.0.0.1:7872/local/dev/status`, then save its `alive` list (from `jobs.alive_in` over every room, `stage.py:1971-1983`, `jobs.py:408-436`: front turns, work threads, background delegations, hearing, speech) and `busy_rooms`. Also save `GET /local/keys`, and `stage-cli.py work <rid> --status` for each busy room. These go to `<snapshot>/stop-record.json`: `{stopped_at, pid, alive:[{room, kind, id, what}], busy_rooms, keys_check, work:{rid: …}}`. If `alive` is not empty, Chaz decides: wait, or stop over it. Each item is then also a line in the room when the kernel serves it, the way `restart-kills.json` is delivered today.
3. **Stop:** disable the watchdog timer first, so it cannot restart Python, then send `SIGTERM` to the pid listening on :7872. `restart-stage.sh` and `/local/dev/reload` are not used, because both restart Python. Wait until the pid has exited and `:7872` refuses connections. Every Python write path saves at once (`save_rooms`, tmp then `os.replace`, `common.py:290-299`), so the files on disk are the state. Start time and exit are recorded.
4. `cog-stage-supervisor` keeps running. Its runs live in their own sessions. Their `worker-end` callbacks to :7872 fail while Python is down, and each run's `run.json` keeps its result. The importer reads those results (closed list, `job-results/`).
5. Apply the step 0 locks: `group:stage-keys` → kernel, then the `stage.env` pin and the usage timer.

### 5.4 Step 3: the snapshot

**Two artifacts.** Neither one is the rollback: the rollback is `STATE` itself, left in place.

- **A. The manifest of the stopped `STATE`:** `<snapshot>/STATE.sha256`. It is in `sha256sum` format, one line per file, with paths relative to `STATE`, about 1,719 lines. It is taken after the stop, so no settle check is needed. It proves `STATE` is untouched at rollback time, apart from the two recorded `stage.env` lines (`<snapshot>/post-stop-delta.json`). It is not a copy, and it holds no secret.
- **B. The export:** `<snapshot>/export/`, the importer's only input. It is a directory tree, not a single archive. Upload blobs are 666 MiB but no file is over 19 MB, so each file is streamed through `sha256` once and stored as `export/blobs/<sha256>`, hard-linked from `STATE` where the filesystem allows and copied otherwise. Rooms are `export/rooms/<rid>.json`, one per room. Side stores are `export/side/<file>.json`. A `manifest.json` gives per-room counts (history lines, cards, files, artifacts, agents, turns, last `rev`) and the hash of every export file. **Key values are redacted** to `{"sha256": …, "vault": "<item name>"}`, with the names of the vaulting pass (`stage/room-key/<room>`, `stage/member-key/<room>/<seat>`, `stage/home-key/<person>`, `stage/cw-binding/<room>/<ordinal>`). A `CW-` binding id becomes its HMAC under the vaulted binding-HMAC key, because a 16-bit id is cheap to brute-force from a plain sha256. The export holds no plaintext key. It stays on the node running the migration, 0700, until the re-mint question in step 7 is settled.

**Keys, end to end.** The 126 mirrored keys: `export/side/keys.json` lists `{surface, kind, actor, role, room, scope, sha256}` for each, as `keys_sync.snapshot()` builds it. The importer checks that each one is already live in the production store, on the same surface with the same metadata. It writes only if one is missing, and only through `Import` by hash, never mint. **So the effective keys after the import are exactly Python's:** an existing `/r/{key}`, `/k/{key}` or `/h/{key}` link resolves on the kernel (`ResolveHash`), and so does a connector key. Where a connector tool's output contains a room's link today, the kernel reads the raw value from the vault item named in the export at call time. Nothing else reads it.

### 5.5 Step 4: the kernel with no Stage rooms

The production kernel is already running. "Empty" means that its stage tool set serves no room until step 5 has finished. Two things are safe already: the guards of step 0 are active, and the key store already holds the 126 links. So an empty kernel does not leave a link dead, and no Python boot can revoke one. What is down from step 2 until U1 to U3 land is every browser screen. The listener on :7873 still answers keys (`stage_ui.keys: enforce`), but it has no upstream for the page, so it answers 502.

### 5.6 Step 5: the import, verification and the gate

**The closed list.** Every top-level entry of `STATE` (144 measured) and every `rooms.json` room field (43) has exactly one disposition. The importer fails on any entry or field the list does not name. So a file added later, or a new field, cannot be dropped silently. Dispositions:
- **IMPORT** means into a kernel store.
- **BY-HASH** means into the share-link store, by hash only.
- **VERIFY** means it is already in the kernel, so the importer only checks it.
- **CARRY** means it stays in the stopped `STATE`, which is kept as the archive until phase 5. It is not served.
- **SECRET** means it is not read by the importer. Its values live in the vault under the names above.

| `STATE` entry (count measured) | Disposition | Where it goes |
|---|---|---|
| `rooms.json` (1) | IMPORT, per field (below) | Room store, room by room |
| `uploads/` (1 dir, 955 files) | IMPORT | Blob store by sha256; each room's `files` records keep their ids and point at the hash |
| `artifacts/`, `canvases/`, `decks/`, `layouts/`, `surface/` (5 dirs) | IMPORT | Blob store, plus a per-room index (canvases by `home_room`) |
| `briefs/`, `job-results/` (2 dirs) | IMPORT | Blob store, indexed by run or card id (`read_work_brief`, `await_run`) |
| `said/`, `shots/` (2 dirs) | IMPORT | Blob store, per-room index |
| `oracles-versions/`, `oracles-pins.json` (2) | IMPORT | Blob store and the app's pin record |
| `approval_holds.json`, `approvals.jsonl` (2) | IMPORT | Holds with their original `expires` and state; the log as a ledger bucket |
| `mcp_events.json` (1; 1 subscription) | IMPORT | Events subscriptions, with the subscription's webhook secret by vault name |
| `connector-bindings.json` (1; 215) | IMPORT, still-valid only (§6) | Kernel binding table, keyed by HMAC |
| `guest-connectors.json` (1; 1 guest) | **BY-HASH** (Chaz 01:50Z, "Import by hash") | Share-link store, surface `stage/guest/<pid>`; allowlist and rate as data |
| `connector-enroll.json` (1; 2) | BY-HASH | Pending token by hash; the consumed one as a record |
| `devices.json` (1; 13 trusted, 2 single-use) | VERIFY (trusted, already mirrored); IMPORT (single-use records) | Share-link store; device records |
| `people.json` (1; 2 people) | IMPORT, home keys BY-HASH (VERIFY: already mirrored) | People records |
| `keys-sync.json` (1; 126 acks) | VERIFY | Cross-checked against the live store: zero diffs |
| `secret-reveals.json` (1) | IMPORT | Reveal records; the secret stays in its vault item |
| `kanban-cursors.json`, `repo-board-state.json`, `worker-wakes.json`, `kernel-session-classes.json` (4) | IMPORT | Their loop's kernel state |
| `settings.json`, `collab-dismissed.json`, `acp-commands.json`, `heartbeats.json`, `field-827c85.json` (5) | IMPORT | Settings, and opaque per-room or owner state |
| `front-door`, `front-door-published.json`, `front-door-repo/`, `url` (4) | IMPORT | Public-link base settings |
| `key`, `home-key`, `gateway-grant.env`, `token.html` (4) | SECRET | Vault (names in the vaulting record) |
| `stage.env`, `stage.env.*` (10) | SECRET (values); names IMPORT as config | Vault and kernel config |
| `pad-events.jsonl` (1; 103 MB) | CARRY until U2 (RFC Q3) | Screen events. Not a connector state. **Confirmed by Chaz, 02:42Z: "Keep in snapshot."** No connector tool reads this file today (verified: zero references in mcp_connector.py; the only reader, rooms.py's `_room_pad_events`, serves the archive-bundling path, not any live connector tool), so CARRY doesn't affect parity. |
| `avatar-packs/` (1) | CARRY until U1 | UI assets |
| `usage-state.json`, `usage-log.jsonl` (2) | CARRY | Usage poller (its unit is failed and disabled at step 2) |
| `pads-now.json`, `say.json`, `answer.json`, `oracles-pins.json.lock`, `index-lock-reported` (5) | CARRY | Process-runtime files |
| `room-exports/`, `recovery/`, `backups/`, `unit-backup-20261106/` (4) | CARRY | Earlier exports and backups |
| `rooms.json.*`, `rooms-wg4.json`, `people.json.bak-*`, `session-*-model_config.backup-*` (11) | CARRY | Old copies. Some hold plaintext keys, and Duet's ruling is to leave them as they are |
| `server.log`, `tunnel.log`, `cutover.log`, `watchdog.log`, `post-restart-verify.log`, `post-restart-verify.out` (6) | CARRY | Logs |
| `restart-kills.json.delivered.*` (22) | CARRY | Delivered death records |
| `pre-start.done.*`, `cutover-when-idle.sh`, `post-restart-verify.sh`, `greet.py`, `greet.sh`, `repro_turn.py`, `probe*.py` (20) | CARRY | Scripts |
| `*.png`, `viz.html`, `notes.txt`, `url.bak-20261014-quick-tunnel` (11) | CARRY | Loose files |
| `approvals-test.jsonl`, `deploy-digiel-rollback-branch` (2) | CARRY | Test and deploy leftovers |
| `audit/`, `scratch/`, `poc-loop/`, `jev-end/`, `open-loops-seen/`, `snap-follow-you/`, `skills-prefilter/`, `voice-lab/`, `claude-seat-cfg/` (9) | CARRY | Tool scratch |

The rows sum to 144. The list is checked by script against `ls -A` of the stopped `STATE`, and the import refuses to start if the two differ.

**`rooms.json` fields (43).** Each field gets one of three treatments:
- **BY-HASH:** `key` and `member_keys`.
- **IMPORT mapped:** `id` (the room alias), `title`, `owner`, `members`, `history` (each line keeps its `id`, `rev`, `ts`, `kind`, `by` and text; dedup key `(room, id)`; one id, `m-78d4f419`, occurs in two rooms, so the room is part of the key), `board`, `board_mid`, `files`, `artifacts`, `prefs`, `caps`, `views`, `views_v`, `feed`, `field`, `digest_mode`, `edit_mode`, `yolo_until`, `work_queue`, `acp_session`, `past_sessions`, `source_session`, `session_host`, `agents`, `agent`, `turns`, `kernel_seqs`, `thread_id`, `last_discord_mid`, `last_canvas`, `archived`, `archive_tombstone` and `updated`.
- **IMPORT opaque** (kept whole in the room's `python_legacy` record and not interpreted, so nothing is lost before a native meaning exists): `agents_dead`, `console_recent`, `ctx_last`, `bubble_used`, `bubble_note_turns`, `guest_noted`, `model_applied` and `rotation_seed`.

Each room's last `rev` is kept, so a caller's `r<N>` cursor still means the same lines (T-a). Archived rooms (36) are imported as archived.

**Idempotent and resumable.** Every unit has a source key:
- a room, by alias;
- a line, by `(room, id)`, recorded as `source.original_id` (ADR-050);
- a blob, by sha256;
- a link, by hash, where `Import` is already idempotent;
- a binding, by HMAC.

The importer appends one line per finished unit to `<snapshot>/import-journal.jsonl`, and one `room-done` line per room. **If the import is interrupted, it is re-run as is.** It skips what the journal and the stores already hold, and a room with no `room-done` line is completed rather than redone. Nothing is ever deleted to recover, and no partial state is visible to callers, because `group:stage-writes` is still `python`. A room store that refuses an entry stops the import for that room with the reason in the journal. The other rooms continue, and G2 fails until it is fixed.

**Approval holds.** They are imported with their original `expires`. The one `held` record stays answerable until then, by its class's rules (§9, Q-B). After that it expires to deny, as now.

**G2, import verification (all must pass before step 6):**
- Per-room counts and last `rev` equal `export/manifest.json`, and the export's counts equal those recomputed from the stopped `STATE`.
- Every blob hash is present.
- Every owner, member, home and device hash resolves on its surface (`POST /v1/stage/keys/resolve` takes raw tokens, so the check uses `ResolveHash` in-process, through a read-only admin check). The guest hash resolves to `stage/guest/vroku`.
- Zero closed-list misses.
- `identity-share-links` ledger events by type before and after the import: zero `revoked`, zero supersedes of an existing surface, and `issued` only for the guest surface and the pending enroll token (T-g).

**G3, Dot's gate: a real seat with Python unreachable.** First prove Python is unreachable: `curl` to `127.0.0.1:7872` gets connection refused, and no `stage.py` process exists. In the rehearsal, Python is simply never pointed at the rehearsal kernel. Then, through the second hostname, real seats complete `initialize` → `tools/list` → `attach_room` (or resume) → `stage_sync` → `post_message` → a front-turn reply from Cog. The seats are Duet over OAuth, a claude-web key-door seat and Rook on the guest door. Run it in phase 2 against the rehearsal kernel, and again in phase 3 against production, before the door flips.

**Acceptance tests (rehearsal in phase 2; T-a, T-c and T-d again after the flip):**

| Test | What it proves |
|---|---|
| T-a | A seat that held a `CW-` binding and an `r<N>` cursor before the stop calls `stage_sync` with both, **without `attach_room`**. It gets exactly the lines after `N`: no error, no duplicates, no gap. |
| T-b | An expired binding is **refused** with the frozen "unknown binding …; call attach_room first", and the refusal is logged. It is neither accepted nor silently absent from the check. |
| T-c | A new seat with no binding attaches, posts, and gets a real front-turn reply (A4). |
| T-d | Rook's guest connector resumes on the same bearer key **without re-pairing**. Its 4 allowlisted rooms answer, any other room answers as nonexistent, and the guest tool allowlist holds. |
| T-e | A wrong guest key, and a guest key revoked in the rehearsal kernel only, are **refused** with the same 403 body as an unknown key. |
| T-f | A sample of owner, member and home links, and a device cookie, resolve on the kernel. The diff of export hashes against the kernel list is 0. |
| T-g | No key is re-minted, revoked or rotated by the import (ledger counts as in G2). |
| T-h | A scratch Python (`STAGE_STATE` = a rehearsal copy, never `stage.env`), started **with the mirror on** against the rehearsal kernel while `group:stage-keys` is kernel, gets 409 on every import, mint and revoke. The rehearsal store is unchanged. Production is never involved: its kernel URL is the rehearsal port. |
| T-i | A `relay-ok` hold is answered through `post_message` as `approve ap-…`. A `confirm` hold refuses the relay and expires to deny. |

### 5.7 Step 6: flip and admit writes, then the rollback decision

**Flip.** This happens only after G2 and G3 pass on production. Set `group:stage-writes` to kernel. Make `/mcp`, `/mcp-connector/{key}` and `/mcp-connector/guest/mcp` kernel-owned on `stage.myrgic.com`, through the listener's owned prefixes. Run T-a, T-c and T-d on the public hostname. The seat blackout lasts from the stop to here. Every MCP session ends at the stop and callers re-initialize, as after any Python restart today. Python's enroll sessions are memory-only (`connector_enroll.py:136-139`), so a caller on a consumed enroll token re-enrolls, again as after any restart today.

**Rollback, decided:**

- **Before writes are admitted (any time up to the flip): full rollback.** `STATE` is untouched, and its manifest proves it. Set `group:stage-writes` and `group:stage-keys` back to `python`, restore the two `stage.env` lines from `post-stop-delta.json`, re-enable the timers and start Python with `restart-stage.sh`. It is the same process on the same state. The kernel's imported rooms are left inert in its ledger, because no door routes to them. A second attempt re-runs the importer, which skips what is already there. Python's mirror finds the kernel store identical to its ack file, because the import added only the guest and enroll surfaces, which its ack file does not name and `_adopt` leaves alone. So the boot revokes nothing. T-h's setup is rehearsed for this boot too: in rehearsal, a Python boot with the mirror on, against the rehearsal store after an import, makes zero revokes.
- **After writes are admitted: no reverse export.** Going back means restarting Python on the pre-cutover `STATE`, as above, **and accepting that kernel-side writes since the flip are lost to Python**. They are still in the kernel ledger, and a report lists them (every room entry, board op and key event after the `stage-writes` flip mark), so a person can re-post what matters. Before Python boots, two more steps: the mirror stays pinned off, and a `GET /local/keys` diff is read. The mirror goes back on only if that diff shows no kernel-side key change since the flip. Otherwise the mirror would re-import links the kernel revoked since the flip.
- **Why no reverse export:** it would be a second importer, running the other way, written against frozen Python's file formats, and used for an event the rehearsal gates exist to make rare. Downtime is accepted, and Chaz's condition is the connector working afterwards, not a reversible kernel.
- **The horizon:** the post-write rollback is available for 24 hours after the flip, by Chaz's call. After that, problems are fixed forward. This is a default under the 00:45Z rule (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333387`), and Chaz can change it.

### 5.8 Step 7: re-minting room keys (after the cutover, separate from the import)

Commit `580f122` added this step from Chaz's 01:07Z words: *"These are all our own keys, they are irrelevant if we're about to move everything over, and we can always re-mint afterwards too"*. Its trigger was room keys typed into message text in 12 live rooms. Draft 5 keeps the finding and narrows the step, for two reasons. Re-minting every room key would break every existing link and connector key, which is the regression the 00:40Z condition rules out. And Chaz's 01:50Z ruling on guest keys, and Duet's relay of it, say no keys are re-minted, revoked or rotated *as part of* the import. So:

- **The import never re-mints** (T-g).
- **The re-mint is a separate operation after the cutover, decided by Chaz (02:31Z: "Re-mint after the cutover").** Its scope is **the room keys that appear in message text** (the 12 rooms), not every key. Those rooms' holders get new links once the import is verified. §9 Q-E records the decision.
- Until it is done or declined, the export and any rehearsal copy stay private on the node running the migration (0700, not synced, pushed or copied to another node), as `580f122` says.

### 5.9 The live flip of drafts 1 to 4 (superseded)

Drafts 1 to 4 designed a zero-downtime flip: the fences F1 to F3, the park through `close_room`, the settle check, two-source import from the archive envelope, the abort and rollback split, `CW-` expiry across a flip and the 8 MiB envelope cap. None of it is needed when Python is stopped first. The text is in `a14248d`'s §5.1, and review 4's findings against it are dispositioned in §11. It is no longer part of the design.

## 6. Connector bindings and connector keys after the cutover

**Draft 5 changes the default.** Drafts 2 to 4 left `CW-` bindings in Python and made callers re-attach for a `KB-` binding, with a fixed 24-hour expiry and no refresh. **That text is withdrawn.** It made every existing seat re-attach within a day, which is the regression Chaz's condition rules out. Duet ruled at 01:50Z, siding with Dot (`m-a4a228b1`, `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2334370`): *import still-valid bindings and cursors as-is, with their original scopes and expiry.* Chaz can overturn it. This design follows it:

- **Import (§5.6).** Every `CW-` binding whose `ts` is within `BINDING_TTL_S` (24 hours) at the stop is imported into the kernel's binding table with all its fields: `room_id`, `ts`, `client`, `session`, `board_hash` and `guest` where present. It is keyed by the binding id, and the export carries an HMAC of it (§5.4). A binding already expired at the stop is not imported, and it answers as unknown (T-b). 211 of 215 were within 24 hours when measured.
- **Lifecycle: the same rule as Python's, not a new one.** The kernel resolves a `CW-` id with Python's own rule: unknown if missing, or if idle for more than 24 hours since its last use, with the expiry sliding on every use (`_live_binding`, `mcp_connector.py:633-641`). The stopped time counts toward idleness, as it would on a Python restart. So the binding of a seat that keeps using it never lapses, and the binding of an idle seat lapses exactly when it would have on Python. The seat check is also Python's. On the OAuth door the kernel checks the recorded `client` against the caller's `client_id`, and an entry without one is refused, fail closed (2 entries measured). A `guest` binding resolves only for that guest. The key door and enroll door keep the exception drafts 3 and 4 designed: their bindings record `client: null`, and they are honoured only on those doors.
- **Cursors.** The `stage_sync` cursor is held by the caller as `r<N>`. It keeps its meaning because each room's `rev` is imported unchanged (§5.6), and T-a tests it. The per-binding `board_hash` comes over with the binding, so the first sync after the cutover does not resend an unchanged board.
- **New bindings.** A native `attach_room` mints `KB-` bindings: 128 random bits, bound to `(seat, client_id)` per Decision 5 of ADR `identity-notary-and-connector-projection`, which is still a draft. If the ADR changes, this follows it. The key-door and enroll-door forms are the ones draft 3 designed. `CW-` ids are never minted again.
- **The end of `CW-`.** The namespace closes in phase 5, once no imported `CW-` binding is live: each lapses after 24 idle hours, by the rule above. A seat that uses one daily keeps it until phase 5, and then re-attaches once. **Draft 5 does not decide whether phase 5 forces that re-attach or upgrades a live `CW-` binding to a `KB-` binding in place.** §9 Q-D asks, and the default is to upgrade in place, which costs the seat nothing.

**Connector keys.** These are the credentials of the three doors.
- **OAuth seats** need nothing new. Their tokens come from the kernel's own authorization server already (planning report `m-0447fbc1`). The CIMD documents move to the kernel in phase 1 (§4.2).
- **Key door (`/mcp-connector/{key}`).** A claude-web home or member key resolves through the share-link store, which already holds it (§5.0).
- **Guest door (`/mcp-connector/guest/mcp`).** Chaz, 01:50Z, relayed by Cog on Duet (`m-50d28d10`): **"Import by hash."** The guest key hash in `guest-connectors.json` is imported into the share-link store by hash, on surface `stage/guest/<pid>`. Its allowlist (4 rooms), `rate_max`, `agent` (Rook) and the `gk_` prefix rule come over as data. Rook's connector keeps working with nothing for Vroku or Rook to redo (T-d), and a wrong or revoked key is refused (T-e).
  - **One kernel change this needs:** a third link kind, `connector`, beside `share` and `device` (`ShareLinkImport.validate`, `serve_share_links.go:135-140`). Today a guest key "opens no web page" (`guest_connector.py` header). The listener admits only `share` keys on `/r/`, `/k/` and `/h/` (`serve_stage_ui_keys.go:143`, `:276`). So a `connector` key resolves on its own door and nowhere else, and T-e also checks that the guest key gets the unknown-key 404 on `/r/{key}/`. The pending enroll token is imported the same way.
- **No key is re-minted, revoked or rotated by the import.** This is strictly a copy of existing key material, by hash (T-g). Re-minting room keys after the cutover is decided (§5.8, §9 Q-E): exactly the 12 message-text rooms, post-cutover.

**Rollback.** Before writes are admitted, Python keeps its own file, so nothing is lost. After writes are admitted, `KB-` bindings minted on the kernel do not exist on Python. Their callers re-attach after a rollback (§5.7).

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
  - **Phase 1, native `stage_sync`:** it first replays identically to the frozen tool, which keeps the rev-based cursor of `_digest_history` (`mcp_connector.py:773-794`: changes since a rev, so an edited line resurfaces). Only after that replay passes does it add the ruling's `room_delta` and ack cursor, as additive fields. The cursor stays caller-held (`r<N>`), and each room's `rev` is imported unchanged, so imported cursors keep their meaning (§5.6, §6).
  - **A6, the Events family (phase 1):** the ruling says proactive wake is a *detected* capability, not to be claimed until it is seen working. `subscribe_events` must keep the four event classes the ruling names distinct.
- **ADR `identity-notary-and-connector-projection`** (cog workspace `architecture/adrs/`, draft). Decision 5 governs the `KB-` store (§6). Decision 3's wire attribution applies to the native doors unchanged: each write is recorded as the resolved principal.
- **Rulings `adr-by-slug`** (ADRs and RFCs are named by slug, not number) and **`coordinate-cutover`** (phase 2's gate).

Was the two-track principle itself already written down? Not as a definition of done anywhere I searched. I searched this RFC, the cogos ADRs (`docs/adrs/`), the cog workspace ADRs and RFCs (`architecture/`), the standing rulings, the insights and `cog memory search`. The closest precedents:

| Where | What it says | Why it is not this principle |
|---|---|---|
| ADR `identity-notary-and-connector-projection`, Context, last paragraph | "Chaz's steer (2026-11-28): the Stage connector protocol is the universal interface for the Stage, and everything is to be wired through it." | Same direction, but the ADR uses it only to put identity at the connector first. It sets no parity rule or definition of done. |
| Chaz, 2026-11-29 ("design north star", in Cog's user profile): "any interface for everything" | Every surface is a complete window onto the same Cog. | A product principle. It sets no migration gate. |
| Cog workspace `.cog/mem/semantic/projects/stage-v2-phase-zero-charter.cog.md` (2026-12-03), and its report `.cog/mem/working/2026-12-03-connector-first-class-phase-zero.md` §5 | The "connector as first-class" campaign. | It recommended keeping the connector inside stage-python as a package, marked "recommendation only, not adopted". Chaz's words in §1 supersede it, **pending a standing-ruling entry taken from his own words** (owner and pointers in §12). |
| This RFC §2 and §9: "One connector. Stage tools and UI tools share the kernel's one `/mcp`." | One endpoint. | One endpoint is not the same as parity. Nothing in the RFC says the UI may not keep paths the connector lacks. |

## 9. Open questions

Under Chaz's 00:45Z rule (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333387`), each question with an obvious default carries one, and **the default is in effect** until Chaz answers otherwise. Questions about secrets, access or credentials, and deletions have no default, and they block what they name.

**For Chaz (each answerable in one line):**

- **Q-A. Browser UI during the gap.** From the stop until U1 to U3 land, pad pages, Home and every `/r/{key}` screen are down. Only the connector works. Is "a connector afterward that works without regression" met if the browser UI regresses for that period? **Default in effect: yes.** The UI is a temporary, announced regression, and the connector is the bar. If not, phase 3 waits for U2 and U3b, and the downtime gets longer by the whole of Track 2.
- **Q-B. Approvals with no paired screen.** Of the 35 holds on file, 15 are `relay-ok` (answerable on the connector today, as `approve ap-…`) and 20 are `confirm` or `never` (paired screen only). Until U3a lands, should a `confirm` or `never` request in a kernel room expire to deny after its hold time, as it does now when nobody answers? **Default in effect: yes.** `relay-ok` keeps working through the connector (T-i), and the other two classes fail safe to deny. A visible line says so in the room. Pulling U3a ahead of the cutover is the alternative.

**Decided since draft 4, recorded here:**

- **A2. Forward or native only: closed, native only** (§4.1). Under the adopted order no room is Python-owned when the door flips, so nothing is forwarded.
- **Sequencing:** adopted by Duet at 01:50Z (§4).
- **`CW-` bindings:** import still-valid ones as-is (Duet, siding with Dot, 01:50Z; §6).
- **Guest-connector keys:** import by hash (Chaz, 01:50Z; §6).
- **Q-E. Re-mint the room keys that appear in message text: decided.** Chaz, 02:31Z, his words: "Re-mint after the cutover." Scope: exactly the 12 rooms where a key value was typed into message text (§5.8), re-minted as a post-cutover step once the import is verified on the kernel. This covers only those 12 rooms; any other key change still goes to him, and nothing is re-minted before the cutover.
- **A7. What the freeze covers: code, not operations.** Default in effect. Stopping Python, editing `stage.env` and disabling its timers are operations, and that is how the stop and the mirror lock work (§5.1, §5.3). A loopback unarchive route is no longer needed.
- **A8. The Discord mirror.** A stop posts nothing. Draft 3's false "Room closed" line came from the park, which is gone. The mirror simply stops for every room until the Discord plugin lands (phase 5). **Default in effect: accept that gap and announce it with the stop.** The alternative is to pull the plugin's sender half ahead of phase 3.

**Still open, with defaults in effect:**

- **A1. Does stage-ui feed the kernel's UI server, or stay a separate client of the kernel API?** No default needed yet. It shapes U1 to U3, not their order, and no Track 1 work waits on it.
- **A4. Who runs a kernel room's front turn?** **Default in effect: the kernel, on managed sessions**, the path 86 of the 102 open rooms already use (`session_host: kernel`). The room's `acp_session` and `past_sessions` are imported as-is. They point into the Hermes `state.db`, which is outside `STATE`, owned by Hermes and not moved. It blocks phase 3 (T-c). After #780 it is the next build, as Duet asked.
- **A5. Conversations: which store is the truth?** **Default in effect: Hermes `state.db`**, which is what `list_sessions` reads now (`stage.py:888`). The frozen-shape replay (G1) requires it. It blocks the native `list_conversations` and `read_conversation`.
- **A6. `subscribe_events` as a tool, the existing `events/*` methods, or both?** **Default in effect: both.** The methods are part of the frozen contract (gap list T1 #51). The one subscription on file is imported (§5.6).
- **Q-D. Phase 5, live `CW-` bindings.** Force one re-attach, or upgrade each live binding to a `KB-` binding in place? **Default in effect: upgrade in place.**

How the RFC's own §13 questions fall now:
- Q1 to Q3 (pad hub, presence, pad events) affect only U2. Pad events are CARRY until then.
- Q4 (session lifecycle) goes with A4.
- Q5 (needs-you source) blocks widening `list_pending`.
- Q6 (Discord) is phase 5 (A8).
- Q7 (second hostname) blocks phase 1.
- Q8's caching rule is moot.
- Q9 is answered by the code (`mcp_tool_sets.go`).
- Q10 is overtaken by the freeze at `611027f`.

**Numbering caveat.** The relayed target map numbers its own open questions 1 to 8, and says its question 7 ("the orphaned Python parity builds") is answered by "Fold it in". In this RFC's §13, question 7 is the second-hostname question. The two lists are different and should not be merged.

**Other connections, flagged and not resolved:**

- **Declarations family and slice 0.1.** The target map's Declarations family would make node declarations first-class kernel MCP tools. Where slice 0.1 lives is b-873cc4's call.
- **Prior parity builds.** Following "Fold it in", their findings become proposed constraints on the kernel versions (gap list, "Inherited constraints"). None of their code is merged into frozen stage-python.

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

- **Draft 4 (`a14248d`) and `580f122` were not reviewed as a design.** Draft 4 only stopped the live flip and sketched its replacement.

- **Draft 5 (this draft).** What changed, against draft 4's sketch and the steers received while writing:

| Item | Disposition in draft 5 |
|---|---|
| Sketch step 1, parity first | §5.2: G1 replay against production `/mcp` from the second hostname; a rehearsal kernel on a scratch workspace, loaded by the real importer from a live copy; the measured blackout. |
| Sketch step 2, stop | §5.3: disable the watchdog first, `SIGTERM` the :7872 listener rather than `restart-stage.sh` (which restarts); `stop-record.json` from `/local/dev/status` `alive`; Chaz's go at execution time. |
| Sketch step 3, snapshot | §5.4: two artifacts, a post-stop manifest of `STATE` (the rollback is `STATE` itself) and a redacted export tree with blobs by sha256; no single-file archive is needed (666 MiB, largest file 19 MB, `PUT /v1/blocks` streams). |
| Sketch step 3, keys "end to end" | §5.0 and §5.4: measured that the kernel store already holds all 126 keys by hash (`/local/keys` diffs 0), so the import verifies them and writes only the guest key and the pending enroll token. Raw values stay in the vault under the vaulting pass's names. |
| Sketch step 4, empty kernel | §5.5: "empty" means no Stage room served; the key store is not empty, and the guards are active first. |
| Sketch step 5, closed list | §5.6: an enumerated table over all 144 `STATE` entries and all 43 room fields, checked by script; resumable by journal and source keys; G2. |
| Sketch step 6, rollback | §5.7, decided: full rollback until writes are admitted; after that, restart Python on the stopped `STATE` and accept that kernel-side writes are lost to Python, with a report; a 24-hour horizon by default. No reverse export. |
| Mirror hazard, mechanism | §5.1: `group:stage-keys` makes the kernel refuse the mirror's import, mint and revoke routes (409); `group:stage-writes` fences writes until verification; `STAGE_KEYS_SYNC=0` and `STAGE_KEYS_MINT=0` pinned in `stage.env`, and the watchdog and usage timers disabled; test T-h. |
| Steer: sequencing adopted (Duet, 01:50Z) | §4. |
| Steer: Dot's gate | §5.6 G3: a real seat (OAuth, key door, guest door) through the second hostname with Python proven unreachable, in rehearsal and again in production before the flip. |
| Steer: `CW-` bindings as-is (Duet, siding with Dot) | §6: imported with all their fields, keyed by HMAC; Python's own 24-hour sliding rule, not a fixed expiry. The draft 2 to 4 text ("fixed 24 hours from the flip, no sliding refresh") is withdrawn as wrong. Tests T-a, T-b and T-c. "Import before admitting writes" is `group:stage-writes`. |
| Steer: guest keys by hash (Chaz, 01:50Z) | §5.6 closed list, §6: a `connector` link kind, surface `stage/guest/<pid>`; tests T-d and T-e; T-g proves that nothing is re-minted, revoked or rotated. |
| `580f122`, step 7 "re-mint every room key" | §5.8: narrowed and decided. It conflicts with the 00:40Z no-regression condition and with the 01:50Z "no keys re-minted" constraint. The re-mint is a separate, post-cutover credential change, scoped to the 12 rooms with keys in message text (Chaz, 02:31Z: "Re-mint after the cutover"). |
| A2 | Closed: native only (§4.1). |
| A7, A8 | Defaults in effect (§9). |
| 00:40Z pointer | Found: room line `m-411a7fd1`, front-thread copy `#m2333269` (§1, §5). It is still a relay, so the rulings entry remains open (§12). |


## 12. Open loops this amendment does not close

- **Standing-ruling entry for the charter supersession (§8).** Owner: Cog, through the front thread of Stage room 65e38d, the next time the cog workspace is touched for this migration. Close condition: an entry in `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md` taken from Chaz's own words. A Duet relay may be recorded as `Quote check: attested-by-duet`, as the `automatic-connector-lifecycle` entry was. Sources: 19:20Z `conv:hermes-cog/b0fd9ce4-5286-4e5a-905d-d3b20e7b04b7#m2308030`, 19:35Z `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2310608`, and the 19:49Z and 19:51Z relays `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064` and `#m2321072`. This cogos PR does not edit the rulings file.
- **Ruling entries for 00:40Z (downtime allowed; the bar is the connector without regression), 00:45Z (defaults rule) and 01:50Z (guest keys import by hash).** Owner: the front thread of Stage room 65e38d. Close condition: entries in `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md` with `Quote check: attested-by-duet`, using the pointers in §1. This PR does not edit the rulings file.
- **Q-E, re-minting room keys in message text (§5.8): decided.** Chaz, 02:31Z: "Re-mint after the cutover." Scoped to exactly the 12 rooms; a post-cutover step once the import is verified. Until then, the export and rehearsal copies stay on the node running the migration.
- **Kernel work this design names, not built here:** the two ownership-group guards (§5.1), the `connector` link kind (§6), the importer and its journal (§5.6), the replay harness (§5.2), the front turn (A4), the CIMD documents. Owner: Track 1 build threads, after #780. Close condition: each lands with the gate this design gives it.
