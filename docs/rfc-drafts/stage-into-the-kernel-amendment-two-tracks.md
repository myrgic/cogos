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
author: "Cog work thread b-497715 (Opus), 2026-12-12; draft 2 by work thread b-fa1630 (Opus), 2026-12-12; draft 3 by work thread b-eb37d6 (Opus), 2026-12-12; draft 4 by work thread b-010b1f (Opus), 2026-12-13; draft 5 by work thread b-22eaad (Opus), 2026-12-13; draft 6 by work thread b-68e686 (Opus), 2026-12-13; draft 7 by work thread b-3d3f97 (Opus), 2026-12-13"
---

# Amendment 1: connector first, UI as its own later track

> **Draft 7. Do not merge.** Draft 7 answers review 6 (REQUEST_CHANGES, §11). G3-P now has a mechanism: the read path on imported rooms through a room map written after G2, plus the full write sequence in one fence-exempt, kernel-native canary room (§5.6). A retry after a rollback now also covers the global stores: units are tagged with the attempt id, retired by the rollback, and refused if stale (§5.6). The runbook keeps Python live through G1 and the rehearsal and stops it only right before the snapshot (§5.10). The leak scan now covers blobs, side stores and images as well as text (§5.4, §5.8). It found a leaked key outside the earlier list, the owner key of room `b1bae9`, and a second home key. Chaz's 03:26Z "Add the home key" is recorded, and then his answer "Re-mint all exposed": the re-mint scope is every key **this migration's** recount finds exposed, these two included. It is not a standing grant for later finds after this migration (§5.8, §9 Q-E). The downtime figure is now one defined window, from the stop (B2) through the public probes after the flip (B11), budgeted per phase, with a roll-back-on-overrun decision point (§5.10). The second hostname has an exact proposal (§5.11). The upstream counter for G3-P partly exists already; the missing half is queued as the next build (§12).
>
> **Draft 6.** Draft 6 fixes review 5's three MUST-FIX findings (the expired enroll token is no longer imported as a link, a retry after a rollback can no longer skip changed data, and G3 is split into a partial rehearsal check and the real phase 3 gate) and folds in eight of its SHOULD findings (§11, review 5 table). Draft 5's summary follows.
>
> **Draft 5.** It rewrites the migration mechanism around Chaz's 00:40Z decision (Python Stage downtime is allowed): §4 phase order, §5 the snapshot cutover, §6 bindings and connector keys, §9 questions. It also folds in the rulings that landed by 01:50Z: Duet adopted the sequencing, imports still-valid `CW-` bindings as-is (siding with Dot) and added Dot's gate; Chaz said "Import by hash" for guest keys. The live flip of drafts 1 to 4 is gone (§5.9). Draft 5 goes to a fresh review by a different model, then to Dot.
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

> 02:31Z, on Q-E (re-minting the room keys typed into message text): "Re-mint after the cutover"
> (Relayed by Cog on Duet into room 65e38d as line `m-ac82d224`, 02:32:02Z; front-thread copy `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2338514`. His words carry no scope. The scope is the one the question proposed, so the record is "Chaz said yes to the proposed scope", attested by Duet, not a scope in his own words. §5.8 corrects what that scope measures.)

> 03:05Z, on the corrected list: "Use the corrected 9"
> (Relayed by Cog on Duet into room 65e38d as line `m-f8e5435b`.)

> 03:26Z, on the home key found in message text: "Add the home key"
> (Relayed by Cog on Duet into room 65e38d as line `m-4b4bcfe8`, 03:26:46Z, which names the key as "the home key (STATE/home-key)" and the scope as 10 keys. Front-thread copy: the turn `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2346803` carries the relay. It answers the question as it was put to him, which named one home key; §9 Q-E records what it does and does not cover.)

> After 03:26Z, on the exposed-keys question: "Re-mint all exposed"
> (Relayed by Cog on Duet into room 65e38d as line `m-77f9e2dd`, 04:14:04Z: "Re-mint scope after the cutover: every key the post-cutover recount finds exposed." Duet later clarified that it covers this migration's recount and re-mint only, not later finds after the migration.)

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
| §8, table row "Share keys and people": "import the bindings", writer "Kernel" | Keys: already in the kernel store by hash, verified, plus the guest key by hash (§5.0, §6). Enroll tokens are not links on the kernel (§6). Bindings: still-valid `CW-` bindings are imported as-is, with Python's own lifecycle (§6). |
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
| 1. Shadow connector, native | 1 | On the second hostname (RFC Q7; proposed as `stage-next.myrgic.com` in §5.11, needs Chaz's yes), against the production kernel: per-caller scoping (a listener route that calls `WithMCPToolSet` with the set chosen from the *resolved principal*; no caller does this at `645b7e8`); the multi-host guard; **native** stage tools, family by family in the order the old phase 3 gave (memory and node, inference, boards, work as runs, then the Gap and New families with their inherited constraints); the 8 resources, the `stage_status` prompt and the `events/*` methods (A6); the three doors `/mcp`, `/mcp-connector/{key}` and `/mcp-connector/guest/mcp` (§6); **the front turn** (A4); **the OAuth CIMD documents and consent callback** (`/oauth/clients/{dsh,cog-duet,cog-codex}`, `/local/oauth-consent`, gap list T2.1 #67, #116 to #118). Python serves these today, and new or renewed authorizations fail without them once Python is down. **Write fence:** every kernel stage-tool write is refused unless the ownership subject `group:stage-writes` is `kernel` (§5 step 0). That subject stays `python` through phase 1, so the shadow serves reads only. | 1, 3 | **G1, replay parity:** every tool, resource and the prompt is replayed field by field against Python's production `/mcp`, with the frozen result shapes (gap list, inherited constraint 4). Listed as each kind of caller, the catalog shows no operator tool. A token held by a real seat introspects (token continuity, RFC §9). |
| 2. Rehearsal | 1 | A **rehearsal kernel**: a scratch workspace on a spare port, never the production kernel or its ledger. It is loaded by the real importer from a copy of `STATE` taken while Python runs (§5, step 1). The full acceptance set runs against it. | new | **G2** (import verification), **G3-R** (the partial rehearsal check: a network namespace that cannot reach :7872, a reject counter of 0, seats minted by the rehearsal kernel) and tests **T-a to T-k** (§5.6), all against the rehearsal kernel. The measured import and snapshot times are lower bounds that feed the downtime budget (§5.10). |
| 3. Cutover window | 1 | §5 steps 2 to 6: stop Python, snapshot, import into the production kernel, verify, run **G3-P**, Dot's gate and the only non-vacuous G3, on the production kernel through the second hostname with Python stopped and real seats (the read path on imported rooms, and the full write sequence in the fence-exempt canary room, §5.6), then flip `/mcp`, `/mcp-connector/{key}` and the guest door to kernel-owned, and admit writes. **Needs Chaz's go at execution time** (standing ruling `coordinate-cutover`). | 2 and 4 (flip), merged | G2 and G3-P on production. Then T-a, T-c and T-d again on the public hostname after the flip. |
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

So Python Stage downtime is allowed, and **"without regression" is measured on the connector**: every seat's connector keeps working after the cutover with nothing for the seat to redo. One exception is stated rather than hidden: a binding that goes past 24 idle hours during the downtime window lapses, as on any Python restart, and its seat calls `attach_room` once (§9 Q-F). The browser UI is a separate question (§9, Q-A).

The order is in §4. This section designs each step. A step that changes the live node runs only in phase 3, inside a window Chaz has said go to. Everything before that is build and rehearsal.

### 5.0 Facts this design rests on (measured 2026-12-13, about 01:15Z to 01:55Z)

- **`STATE`** is `/home/cog/.hermes/profiles/cog/lanes/runs/stage` (the live process's `STAGE_STATE`): 1.2 GB, 144 top-level entries and 1,719 files. Inside it, `uploads/` is 666 MiB in 955 files across 65 directories (54 named by room id), and the largest single file is 19 MB. `rooms.json` holds 138 rooms (102 open), 32,481 history lines and 3,226 board cards. Every room record has the same 43 top-level fields, except `kernel_seqs`, which 115 rooms have.
- **The kernel share-link store already holds every Python key, by hash.** Python's mirror (`keys_sync.py`, `STAGE_KEYS_SYNC=1` in the live process, pid 918528 when measured) has kept it in step. `GET /local/keys` answers `stage 126, kernel 126, diffs 0`: 102 room-owner links, 8 member links, 3 home links and 13 devices. The store is ledger-backed (`.cog/ledger/identity-share-links/events.jsonl`, 449 events) and rebuilt at boot (`RebuildShareLinkStoreFromLedger`, `serve.go:300`). `Import` is idempotent for a hash already live on the same surface (`serve_share_links.go:201-215`). **So for these 126 keys, "import by hash" is a verify step: nothing is written.**
- **What the mirror does not cover**, all hash-only on Python's side: the guest key (`guest-connectors.json`: 1 record, `vroku`, agent Rook, 4 allowlisted rooms, `key_hash`), the enroll tokens (`connector-enroll.json`: 2 records, 1 `pending` and 1 `consumed`) and the devices file's spent single-use records. **Neither enroll token is live.** A pending token stops resolving `ENROLL_TTL_S` = 3600 s after its `ts` (`connector_enroll.py:40`, `_expired` at `:94-95`, fail closed when `ts` is missing). The pending record `f3a0831c` has `ts` 1794180895 (2026-11-08T23:34Z), so Python has refused it since 2026-11-09T00:34Z. The consumed one never resolves again by design (`claim`, `:106-108`).
- **The mirror's danger is real and has happened.** `_adopt` (`keys_sync.py:409-430`) revokes every kernel link that its ack file vouches for and that its state no longer holds. Its own comment records that on 2026-10-16 a throwaway Stage with empty state revoked 43 live links. The boot gate is opt-in: `keys_sync.start()` (`:507-513`) returns without mirroring unless `STAGE_KEYS_SYNC` is exactly `1`. (Draft 5 said the mirror defaults to on when the variable is unset. That is wrong: the `"1"` default at `:147` is inside `Mirror.start`, which is reached only after that gate.) So the hazard needs an explicit `=1`, which `stage.env` line 2 supplies, and so does the `EnvironmentFile` of the watchdog and usage units. `restart-stage.sh`'s preflight boot (`:60`) is safe because its `STATE` is an empty temp directory with no ack file.
- **Bindings.** `connector-bindings.json` holds 215 `CW-` bindings (211 used within 24 hours), across 23 rooms. Each records `room_id`, `ts` and mostly `client`, `session` and `board_hash`. None is a guest binding. The TTL is 24 hours and slides on use (`_live_binding`, `mcp_connector.py:633-641`). The `stage_sync` cursor is held by the caller: it is `r<N>`, a room revision (`_cursor_rev`, `:675-684`). 25,004 of the history lines carry a `rev`.
- **Approval holds.** `approval_holds.json` held 35 records at the draft 5 measurement: 1 `held`, 22 expired, 10 consumed and 2 superseded (36 with 2 `held` at review 5, so the counts are volatile). By class, 15 are `relay-ok`, 17 `confirm` and 3 `never`. A `relay-ok` hold can be answered on the connector today: `approve ap-…` sent through `post_message` (`mcp_connector.py:1466-1477`, `approval_hold.relay_answer`). `confirm` and `never` holds need a paired screen.
- **Ownership groups.** The ownership record accepts `group:<name>` subjects (`stage_ownership.go:95-108`), and `KernelMayWrite` fails closed (`:363-373`). Two groups are used below: `group:stage-keys` and `group:stage-writes`.
- **Blobs stream.** `PUT /v1/blocks/{hash}` hashes as it streams into the store and renames only on a match (`serve_blocks.go:193-199`), so upload size does not need a special path.
- **Disk.** `/` has 647 GB free.

### 5.1 Step 0: two kernel guards, built in phase 1 (the mirror hazard, designed out)

The hazard: one Python boot with the mirror on, against a state that no longer matches the kernel's, revokes live links. Frozen Python cannot gain a boot-time check. So the guards sit where code can still change, plus two operational locks:

1. **`group:stage-keys` (kernel-enforced, authoritative).** When this subject is `kernel`, the three mutating HTTP routes `POST /v1/stage/keys/import`, `/mint` and `/{id}/revoke` refuse every caller with 409 `kernel_owns_keys`, and they write nothing. The kernel's own importer and its native stage tools call the store in-process and are not affected. This holds even against someone starting `stage.py` by hand with the mirror on: the mirror's revokes fail, and the mirror only logs and retries (`keys_sync.py:368-381`). That holds for reconcile, import and revoke. It does not hold for mint: with `STAGE_KEYS_MINT=1`, `issue()` raises `KeyMintRefused` with no local fallback (`:482-499`), which fails room creation and key rotation. That is why item 3 pins `STAGE_KEYS_MINT=0` as well. `list` and `resolve` stay open, so `/local/keys` still works as a read-only check.
2. **`group:stage-writes` (kernel-enforced).** Every kernel stage-tool write, and every write through the doors, is refused with 503 `import_in_progress` unless this subject is `kernel`. It is `python` through phases 1 and 2, so the shadow is read-only. It becomes `kernel` only at step 6, after verification. This is "import before admitting writes". **Two narrow rules, both needed by G3-P (§5.6):** (a) a write to a room whose own subject `room:<rid>` is `kernel` is admitted while the group is `python`. Phase 3 sets that for exactly one room, the G3 canary, which is kernel-native, never imported and has no Python id. `KernelMayWrite` already takes `room:<id>` subjects (`stage_ownership.go:99-108`), so the rule is "group or room". (b) While the group is `python`, a binding `Touch` on any other room is served as a `Resolve`, and the binding's `board_hash` is not updated (Python's `stage_sync` sets it, `mcp_connector.py:1254`). So a pre-flip read never moves an imported binding's expiry or digest. The cost is that a pre-flip sync may resend an unchanged board once after the flip.
3. **Python pinned off (operational, under the A7 default: the freeze covers code, not configuration).** Right after the stop (step 2), `STATE/stage.env` gets `STAGE_KEYS_SYNC=0` and `STAGE_KEYS_MINT=0`. The existing line 2, `STAGE_KEYS_SYNC=1`, is edited in place rather than appended to, because `restart-stage.sh` sources the file with `set -a; . stage.env` and the last assignment wins. The step's check is `env -i bash -c 'set -a; . ./stage.env; echo "$STAGE_KEYS_SYNC $STAGE_KEYS_MINT"'` printing `0 0`, run under bash because `restart-stage.sh` sources the file under bash. Also, `cog-stage-watchdog.timer` and `cog-stage-usage.timer` are disabled (`systemctl --user disable --now`). The watchdog is the only thing that restarts Python on its own: it runs `restart-stage.sh` after two failed health probes (`deploy/stage-watchdog.sh`). These two lines are the only change to `STATE` after the stop, and the manifest records them as a delta (step 3).
4. **The mirror stays off for good.** Nothing in this design turns `group:stage-keys` back to `python`, except an explicit rollback (§5.7). From then on the kernel is the only writer of the key store.

Tests: T-h (§5.6).

### 5.2 Step 1 (phases 1 and 2): parity, then a rehearsal

- **G1, replay parity (phase 1).** A replay harness, built in phase 1 under `internal/engine/stagereplay/`, records a fixed call script against Python's production `/mcp` on `stage.myrgic.com` and runs the same script against the shadow on the second hostname. The script covers every tool, resource and the prompt; `tools/list` and `resources/templates/list` as each principal kind (OAuth seat, key door, guest door); and the frozen error strings for an unknown binding and an archived room. It is compared field by field, with ids and timestamps masked by a declared mask list. While the shadow holds no rooms, room-scoped calls are compared after the rehearsal import (phase 2), not before.
- **The rehearsal kernel (phase 2).** This is a kernel binary from the same commit, on a spare port, with its own scratch workspace. It never uses the production ledger. It is loaded by the real importer from a **rehearsal copy** of `STATE` taken while Python runs (`cp -a` into a 0700 directory under the cog workspace's `.cog/run/`, which git ignores). A copy taken live may be torn mid-write. That is acceptable for a rehearsal, and the manifest of the real cutover is taken after the stop. The rehearsal copy contains raw keys, so it stays on the node running the migration, mode 0700, and is removed after phase 3. The removal is listed for Chaz's yes, because it is a deletion.
- **The rehearsal kernel cannot reach Python.** It runs in its own network namespace (`unshare -rn`, rootless), with loopback up and one `nft` rule in that namespace: `tcp dport 7872 counter reject with tcp reset`. A fresh namespace already has no path to the host's `127.0.0.1:7872`; the rule adds a counter, so an attempt is counted rather than just failing. Measured on the migration node on 2026-12-13: inside such a namespace a connect to `127.0.0.1:7872` is refused and the rule's counter reads `packets 1`, while the same connect from the host succeeds. The acceptance harness runs inside the same namespace (or reaches the rehearsal kernel through a `socat` relay into it), so it talks to the rehearsal kernel and nothing else.
- **The isolation is the proof, and the counter is only a canary.** The rule counts attempts on `:7872` only. A dial to any other address fails as "Network unreachable" and is not counted, so a handler that swallows its error would pass without moving the counter. What proves "no Python" is that the namespace has no route to Python at all (no LAN address, and Python has no unix socket: `ss -lx` shows none). The counter only catches the obvious case early.
- **The front turn's one way out.** A front-turn reply (A4) needs a model and Hermes session state. Inside the namespace: (1) a **scratch** Hermes `state.db` in the rehearsal workspace, never the production one; T-c and G3-R use new sessions, so nothing needs resuming; (2) exactly one relay for inference: a unix socket bind-mounted into the namespace, which `socat` forwards to the single inference endpoint the kernel's front turn is configured for. That relay is the only path out, and its destination is one host and port. With no relay, the step cannot complete. With a stubbed model, the reply would prove nothing about Python-free operation, so a stub does not pass G3-R.
- **What passes means, concretely:** the replay matches; G2 holds against the rehearsal copy's manifest; **G3-R** and T-a to T-k (§5.6) pass against the rehearsal kernel, and the `:7872` counter reads 0 at the end of the run. The importer's wall time is recorded, and so is the snapshot time (manifest, delta vaulting, export, keyscan). **Import time plus snapshot time is a lower bound on the downtime, not the downtime.** The downtime figure quoted to Chaz is always the window defined in §5.10 (from B2 through B11), budgeted phase by phase. G3-R runs in a sandbox with rehearsal seats, so it cannot measure G3-P's real timing. Any estimate based on it is also a lower bound.

### 5.3 Step 2 (phase 3): stop Python, recording what dies

**Needs Chaz's go at execution time.** It is the start of the downtime (`coordinate-cutover`). The design is planning-level until then.

1. Announce it in the room(s) Chaz names, with the downtime window from §5.10's budget (B2 through B11), not import time alone.
2. **Record what dies:** `curl -s http://127.0.0.1:7872/local/dev/status`, then save its `alive` list (from `jobs.alive_in` over every room, `stage.py:1971-1983`, `jobs.py:408-436`: front turns, work threads, background delegations, hearing, speech) and `busy_rooms`. Also save `GET /local/keys`, and `stage-cli.py work <rid> --status` for each busy room. Also save, from `GET /local/rooms` immediately before the `SIGTERM`, each open room's `messages` count. **No `rev` is recorded:** `/local/rooms` exposes none (its fields are `acp_session, agent, chat_only, id, link, members, messages, owner, pads, thread_id, title, views`, review 6), and no other live source gives one. So the `rev` half of this check is dropped, not hedged. Archived rooms are not in that list; they are not covered by `live_counts`, and G2 checks them only against the stopped files. Also save every enroll token still `pending` and inside its 3600 s window. These go to `<snapshot>/stop-record.json`: `{stopped_at, pid, alive:[{room, kind, id, what}], busy_rooms, keys_check, work:{rid: …}, live_counts:{rid: {messages}}, enroll_pending:[{id8, ts, expires_at}]}`. `Room.msg` appends history without calling `save_rooms` (`rooms.py:789-851`), and `stage.py` has no signal handler or shutdown save, so the live counts are the only check that the stopped files hold what Python held in memory (G2). If `alive` is not empty, Chaz decides: wait, or stop over it. Each item is then also a line in the room when the kernel serves it, the way `restart-kills.json` is delivered today.
3. **Stop:** disable the watchdog timer first, so it cannot restart Python, then send `SIGTERM` to the pid listening on :7872. `restart-stage.sh` and `/local/dev/reload` are not used, because both restart Python. Wait until the pid has exited and `:7872` refuses connections. `save_rooms` writes tmp then `os.replace` (`common.py:290-299`), so a saved file is never torn. Not every write path saves at once, though (above), so "the files on disk are the state" is checked by G2 against `live_counts`, not assumed. Start time and exit are recorded.
4. `cog-stage-supervisor` keeps running. Its runs live in their own sessions. Their `worker-end` callbacks to :7872 fail while Python is down, and each run's `run.json` keeps its result. Supervisor runs live outside `STATE`, in the cog workspace's `.cog/workers/<run>/`; `STATE/job-results/` holds delegation outputs, a different thing. Draft 5 conflated the two. Where supervisor results reach a kernel room after the cutover is an open loop (§12).
5. Apply the step 0 locks: `group:stage-keys` → kernel, then the `stage.env` pin and the usage timer.

### 5.4 Step 3: the snapshot

**Two artifacts.** Neither one is the rollback: the rollback is `STATE` itself, left in place.

- **A. The manifest of the stopped `STATE`:** `<snapshot>/STATE.sha256`. It is in `sha256sum` format, one line per file, with paths relative to `STATE`, about 1,719 lines. It is taken after the stop, so no settle check is needed. It proves `STATE` is untouched at rollback time, apart from the two recorded `stage.env` lines (`<snapshot>/post-stop-delta.json`). It is not a copy, and it holds no secret.
- **B. The export:** `<snapshot>/export/`, the importer's only input. It is a directory tree, not a single archive. Upload blobs are 666 MiB but no file is over 19 MB, so each file is streamed through `sha256` once and stored as `export/blobs/<sha256>`, hard-linked from `STATE` where the filesystem allows and copied otherwise. Rooms are `export/rooms/<rid>.json`, one per room. Side stores are `export/side/<file>.json`. A `manifest.json` gives per-room counts (history lines, cards, files, artifacts, agents, turns, last `rev`) and the hash of every export file. **Key values are redacted** to `{"sha256": …, "vault": "<item name>"}`, with the names of the vaulting pass (`stage/room-key/<room>`, `stage/member-key/<room>/<seat>`, `stage/home-key/<person>`, `stage/cw-binding/<room>/<ordinal>`). A `CW-` binding id becomes its HMAC under the vaulted binding-HMAC key, because a 16-bit id is cheap to brute-force from a plain sha256. **The export holds no plaintext key in any key field.** It does hold key values that people typed, pasted or captured into content, because content is imported verbatim: `history`, `feed` and `board` text, **and blobs and side stores**. Measured examples (§5.8): an artifact page, a screenshot's DOM capture, and a line of `approvals.jsonl`. History, feed and board are not the only places keys leak. `people.json` is exported with each `home_key` replaced by its `{sha256, vault}` reference, like every other key field. So the kernel room store and blob store for the locations listed in `keys-in-text.json` (§5.8) hold live key values until the re-mint, and are treated as sensitive until then. The export stays on the node running the migration, 0700, until the re-mint in step 7 is done.

**Keyscan, the pass condition (stated here; before draft 7 it was only in `.cog/run/stage-vault-2026-12-12/FOLD-IN.md`).** `keyscan.py` (cog workspace `.cog/run/stage-snapshot-dryrun-2026-12-12/tools/`) runs over the sealed export with every live key value held in memory. Pass: first, a **positive control** is hit (a scratch file outside the export that holds one known value), which proves the scanner sees values. Then the export has 0 hits in every key field, every side store and every file, **except** at the locations listed in `keys-in-text.json`, and the hit count at each listed location equals the list's count. FOLD-IN.md's literal "0 files with hits" cannot hold, because content is imported verbatim by design, so this is its stated form. Any hit outside the list fails the step. A raw-byte scan sees text, HTML and JSON, not text drawn in pixels, so the images in the IMPORT directories also go through OCR (§5.8).

**The vaulting pass.** The raw values were vaulted once already, from the live `STATE` (cog workspace `.cog/run/stage-vault-2026-12-12/SCHEME.md`, the naming scheme above; 372 entries, read back 372 of 372, 01:15Z). Values move after that: bindings are added and slide, and a key can rotate. So phase 3 runs a **delta vaulting pass against the stopped `STATE`**, between the stop and the export: every key-bearing value whose hash has no vault item yet is vaulted under the same scheme. It is a phase 3 step with the same owner as the importer, and G2 checks it.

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
| `connector-enroll.json` (1; 2) | IMPORT, as records only, **never as a link** | Enroll history: both records with their state, `ts` and principal. The pending one is recorded as `expired` (Python's own `_expired` rule at the stop). Nothing is written to the share-link store (§6) |
| `devices.json` (1; 13 trusted, 2 single-use) | VERIFY (trusted, already mirrored); IMPORT (single-use records) | Share-link store; device records |
| `people.json` (1; 2 people) | IMPORT, home keys BY-HASH (VERIFY: already mirrored) | People records. Each `home_key` is redacted in the export to its `{sha256, vault}` reference (§5.4); the importer never sees the value |
| `keys-sync.json` (1; 126 acks) | VERIFY | Cross-checked against the live store: zero diffs |
| `secret-reveals.json` (1) | IMPORT | Reveal records; the secret stays in its vault item |
| `kernel-session-classes.json` (1; 13 sessions) | IMPORT | The front turn's (A4) session-class map: a resume names the class a session was created under (`kernel_session.py:41-47`). Its consumer is A4, which blocks phase 3 |
| `kanban-cursors.json`, `worker-wakes.json`, `repo-board-state.json`, `heartbeats.json` (4) | CARRY until each loop is ported | Loop bookkeeping with no kernel reader yet. `worker-wakes.json` (104 delivered run ids, `workerstage.py:33`) and `kanban-cursors.json` (1 room, `kanban.py:39`) are dedupe state: **the port of each loop must seed from its file, or it re-delivers**, and that is part of that port's gate. `repo-board-state.json` is last-commit-seen (`repo_board.py:55`): its loss costs one repeated notice. `heartbeats.json` belongs to the heartbeat loop |
| `settings.json`, `collab-dismissed.json`, `acp-commands.json`, `field-827c85.json` (4) | CARRY until U1 | Owner UI settings (`settings.py`: `owner-global` options), the collab panel's dismissals, the console's ACP command list, and one opaque per-room file. No connector tool reads any of them (`mcp_connector.py` at `611027f` has no reference) |
| `front-door`, `front-door-published.json`, `url` (3) | IMPORT | Public-link base settings |
| `front-door-repo/` (1) | CARRY | A 1 MB git checkout of the published front door, not a setting |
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
- **IMPORT mapped:** `id` (kept as the room's Python id; the kernel alias it is written under is `<attempt>/<rid>`, below), `title`, `owner`, `members`, `history` (each line keeps its `id`, `rev`, `ts`, `kind`, `by` and text; dedup key `(room, id)`; one id, `m-78d4f419`, occurs in two rooms, so the room is part of the key), `board`, `board_mid`, `files`, `artifacts`, `prefs`, `caps`, `views`, `views_v`, `feed`, `field`, `digest_mode`, `edit_mode`, `yolo_until`, `work_queue`, `acp_session`, `past_sessions`, `source_session`, `session_host`, `agents`, `agent`, `turns`, `kernel_seqs`, `thread_id`, `last_discord_mid`, `last_canvas`, `archived`, `archive_tombstone` and `updated`.
- **IMPORT opaque** (kept whole in the room's `python_legacy` record and not interpreted, so nothing is lost before a native meaning exists): `agents_dead`, `console_recent`, `ctx_last`, `bubble_used`, `bubble_note_turns`, `guest_noted`, `model_applied` and `rotation_seed`.

Each room's last `rev` is kept, so a caller's `r<N>` cursor still means the same lines (T-a). Archived rooms (36) are imported as archived.

**Idempotent and resumable.** Every unit has a source key:
- a room, by its Python id (written under the attempt-scoped alias `<attempt>/<rid>`);
- a line, by `(room, id)`, recorded as `source.original_id` (ADR-050);
- a blob, by sha256;
- a link, by hash, where `Import` is already idempotent;
- a binding, by HMAC.

The importer appends one line per finished unit to `<snapshot>/import-journal.jsonl`, and one `room-done` line per room. Each unit line carries the **content hash** of the source unit (sha256 of its canonical JSON: for a history line that includes its text and `rev`). The journal's first line names the **attempt**: a fresh attempt id, and the sha256 of the `STATE.sha256` manifest it was built from.

**Resume is allowed only against the same stopped `STATE`.** If the import is interrupted and Python has not run since, the importer is re-run as is: it recomputes the manifest, finds it equal to the journal's, and skips units whose journal line exists **and** whose content hash still matches. A room with no `room-done` line is completed rather than redone. If the manifest differs, the importer refuses to resume (`journal_stale`), because Python has run on `STATE` since (a rollback, §5.7) and may have changed units the journal says are done: `Room.msg` rewrites an existing line's text under the same id (`rooms.py:798-801`), boards change and bindings slide. A skip keyed only on `(room, id)` would keep the stale first copy and never see those edits.

**A retry after Python has run is a fresh attempt, never a resume.** It is a whole new phase 3 pass: a new stop, a new manifest, a new export and a new attempt id. The importer writes each attempt's rooms under attempt-scoped aliases (`<attempt>/<rid>`), and no door routes to an alias. The Python room id to kernel room map that the doors use is written once, **after G2 passes on production and before G3-P** (§5.7), naming the verified attempt's rooms. Before the flip only the second hostname's doors read the map, and every write except the canary's is still fenced. So a failed attempt's rooms stay inert in the ledger, a later attempt never builds on them, and nothing has to be deleted for a retry. (Removing an inert attempt from the ledger is a deletion, so it waits for Chaz's yes.) Inert rooms are still visible in the kernel's generic room list (`st.List`) to native callers. The native stage tools list only rooms named by the map, so a seat never sees them. The cost is a full re-import per retry, whose time the rehearsal measures. Test T-k covers it.

**Global stores across a retry (draft 7).** Rooms are attempt-scoped. The other imported units live in global stores keyed by id, hash or HMAC: `CW-` bindings, events subscriptions, approval holds, people records, the devices file's single-use records, secret-reveal records, enroll history, the session-class map, the public-link settings and the guest link. Their imports are idempotent on a live row (`ConnectorBindingStore.Import` returns the row it already holds, `connector_bindings.go:244-246` at cogos `105fdc1`). So without more, a fresh attempt B would serve attempt A's copy of anything Python changed in between: a binding Python slid forward or dropped, a subscription Python unsubscribed (`mcp_events.py:499`), a hold or device record that changed. The fix has three parts:
1. Every global-store write by the importer carries the attempt id in its ledger event.
2. A full rollback (§5.7) **retires**, in-process and by attempt id, every unit the rolled-back attempt wrote into a global store. A retire is a state event in the ledger, not a deletion: the history stays, and Python's `STATE` stays the source. The guest-link revoke of draft 6 is one case of this rule.
3. Attempt B refuses to start while any global-store unit tagged with another attempt is still live (`stale_global_units`, which must read 0, part of G2).

**Coverage, stated plainly.** This covers every store the importer writes. It does not cover the 126 mirrored keys in the share-link store, because the import does not write them (VERIFY). The mirror governs them, and G2's resolve and ledger counts check them. A rollback after writes are admitted is a different case with no retry design beyond its report (§5.7).

Nothing is ever deleted to recover, and no partial state is visible to callers, because `group:stage-writes` is still `python`. A room store that refuses an entry stops the import for that room with the reason in the journal. The other rooms continue, and G2 fails until it is fixed.

**Approval holds.** They are imported with their original `expires` and state, except `held` ones. A `held` hold belongs to a request still waiting in Python's process: its answer sets an in-memory event that the agent's tool call waits on (`approval_hold.py:917-920`), and that agent dies at the stop (it is in `alive`). Imported as answerable, it would let a seat reply `approve ap-…`, see a success line, and authorize nothing. So every hold that is `held` at the stop is imported as `expired`, which is a deny, with a line in its room saying the request died at the cutover and must be asked again. (2 were `held` at review 5.)

**G2, import verification (all must pass before step 6):**
- Per-room counts and last `rev` equal `export/manifest.json`, and the export's counts equal those recomputed from the stopped `STATE`. That check alone is circular, so also: the stopped `STATE`'s per-room message counts are at least `stop-record.json`'s `live_counts` for every open room (no `rev` is recorded live, §5.3). A shortfall means Python held lines it never saved; the import refuses to proceed.
- The journal's attempt manifest equals the `STATE.sha256` of this stop (a stale journal is refused, above).
- Every vault item that the export names exists, and its value hashes to the export's recorded hash: sha256 for keys, HMAC under `stage/refs-hmac-key` for `CW-` bindings. The check reads each value in-process and prints only pass or fail counts.
- Every blob hash is present.
- Every owner, member, home and device hash resolves on its surface (`POST /v1/stage/keys/resolve` takes raw tokens, so the check uses `ResolveHash` in-process, through a read-only admin check). The guest hash resolves to `stage/guest/vroku`.
- Zero closed-list misses.
- `stale_global_units` reads 0 (above).
- The keyscan pass condition holds (§5.4), and `keys-in-text.json` has been regenerated from this stop (§5.8).
- `identity-share-links` ledger events by type before and after the import: zero `revoked`, zero supersedes of an existing surface, and `issued` only for the guest surface (T-g).

**G3, Dot's gate: a real seat with Python unreachable.** The sequence a seat must complete is `initialize` → `tools/list` → `attach_room` (or resume) → `stage_sync` → `post_message` → a front-turn reply from Cog. G3 has two parts, and **only the second one is Dot's gate.** Draft 5 ran "G3" in both phases as if both proved the same thing. The rehearsal one cannot. Python is live on :7872 throughout phase 2, so "Python unreachable" cannot be shown on the node. The second hostname reaches the production listener, whose upstream is live Python, not the rehearsal kernel. And a real Duet OAuth seat cannot hold a token from the rehearsal kernel's authorization server, whose issuer is different (RFC §9).

- **G3-R, rehearsal (phase 2): partial, and labelled so.** It runs against the rehearsal kernel inside its network namespace (§5.2), with **seats minted by the rehearsal kernel**: an OAuth client registered on its own authorization server, a key-door seat on an imported owner key, and the guest door on the vaulted guest key. It passes only if each seat completes the sequence **and** the namespace's `:7872` reject counter reads exactly 0 for the whole run (`nft list chain inet g3 out` shows `packets 0`). What it proves: no native code path the run exercises calls Python, and the imported data serves. What it does not prove: real clients, the real issuer, the real hostname and tunnel, or Duet's, claude-web's and Rook's own connectors.
- **G3-P, production (phase 3): the real gate.** Draft 6 ran a write-bearing sequence before the flip while every write was fenced and no room map existed, so it could not pass (review 6). Draft 7 picks one mechanism: **read on the imported rooms, write in one canary room.** It runs after G2 passes and the room map is written (§5.7), and before the flip, through the second hostname, against the production kernel, with real seats: Duet over OAuth, a claude-web key-door seat and Rook on the guest door. Rook's and Vroku's time is scheduled for the window.
  - **Pre-checks**, each a command, all recorded in `stop-record.json`: `curl -sS -m 3 http://127.0.0.1:7872/` fails with connection refused; `ss -Hltn 'sport = :7872'` prints nothing; `pgrep -xf '/home/cog/workspaces/stage-python/.venv-stage/bin/python stage.py'` prints nothing (`-x` matches the whole command line, so a `bash -c` wrapper that merely contains the string does not match); and both upstream counters (§12) are read: the tally of the listener the seats come through (the second listener, `:7874`) and the kernel's outbound counter.
  - **Part 1, imported rooms, read path.** Each seat runs `initialize`, then `tools/list`, then `stage_sync` with a binding and cursor it held before the stop (no `attach_room`), then a `resources/read` on the room. For the guest, which holds no `CW-` binding, it is a `resources/read` on an allowlisted room. These are reads. A `Touch` is served as a `Resolve` while `group:stage-writes` is `python` (§5.1 rule b), so nothing is written into an imported room or the binding table. This proves the imported data serves to real clients on the real issuer and tunnel, with Python down.
  - **Part 2, the canary room, full write path.** A new kernel-native room, `g3-canary-<attempt>` (the attempt id is lowercase hex, so the id matches `stageOwnershipRoomRe`), is created by the importer's operator step after G2. It holds no imported data and has no Python id. Its own subject `room:g3-canary-<attempt>` is set to `kernel` (§5.1 rule a), and the room map gets one extra entry naming it. Its owner key is minted for the window, which is a new credential for an empty test room, so it is listed under the phase 3 go. Duet runs `attach_room` (a `KB-` binding), `stage_sync`, `post_message` and waits for a front-turn reply from Cog (A4). The key-door seat does the same with the canary's key. Rook on the guest door: the canary is added to the guest's allowlist **in the kernel copy only, for the window**. That is an access change for Vroku's guest (to an empty test room), so it needs Chaz's yes with the phase 3 go. Without it, Rook's write path is proven only after the flip, by T-d, and G3-P records that reduced coverage.
  - **Why the canary is not vacuous.** The door, principal resolution, scoped tool set, binding table, room store and front turn are one code path for every room, apart from a room's data, its fence decision and its `KB-` (not `CW-`) binding. The `CW-` path is covered by Part 1 and by T-a after the flip. Part 1 proves the data and Part 2 proves the path, on production, with Python stopped.
  - **After.** The canary is archived at the flip, not deleted, and the rollback report lists its lines as "kernel-only test writes". Its key and the guest allowlist entry are revoked at the flip (or by the rollback). Its residue is listed too: the `KB-` bindings minted on it (they answer as unknown once the room is archived) and the front-turn sessions it created in Hermes `state.db`.
  - **Pass:** every real seat completes both parts, and both counter deltas are 0. The listener's proxy counter (`stageUITally`, cogos `#696`, `GET /v1/stage-ui/stats` on `:7873`, loopback operators only) already exists, and live it shows `upstream./mcp` and the other proxied groups. The kernel's own outbound counter for dials to `:7872` does not exist yet; it is the next build (§12). As in G3-R, the counters are canaries. Python being stopped is the proof.

**Acceptance tests (rehearsal in phase 2, inside the namespace; T-a, T-c and T-d again after the flip):**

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
| T-i | A `relay-ok` hold is answered through `post_message` as `approve ap-…`. A `confirm` hold refuses the relay and expires to deny. A hold that was `held` at the stop arrives `expired`, and `approve` on it is refused with the line that says why. |
| T-j | Neither enroll token resolves on the kernel, on any door or on `/r/`, `/k/` or `/h/`, and the share-link store has no `connector` link other than the guest's. |
| T-k | Rollback, then retry. Import attempt A into the rehearsal kernel. Restart the scratch Python on the rehearsal copy, edit one existing history line in place (same id, new text) and append one line. Stop it. Re-running attempt A's journal refuses with `journal_stale`. A fresh attempt B, after a new stop and manifest, serves the edited text and the new line, with nothing from attempt A routed. **Global stores (draft 7):** between A and B, the scratch Python also unsubscribes the events subscription, lets one binding lapse, uses another (so its `ts` slides), and answers a hold. After the rollback retires attempt A's units, B starts only with `stale_global_units` at 0, and B serves Python's new state for all four: no subscription, the lapsed binding unknown, the slid binding's new expiry, the hold's new state. **Every T-k run uses a fresh rehearsal copy taken from the sealed snapshot**, never one reused from an earlier run. |

### 5.7 Step 6: flip and admit writes, then the rollback decision

**The room map** is written after G2 passes and before G3-P (§5.6), naming the verified attempt's rooms plus the canary. Its own check: every room id in the attempt's manifest appears exactly once, none is missing, and archived rooms stay archived.

**Flip.** This happens only after G2 and G3-P pass on production. Archive the canary, and revoke its key and its guest allowlist entry. Set `group:stage-writes` to kernel. Make `/mcp`, `/mcp-connector/{key}` and `/mcp-connector/guest/mcp` kernel-owned on `stage.myrgic.com`, through the listener's owned prefixes. Run T-a, T-c and T-d on the public hostname. The downtime window runs from the stop (B2) to the public probes here (B11), §5.10. Every MCP session ends at the stop and callers re-initialize, as after any Python restart today. Python's enroll sessions are memory-only (`connector_enroll.py:136-139`), so a caller in the middle of enrolling loses it, as after any restart today, and cannot start again until a kernel enroll door lands (§6, Q-G). No enroll token is carried over.

**Rollback, decided:**

- **Before writes are admitted (any time up to the flip): full rollback.** `STATE` is untouched, and its manifest proves it. Set `group:stage-writes` and `group:stage-keys` back to `python`, restore the two `stage.env` lines from `post-stop-delta.json`, re-enable the timers and start Python with `restart-stage.sh`. It is the same process on the same state. The kernel's imported rooms are left inert in its ledger, because no room map names them and no door routes to them. **Every unit the attempt wrote into a global store is retired, in-process, by attempt id (§5.6), and the canary is archived with its key revoked.** The imported guest link is one of those units, and it is revoked in-process as part of the rollback. Python's mirror never touches a surface its ack file does not name (`_adopt`, `keys_sync.py:409-430`), so a later `guest-connector revoke` or rotate in Python would otherwise leave the kernel copy live. A second attempt is a fresh attempt, never a resume (§5.6), because Python will have run on `STATE` in between. Python's mirror finds the kernel store identical to its ack file, because the import added only the guest surface, which the rollback has revoked, and which its ack file does not name. So the boot revokes nothing. T-h's setup is rehearsed for this boot too: in rehearsal, a Python boot with the mirror on, against the rehearsal store after an import, makes zero revokes.
- **After writes are admitted: no reverse export.** Going back means restarting Python on the pre-cutover `STATE`, as above, **and accepting that kernel-side writes since the flip are lost to Python**. They are still in the kernel ledger, and a report lists them (every room entry, board op and key event after the `stage-writes` flip mark), so a person can re-post what matters. The report separates two kinds of entry: ones Python can still show (nothing changed there) and **writes already acknowledged to a user that Python can no longer show at all** (the kernel accepted them, replied, and now Python has no record) — these are the ones a person needs to re-post. Before Python boots, two more steps: the mirror stays pinned off, and a `GET /local/keys` diff is read. The mirror goes back on only if that diff shows no kernel-side key change since the flip. Otherwise the mirror would re-import links the kernel revoked since the flip.
  - **T-l, proven in rehearsal (Dot, `m-63619f85`, Duet adopting in full):** before admitting writes, rollback restores the rehearsal's own stopped `STATE` unchanged (the existing full-rollback check above, run against the rehearsal copy). After admitting writes: post one test write to the rehearsal kernel store, keyed by an id chosen now so a later import of the same manifest can never mint it again (preventing accidental replay); it appears **exactly once** in the kernel's own ledger; the rollback report lists it **exactly once**, under "writes Python can no longer show"; and it is **zero times** visible from the Python that the rollback restarted. That restarted Python runs on the pre-cutover `STATE`, which never saw the write. It must also stay discoverable after a fresh import attempt is run against the same rehearsal copy post-rollback — a later attempt-scoped import (§5.6) must not hide or duplicate it.
- **Why no reverse export:** it would be a second importer, running the other way, written against frozen Python's file formats, and used for an event the rehearsal gates exist to make rare. Downtime is accepted, and Chaz's condition is the connector working afterwards, not a reversible kernel.
- **The horizon:** the post-write rollback is available for 24 hours after the flip, by Chaz's call. After that, problems are fixed forward. **The re-mint (§5.8) starts only after the horizon closes**, and starting it closes the horizon. A re-mint inside the horizon would be a kernel-side key change that a rolled-back Python, with its mirror pinned off, would never learn: a split-brain by design. This is a default under the 00:45Z rule (`conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2333387`), and Chaz can change it.

### 5.8 Step 7: re-minting room keys (after the cutover, separate from the import)

Commit `580f122` added this step from Chaz's 01:07Z words: *"These are all our own keys, they are irrelevant if we're about to move everything over, and we can always re-mint afterwards too"*. Its trigger was a review finding, relayed in room 9a78c1 as line `m-8dd9e547` (01:02Z): key values in `/r/`, `/k/` or `/h/` links pasted into `history`, `feed` and `board` text, "12 rooms, 16 occurrences". Draft 5 keeps the finding and narrows the step, for two reasons. Re-minting every room key would break every existing link and connector key, which is the regression the 00:40Z condition rules out. And Chaz's 01:50Z ruling on guest keys, and Duet's relay of it, say no keys are re-minted, revoked or rotated *as part of* the import. So:

- **The import never re-mints** (T-g).
- **The re-mint is a separate operation after the cutover, decided by Chaz (02:31Z: "Re-mint after the cutover", §1).** He said yes to the proposed scope: **the exposed keys**, not every key. The scope grew by his answers to 10 named keys, and then to **"Re-mint all exposed"** (§1, `m-77f9e2dd`), for this migration. It runs after the rollback horizon closes (§5.7). §9 Q-E records the decisions.
- **How the re-mint runs, and its pass (Duet's method, unchanged by the answer).** The recount runs **just before the re-mint step**, after the horizon closes, not before the cutover. For each key it finds, the step outputs the list of holders (room members, the seat, or the person). New links go out over the **same channel the originals did**, and nothing posts anywhere public. Each key is tested on its own, and it is done only when its **old** value is refused by the kernel (`ResolveHash` misses, and the doors answer the unknown-key 404) and its **new** value is accepted.
- **Old values stay where they are, stale.** After the re-mint, the old values remain in imported history, feed, board, artifacts, captures and images, and in the archived `STATE`. They no longer open anything. Nothing is scrubbed or deleted by the re-mint: removing them is a deletion and needs its own yes from Chaz, separate from this policy.
- **What the scope measures, corrected (draft 7).** The count "12" cannot be reproduced and is not the scope. Draft 6's count of the text fields (27 occurrences, 10 values, 16 rooms) was also wrong: its scan missed the second home key. Re-measured twice, by review 6 and by draft 7's own script (2026-12-13, about 03:40Z, live `STATE`), with every key value from `rooms.json` `key` and `member_keys`, `people.json` `home_key`, `STATE/key` and `STATE/home-key` (150 values): in `history`, `feed` and `board` text there are **25 occurrences of 11 distinct values in 17 rooms** (14 open, 3 archived). **The text fields are not the only place keys leak.** A raw-byte scan of every other file in `STATE` finds key values in imported blobs and side stores too:
  - `artifacts/eed401/…/index.html`: room `eed401`'s own owner key.
  - `artifacts/cb4801/…/index.html`: the owner key of room **`b1bae9`**, an open room that was in none of the lists Chaz approved by name.
  - 4 `shots/a1c4ef-…pad….dom.json` files (DOM captures that go with the screenshots): room `d2c414`'s owner key in all 4, and `d0fb6d`'s member key in 2.
  - `approvals.jsonl` (IMPORT, as a ledger bucket), one line of room `5f6591`: `STATE/home-key`.
  - CARRY entries that are not exported but stay in the archived `STATE` (the `rooms.json` backups, `room-exports/`, `tunnel.log`) hold many more, nearly every room key among them. **Decided (Chaz, relayed by Cog on Duet): "exposed" means served content only.** The recount scans what the kernel serves (history, feed, board, artifacts, blobs, `approvals.jsonl` and the like); the 0700 archive copies are not served to anyone and are not counted as exposed. §9 Q-E records this.
  The PDFs and zip archives in `uploads/` were decoded too, with 0 hits. **911 images** (`.png`, `.jpg`, `.jpeg`, `.webp`) in the IMPORT directories have not been read for text, because the node has no OCR tool (`tesseract` is not installed). **Exact install, measured on the migration node:** `tesseract-ocr` plus `tesseract-ocr-eng` (English trained data) from the Ubuntu 24.04 `universe` apt repository — 7 packages total (`tesseract-ocr`, `tesseract-ocr-eng`, `tesseract-ocr-osd`, and 4 small libraries: `libtesseract5`, `liblept5`, `libarchive13t64`, `libgif7`). Main package download 328 KB, 1.1 MB installed; the full set is well under 5 MB installed. **Needs network access to install** (apt pulls from the Ubuntu archive); **runs fully offline afterward** — tesseract is a local C/C++ OCR library with trained-data files, no API calls, no network use during a scan. Installing one is a node change, and it is a prerequisite of the cutover recount, owned by the importer build (§12).
- **The recount method (Duet, settled).** The authoritative list is regenerated by script from the stopped `STATE` at the cutover and written to `<snapshot>/keys-in-text.json` (locations plus 8-character hash prefixes only, never values, never hand-listed). It scans **`history`, `feed` and `board` text; every blob and side store the export carries (artifacts, uploads, shots and their DOM captures, said, canvases, decks, briefs, job results, surface, layouts, oracles versions, `approvals.jsonl` and every other IMPORT file), raw bytes plus decoded PDF and zip content; and every image, by OCR.** A value found only by OCR is reported as an OCR hit, since OCR can misread, and its key is confirmed by hash before it counts. The same scan runs at item C2 of the runbook (§5.10), just before the re-mint. **The recount's job is to find.** For **this migration's** recount, the authority to re-mint what it finds is already granted by "Re-mint all exposed", so a find at C2 does not go back to Chaz one key at a time. (The two finds below went back to him once, because they surfaced before that answer.) The recount output, `keys-in-text.json`, is this migration's re-mint scope. **The boundary:** the answer covers this cutover's recount and re-mint step only. Any separate exposure found after this migration is done is a new incident and needs its own ask.
- **Scope: every key this migration's recount finds exposed (Chaz, "Re-mint all exposed", `m-77f9e2dd`).** The scope is not a fixed list. It is whatever the recount just before this migration's re-mint finds. At this measurement that is **12 keys**:
  - **Room keys (8):** the owner keys of rooms `first` (whose value is also `STATE/key`), `35288c`, `5b05c8`, `5e5826` (archived), `a1c4ef`, `d2c414`, `e354e6` and `eed401`. (First approved by name: Chaz, 02:31Z, yes to the proposed scope.)
  - **Member key (1):** room `d0fb6d`, seat `vroku`. (Chaz, 03:05Z, "Use the corrected 9", `m-f8e5435b`.)
  - **The owner's home key (1), `STATE/home-key`** (hash prefix `17601df9`; text in rooms `35288c`, `5e5826` and `5f6591`, and `approvals.jsonl`). (Chaz, 03:26Z, "Add the home key", `m-4b4bcfe8`.)
  - **The owner key of room `b1bae9`** (open, 1 member). It leaked through an artifact in room `cb4801`, not through text, so no text scan could see it. It surfaced after the three answers above and went back to Chaz once. It is in scope under "Re-mint all exposed" (`m-77f9e2dd`, which names it).
  - **claude-web's home key** (`people.json`, role `guest`, hash prefix `e06d9b41`), in one history line of room `e74b4f` (`m-6efdaa5f`, 2026-11-08). "Add the home key" named only `STATE/home-key`, so this one also went back to him. It is in scope under "Re-mint all exposed" (`m-77f9e2dd`, "the second home key (in e74b4f)").
  This migration's recount may find more, for example in images once OCR runs. Anything it finds is in scope by the same answer. That holds for this migration only.
- **Locations that hold an exposed key's value, at this measurement:** text in rooms `165cc3`, `2910bf` (archived), `35288c`, `558c77`, `5e5826` (archived), `5f6591`, `827c85`, `93f5e3`, `9e3fc0`, `a1c4ef`, `cc6d93`, `d3bad5`, `e0f17f` (archived), `e354e6`, `e52f76` and `eed401`; blobs `artifacts/eed401/…` and the 4 `shots/a1c4ef-…` captures; and `approvals.jsonl`. Also text in room `e74b4f` (the claude-web home key) and the blob `artifacts/cb4801/…` (`b1bae9`'s key). Not yet scanned: images, by OCR.
- Until it is done or declined, the export and any rehearsal copy stay private on the node running the migration (0700, not synced, pushed or copied to another node), as `580f122` says.

### 5.9 The live flip of drafts 1 to 4 (superseded)

Drafts 1 to 4 designed a zero-downtime flip: the fences F1 to F3, the park through `close_room`, the settle check, two-source import from the archive envelope, the abort and rollback split, `CW-` expiry across a flip and the 8 MiB envelope cap. None of it is needed when Python is stopped first. The text is in `a14248d`'s §5.1, and review 4's findings against it are dispositioned in §11. It is no longer part of the design.

### 5.10 Cutover runbook

An operational checklist. **Nothing here is new design.** Each item cites the section it comes from, and each pass condition is one already stated there. Run the items in order. Do not start an item until the previous item's pass condition holds. Items marked **[CHAZ YES]** change a live node, public DNS, an OAuth registration, an access grant or a credential, and do not run without his explicit yes at execution time.

**Draft 7 fixes the order (review 6, Duet confirmed).** Draft 6 stopped Python in item 1, then ran steps that need it live. Now Part A runs with **Python live**, Part B is the window and **quiesces only right before the real snapshot**, and Part C comes after the flip.

**Part A: before the window. Python stays up and serving throughout.**

- **A0. Prerequisites landed** (§12). These are the kernel builds named in §12: the guards with the canary-room rule, the importer with attempt tags, retire and `stale_global_units`, the `connector` link kind (#782), the binding table (#782), the replay harness, the front turn, the CIMD documents (#781) and the outbound upstream counter. Also the native OAuth consent callback with `oauth.stage_notify_url` repointed off `:7872` (B9), the `stage_ui` listener list with the `upstream: none` mode and its test (A1, §5.11), and the `collect()` ordinal patch. Pass for that patch: after it, every live `CW-` binding resolves to the same room and seat as before, compared by hash, and any CONFLICT is a stop and is reported. And an OCR tool on the migration node, for the recount.
- **A1. Second hostname** (§5.11). **[CHAZ YES]**: it adds a public DNS record. Pass: the §5.11 checks.
- **A2. G1 replay parity against Python's production `/mcp`** (§5.2 G1, §4.2 phase 1). The shadow is read-only (`group:stage-writes` is `python`). Pass: every tool, resource and the prompt matches, for each principal kind. The frozen error strings match. `initialize` declares `events` (§4.1). A token held by a real seat introspects. This pass covers the room-free calls. Room-scoped calls are part of A4's pass: they are compared against the rehearsal kernel after its import.
- **A3. Redirect-URI parity (8a)** (§6). Carry `STAGE_OAUTH_COG_DUET_REDIRECT_URI` over, or move it into `kernel.yaml`. Pass: cog-duet's CIMD fetch returns 200 on the kernel. **[CHAZ YES]**.
- **A4. Rehearsal copy, import, G2, T-a to T-l** (§5.2, §5.6, §5.7 T-l). With Python live, `cp -a` `STATE` into a 0700 directory under `.cog/run/` (torn writes are acceptable here, §5.2). Seal the copy with its own `STATE.sha256`. **Each test run takes a fresh copy from that sealed copy**, never one reused from an earlier run (T-k especially). Run the real importer into the rehearsal kernel inside its namespace. Record the importer's wall time on its own, the basis of b-import. Also record the snapshot time (manifest, delta vaulting, export and keyscan, run against the copy), the basis of b-snap. Both are lower bounds, not the downtime. Pass: G2 as listed in §5.6 (including `stale_global_units` 0 and the keyscan condition), T-a to T-l each by its own condition, and the rehearsal's rollback boot makes zero revokes (§5.7).
- **A5. G3-R** (§5.6, §5.2). Pass: each rehearsal-minted seat completes the sequence, including a front-turn reply over the one inference relay, and the `:7872` counter reads `packets 0`. Labelled partial.
- **A6. Dry recount on the rehearsal copy** (§5.8). Run the full recount method. Pass: it runs end to end and its positive control hits. Its list is a preview only: the re-mint scope is set by the recount at C2. Record its time, OCR included. The recount at B6 runs the same scan, so this time is part of b-snap.

**Part B: the window. [CHAZ YES] for the window as a whole (`coordinate-cutover`), with the access items below named in that yes.**

- **B1. Announce and record** (§5.3 steps 1 to 2). Announce in the rooms Chaz names, with the downtime window from the budget below (B2 through B11). Python is still up. Record `stop-record.json`: `alive`, `busy_rooms`, `keys_check`, `work`, `live_counts` (messages only, §5.3) and `enroll_pending`. Pass: `alive` is empty, or Chaz has decided over it.
- **B2. Stop** (§5.3 step 3). There is no separate quiesce mechanism: B1's announcement and its `alive` check are the quiesce. Disable `cog-stage-watchdog.timer` first. Then `SIGTERM` the pid on :7872 (never `restart-stage.sh`). Pass: `curl -sS -m 3 http://127.0.0.1:7872/` is refused, `ss -Hltn 'sport = :7872'` prints nothing, and the anchored `pgrep -xf` of §5.6 prints nothing.
- **B3. Locks** (§5.1 items 1, 3 and 4). `group:stage-keys` → `kernel`. Edit `stage.env` in place to `STAGE_KEYS_SYNC=0` and `STAGE_KEYS_MINT=0`. Disable the usage timer. Pass: `env -i bash -c 'set -a; . ./stage.env; echo "$STAGE_KEYS_SYNC $STAGE_KEYS_MINT"'` prints `0 0`, both timers are inactive, and `group:stage-keys` reads `kernel`.
- **B4. Manifest** (§5.4 A). `<snapshot>/STATE.sha256`, then `post-stop-delta.json`. Pass: the closed list equals `ls -A` of the stopped `STATE` (144 entries at the last measurement), or the import refuses to start.
- **B5. Delta vaulting pass** (§5.4). `vault_stage_keys.py write`, then `verify`. Pass: 0 mismatches and 0 CONFLICT, and `cw bindings now: N vaulted: N`. Use the count the script reports, not a hand count. (The vault held 372 entries at the 01:15Z pass and 374 `refs` entries at the last rerun.)
- **B6. Export and keyscan** (§5.4 B). Build the redacted export, then regenerate `keys-in-text.json` with the full recount method (§5.8). Pass: the keyscan pass condition of §5.4 (positive control first, then hits only at listed locations). A key value in content does not block the import: the import never re-mints (T-g), and the re-mint after the horizon covers it.
- **B7. Import into the production kernel, then G2** (§5.6). Pass: every G2 bullet.
- **B8. Room map and canary** (§5.7, §5.6 G3-P). Write the map, create the canary room, set `room:g3-canary-<attempt>` to `kernel`, and mint its key for the window. **[CHAZ YES], named in the window's yes:** the canary key, and the guest allowlist entry for the canary in the kernel copy. Pass: every manifest room id appears exactly once, none is missing, archived rooms stay archived, and the canary is the only extra entry.
- **B9. OAuth listener check (8b)** (§6). First make `/oauth/clients/*` kernel-owned on `stage.myrgic.com` (the CIMD documents are fetched from the issuer's host, which still proxies to the stopped Python until this point). Those are read-only GETs. Consent is different: Python's `/local/oauth-consent` is a loopback POST that raises a pending consent card, and its answer calls the kernel's `/v1/oauth/requests/{id}/approve` or `/deny`. So B9 also needs the **native consent callback** (phase 1 kernel work, §12), with `oauth.stage_notify_url` repointed from `:7872` to it. Chaz answers the consent card on the kernel's surface during B9. That is a write by the OAuth server, outside the stage-writes fence, and it is the same consent he gives today. Then a fresh authorization for `dsh`, `cog-duet` and `cog-codex` against the kernel's own documents, with Python stopped and the AS metadata cache cold. Pass: each one completes. Existing tokens do not count. **[CHAZ YES]**.
- **B10. G3-P** (§5.6). Pass: the pre-checks hold, every real seat completes Part 1 and Part 2, and both counter deltas are 0.
- **B11. Flip** (§5.7). Archive the canary and revoke its key and allowlist entry. `group:stage-writes` → `kernel`. Make the three doors kernel-owned on `stage.myrgic.com`. **[CHAZ YES]**: it admits writes. Pass: T-a, T-c and T-d pass on the public hostname.

**The downtime window and its budget (Dot, agreed by Duet).** The one downtime figure quoted to Chaz anywhere is **from B2 (the stop) through the public probes of B11** (T-a, T-c and T-d on `stage.myrgic.com`). Import time alone is only a lower bound. Before the window, a budget is written into `<snapshot>/budget.json`, one line per phase, each timed separately:

| Line | Phase | Basis |
|---|---|---|
| b-stop | B2 and B3 | measured in A4's rehearsal (stop and locks) |
| b-snap | B4 to B6: manifest, delta vaulting, export, keyscan and recount with OCR | A4's snapshot time plus A6's recount time (§5.2) |
| b-import | B7: import and G2 | A4's import time **alone** |
| b-map | B8 | rehearsal |
| b-oauth | B9: the cold-cache OAuth check, its own line, with its waits for each client's consent screen and the AS metadata fetch | a fixed allowance written in advance; no rehearsal can measure it |
| b-seats | B10: the real-seat test, its own line, with its waits for Duet, the claude-web seat and Rook (Vroku's time) | a fixed allowance agreed with the seat holders; G3-R cannot measure it |
| b-flip | B11 and its public probes | rehearsal |
| b-rollback | **reserved, not spent:** R-a, restoring Python before writes are admitted | rehearsal of R-a in A4 |

**The decision point.** The window quoted to Chaz, and agreed in the Part B yes, is the sum of every line except b-rollback, with b-rollback reserved on top of it. That yes also pre-authorizes R-a on overrun, so the rollback does not wait for a second ask. At the end of each phase the elapsed time is compared with the budget through that phase. **If a phase overruns its line and the remaining lines plus b-rollback no longer fit in the window Chaz agreed to, the runbook stops pushing forward and runs R-a.** It does not run past the budget. R-a is allowed at any point up to B11 because writes have not been admitted. Running past the budget instead needs Chaz's explicit word at that moment.

**Rollback, one of two cases, never merged:**

- **R-a. Before writes are admitted (any time up to B11)** (§5.7). Retire the attempt's global-store units by attempt id (the guest link among them), and archive the canary with its key revoked. Set `group:stage-writes` and `group:stage-keys` back to `python`. Restore **both** `stage.env` lines from `post-stop-delta.json`, so `STAGE_KEYS_SYNC` is `1` again: the kernel made no key change Python does not know about, so the mirror is safe to restart. (The kernel did change keys: the guest link was imported and then revoked, and the canary key was minted and revoked. Neither surface is named in Python's ack file, so the mirror never acts on either.) Re-enable the timers. Start Python with `restart-stage.sh`. **[CHAZ YES]**, given in advance by the Part B yes for an overrun (the decision point above), and asked at the time otherwise. Pass: `sha256sum -c` of `STATE.sha256` shows no change except the two recorded lines, the first mirror pass makes zero revokes, and `/local/dev/status` answers.
- **R-b. After writes are admitted** (§5.7). Restart Python on the pre-cutover `STATE` with **the mirror pinned off** (`STAGE_KEYS_SYNC=0` stays). Read the `GET /local/keys` diff. The mirror goes back on only if that diff shows no kernel-side key change since the flip. Produce the report of kernel-side writes. **[CHAZ YES]**. Pass, per T-l: the test write is in the kernel ledger exactly once, in the report exactly once under "writes Python can no longer show", and visible zero times from the restarted Python. The 24-hour horizon applies.

**Part C: after the flip.**

- **C1. The horizon closes** (§5.7): 24 hours after the flip, by Chaz's call. Starting C3 closes it.
- **C2. Recount, just before the re-mint** (§5.8). Rerun the full recount method: kernel room text (history, feed and board), blobs, side stores and OCR of images. Write `keys-in-text.json`. Pass: the positive control hits, and every key in the list is identified by hash. **The list is this migration's re-mint scope.** Chaz's "Re-mint all exposed" covers every find of this recount, so nothing goes back to him key by key. A later, separate find after the migration is done is a new ask.
- **C3. Re-mint every exposed key** (§5.8): every key in C2's list (12 at the last measurement: the 8 room keys, `d0fb6d`'s member key, `STATE/home-key`, `b1bae9`'s owner key and claude-web's home key). **Ours to run, no ask to start.** Chaz, in his own words: "I really don't care about the re-minting. I want that to be your job." The scope itself is already decided, for this migration, by "Re-mint all exposed". Pass, per key, each tested on its own: its holder list is output; the new link goes out on the original channel and nowhere public; the old value is refused by the kernel and the new one is accepted. The old values stay in imported content as stale text, and are not scrubbed (removing them is a deletion and needs its own yes). **After the step completes, one line to Chaz: what was re-minted (count and kind), not an ask.**

**Open items for Chaz, collected:** the second hostname (A1), redirect-URI parity (A3), the window (Part B) with the canary key and the guest allowlist entry (B8) named in it, the OAuth check (B9), and the flip (B11), both rollbacks (R-a, R-b). The re-mint (C3) is ours to run, no ask — he gets one line after it completes. This migration's re-mint scope is decided ("Re-mint all exposed", §9 Q-E). Scrubbing old values from content is not decided, and it would be a deletion.

### 5.11 The second hostname: an exact proposal (for Chaz's yes)

Measured 2026-12-13, about 03:45Z, on the migration node.

- **Today.** One named Cloudflare tunnel, `stage`, run by `cog-stage-tunnel.service` (`cloudflared … --config /home/cog/.cloudflared/config.yml run stage`). Its ingress is `stage.myrgic.com` → `http://127.0.0.1:7873` (the kernel's `stage_ui` listener, which proxies to Python on `:7872`), `dsh.myrgic.com`, `cogdot.myrgic.com`, `ntfy.myrgic.com`, then `http_status:404`. `stage-next.myrgic.com` has **no** DNS record (`getent` finds none).
- **The name.** `stage-next.myrgic.com`, the RFC's provisional name (RFC §10: "The second hostname is provisionally `stage-next.myrgic.com`").
- **What gets added.**
  1. A kernel config block for a **second `stage_ui` listener**: `addr: 127.0.0.1:7874`, `public_host: stage-next.myrgic.com`, and **no proxy at all**. Leaving `upstream` empty is NOT enough: an empty upstream defaults to `DefaultStageUIUpstream` = `http://127.0.0.1:7872`, which is Python (`serve_stage_ui.go:156`, `:452-455`; review 7). So the listener list needs an explicit `upstream: none` mode, in which every path the listener does not serve natively answers 404, and the proxy is never constructed. Its test: with Python up, a request for any unowned path on the second listener is answered 404 and the first listener's `upstream` tally does not move. Until that mode exists, the second hostname must not be routed. The second listener also carries no `supervise` block. This closes the **proxy** path to Python. One kernel-side path remains until phase 1 replaces it: the OAuth server's `oauth.stage_notify_url`, which defaults to `:7872/local/oauth-consent`. It is repointed to the native consent callback before A1 (§5.10 A0), and the outbound counter (§12) catches it if not. The kernel reads one `stage_ui` block today (`StageUI StageUIConfig`, `config.go:289`), so a list of listeners is phase 1 kernel work, the same item as the RFC's multi-host guard. OAuth `issuer` stays `https://stage.myrgic.com` (RFC §9, token continuity).
  2. One ingress line in `/home/cog/.cloudflared/config.yml`, above the catch-all: `- hostname: stage-next.myrgic.com` / `service: http://127.0.0.1:7874`. Back up the file first (`config.yml.bak-<date>-pre-stage-next`), and `cloudflared tunnel ingress validate` must pass.
  3. The DNS record: `/home/cog/.local/bin/cloudflared tunnel route dns stage stage-next.myrgic.com`. This creates a proxied CNAME to the tunnel's `cfargotunnel.com` address, the same way `ntfy.myrgic.com` was created on 2026-11-29 (`cert.pem` covered the zone then).
  4. One `systemctl --user restart cog-stage-tunnel`. cloudflared does not hot-reload its config, so `stage`, `dsh`, `cogdot` and `ntfy` each blip for a few seconds, as in the ntfy precedent.
- **What becomes publicly reachable.** On `stage-next.myrgic.com` only: the native `/mcp`, `/mcp-connector/{key}` and `/mcp-connector/guest/mcp`, and the OAuth metadata the doors need. Writes are fenced (`group:stage-writes` is `python`), so it is read-only except for the canary room in the window. Every door is gated by the same credentials as `stage.myrgic.com` (OAuth tokens, room, member and home keys, the guest key), so it opens nothing to anyone who cannot already read the same rooms on `stage.myrgic.com`. It does give those holders a second address to read from. No browser page, no `/r/` screen and no `/local/*` route is served there.
- **One open point inside the proposal.** OAuth clients check that the protected resource matches the URL they connect to (`resource: https://stage.myrgic.com/mcp` in `kernel.yaml`). An OAuth seat that connects to `stage-next.myrgic.com/mcp` therefore needs that host's resource accepted as well. That is a kernel config change on the OAuth side, so it is in the same yes. A key-door or guest seat needs nothing more.
- **Checks after setup.** `https://stage-next.myrgic.com/mcp` without a token answers 401. A key-door `tools/list` answers. `/` and `/r/<anything>/` answer 404. The second listener's own `GET /v1/stage-ui/stats` (on `:7874`; each listener has its own tally, `serve_stage_ui.go:513`) shows an empty `upstream` map, and `:7873`'s `upstream` tally does not move during the run. `stage.myrgic.com/mcp` still answers 401 untouched, and `dsh`, `cogdot` and `ntfy` give the same status codes as before.
- **Removal, one step:** restore the config backup and restart `cog-stage-tunnel` once. The hostname then falls through to the catch-all 404 and reaches nothing. Cleanup is separate and cosmetic: the CNAME stays until it is deleted in the Cloudflare dashboard (`cloudflared` has no `route dns` delete), and the second listener's config block is removed at the next kernel reload.

## 6. Connector bindings and connector keys after the cutover

**Draft 5 changes the default.** Drafts 2 to 4 left `CW-` bindings in Python and made callers re-attach for a `KB-` binding, with a fixed 24-hour expiry and no refresh. **That text is withdrawn.** It made every existing seat re-attach within a day, which is the regression Chaz's condition rules out. Duet ruled at 01:50Z, siding with Dot (`m-a4a228b1`, `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2334370`): *import still-valid bindings and cursors as-is, with their original scopes and expiry.* Chaz can overturn it. This design follows it:

- **Import (§5.6).** Every `CW-` binding whose `ts` is within `BINDING_TTL_S` (24 hours) at the stop is imported into the kernel's binding table with all its fields: `room_id`, `ts`, `client`, `session`, `board_hash` and `guest` where present. It is keyed by the binding id, and the export carries an HMAC of it (§5.4). A binding already expired at the stop is not imported, and it answers as unknown (T-b). 211 of 215 were within 24 hours when measured.
- **Lifecycle: the same rule as Python's, not a new one.** The kernel resolves a `CW-` id with Python's own rule: unknown if missing, or if idle for more than 24 hours since its last use, with the expiry sliding on every use (`_live_binding`, `mcp_connector.py:633-641`). The stopped time counts toward idleness, as it would on a Python restart. So the binding of a seat that keeps using it never lapses, and the binding of an idle seat lapses exactly when it would have on Python. The seat check is also Python's, and only Python's. Python's room tools never compare a binding's recorded `client` with the caller (`_room`, `mcp_connector.py:644-675`); only the events subscription path reads it (`mcp_events.py:242`). So for an imported `CW-` binding the kernel does not compare `client` either, and the 2 entries with no `client` resolve as they do today. (Draft 5 said the kernel would check `client` and refuse an entry without one. That was a new, untested tightening presented as Python's rule, and it could strand a seat, so it is withdrawn.) A `guest` binding resolves only for that guest, which Python does check. The `(seat, client_id)` binding applies to new `KB-` bindings (below), not to imported ones.
- **Cursors.** The `stage_sync` cursor is held by the caller as `r<N>`. It keeps its meaning because each room's `rev` is imported unchanged (§5.6), and T-a tests it. The per-binding `board_hash` comes over with the binding, so the first sync after the cutover does not resend an unchanged board.
- **New bindings.** A native `attach_room` mints `KB-` bindings: 128 random bits, bound to `(seat, client_id)` per Decision 5 of ADR `identity-notary-and-connector-projection`, which is still a draft. If the ADR changes, this follows it. The key-door form is the one draft 3 designed. The enroll-door form is not built by this design (above). `CW-` ids are never minted again.
- **The end of `CW-`.** The namespace closes in phase 5, once no imported `CW-` binding is live: each lapses after 24 idle hours, by the rule above. A seat that uses one daily keeps it until phase 5, and then re-attaches once. **Draft 5 does not decide whether phase 5 forces that re-attach or upgrades a live `CW-` binding to a `KB-` binding in place.** §9 Q-D asks, and the default is to upgrade in place, which costs the seat nothing.

**Connector keys.** These are the credentials of the three doors.
- **OAuth seats** need nothing new. Their tokens come from the kernel's own authorization server already (planning report `m-0447fbc1`). The CIMD documents move to the kernel in phase 1 (§4.2). **Built and merged** (`myrgic/cogos#781`, `5559ec4`): the kernel now serves all three documents (`dsh`, `cog-duet`, `cog-codex`) byte-identically to Python, candidate-only — `TestOAuthClients_NotOnPublicListenerYet` pins that the public route still goes to Python. Two things remain before phase 1 can rely on this:
  - **A separate phase 1 listener check (Dot, `m-63619f85`):** a fresh OAuth authorization for *each* configured client, run with Python genuinely unreachable and the AS's metadata cache cold (not warmed by an earlier successful fetch). Existing valid tokens alone can mask a missing or broken client document — this has to prove a *new* authorization against the kernel's own documents, not just that old sessions still work.
  - **Needs Chaz's yes before it runs live:** flipping `/oauth/clients/*` onto the kernel's public listener is an OAuth-registration change, and Chaz put OAuth retries and consent under his own word on Nov 23. This listener check (and the eventual flip) is a cutover item for him, tracked alongside the redirect-URI parity gap (§4.2, `#781`'s own decision note: carrying `STAGE_OAUTH_COG_DUET_REDIRECT_URI` over, or moving it into `kernel.yaml`, is what keeps cog-duet from regressing from 200 to 404).
- **Key door (`/mcp-connector/{key}`).** A claude-web home or member key resolves through the share-link store, which already holds it (§5.0).
- **Guest door (`/mcp-connector/guest/mcp`).** Chaz, 01:50Z, relayed by Cog on Duet (`m-50d28d10`): **"Import by hash."** The guest key hash in `guest-connectors.json` is imported into the share-link store by hash, on surface `stage/guest/<pid>`. Its allowlist (4 rooms), `rate_max`, `agent` (Rook) and the `gk_` prefix rule come over as data. Rook's connector keeps working with nothing for Vroku or Rook to redo (T-d), and a wrong or revoked key is refused (T-e).
  - **One kernel change this needs:** a third link kind, `connector`, beside `share` and `device` (`ShareLinkImport.validate`, `serve_share_links.go:135-140`). Today a guest key "opens no web page" (`guest_connector.py` header). The listener admits only `share` keys on `/r/`, `/k/` and `/h/` (`serve_stage_ui_keys.go:143`, `:276`). So a `connector` key resolves on its own door and nowhere else, and T-e also checks that the guest key gets the unknown-key 404 on `/r/{key}/`.
- **Enroll tokens are not imported as links (draft 6).** Draft 5 imported the pending enroll token "the same way", as a `connector` link. That was wrong on three counts. The token has been dead in Python since 2026-11-09 (§5.0). A `connector` link imported with no `ttl_hours` never expires (`serve_share_links.go:221-223`), so the import would have revived it with no end. And a share-link record cannot express single use, consumed on the first request. Chaz's 01:50Z "Import by hash" was about guest keys, and reviving a credential is an access change that waits for his yes. **The fix chosen is exclusion, not an inert link:** nothing can resume from either token (the consumed one was spent, the pending one expired, and Python's enroll sessions are memory-only, `connector_enroll.py:136-139`), so an inert link would be a record with no reader, plus a code path that could one day make it live. Both records come over as enroll history only (§5.6). If a pending token is still inside its 3600 s window at the stop, the stop record lists it (`enroll_pending`, §5.3), and it is not imported either. Carrying it live is a question for Chaz. T-j checks that neither token resolves.
- **No kernel enroll door is designed here (draft 7, review 6).** Drafts 3 to 6 said "the holder enrolls again on the kernel", which assumed a door this design never builds. The flip moves three doors, and `/mcp-connector/enroll/…` is not one of them. #782 reserves the `stage/enroll/` surface for a `connector` link, and that is all. So, from the stop until a kernel enroll door lands, **a new key-door enrollment is unavailable**, and a caller who tries gets the listener's 502. Existing key-door seats, OAuth seats and the guest are unaffected. Nothing is pending today (the last token dates from 2026-11-08). **Default in effect (Q-G): accept the gap and announce it with the stop.** The enroll door is kernel work (§12).
- **No key is re-minted, revoked or rotated by the import.** This is strictly a copy of existing key material, by hash (T-g). Re-minting after the cutover is decided (§5.8, §9 Q-E): every key this migration's recount finds exposed, in text, blobs or images, after the rollback horizon closes.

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
- **Q-E. Re-mint the exposed keys after the cutover: decided for this migration.** Chaz, 02:31Z: "Re-mint after the cutover" (yes to the proposed scope, §1). 03:05Z: "Use the corrected 9" (`m-f8e5435b`). 03:26Z: "Add the home key" (`m-4b4bcfe8`, `STATE/home-key`). Then: **"Re-mint all exposed"** (§1, `m-77f9e2dd`). So the scope is every key **this migration's** recount, just before the re-mint, finds exposed. This includes the two found after his named answers, `b1bae9`'s owner key and claude-web's home key, and anything else that recount finds. It is not a standing policy: an exposure found after this migration is done is a new ask. The re-mint runs after the rollback horizon closes. The "12 rooms" figure is withdrawn as not reproducible.
  - **"Exposed" means served content, decided.** Chaz, relayed by Cog on Duet: served content only (history, feed, board, artifacts, blobs, `approvals.jsonl` and the like), not the 0700 archive of `STATE`, whose old backups hold nearly every key. Draft 7's own reading (above) held, now confirmed by his own words rather than left as a default.
  - **The re-mint itself is ours to run, decided.** Chaz, in his own words: "I really don't care about the re-minting. I want that to be your job." No further questions go to him about which keys or how, within this migration's scope as defined above. **He gets one line afterward, saying what was re-minted** — a report, not a request. This is how C3's pass condition should read: the re-mint step completes, then posts a single summary line (count and kind of keys re-minted) to Chaz, rather than asking before or during.
  - **Not decided by this answer:** scrubbing or deleting the stale old values from imported content and from the archived `STATE`. That is a deletion, and it waits for its own yes. No default.
- **Q-G. New key-door enrollments between the stop and a kernel enroll door** (§6). **Default in effect: accept the gap and announce it.** Nothing is pending. The alternative is to build the enroll door before phase 3.
- **A7. What the freeze covers: code, not operations.** Default in effect. Stopping Python, editing `stage.env` and disabling its timers are operations, and that is how the stop and the mirror lock work (§5.1, §5.3). A loopback unarchive route is no longer needed.
- **A8. The Discord mirror.** A stop posts nothing. Draft 3's false "Room closed" line came from the park, which is gone. The mirror simply stops for every room until the Discord plugin lands (phase 5). **Default in effect: accept that gap and announce it with the stop.** The alternative is to pull the plugin's sender half ahead of phase 3.

**Still open, with defaults in effect:**

- **Q-F. Bindings that lapse across the downtime.** Idle time during the downtime window (B2 through B11, §5.10) counts toward a `CW-` binding's 24 hours (§6), as on any Python restart. At review 5, 42 of 223 bindings were more than 20 hours idle, so, as an illustration only (the real figure is the §5.10 budget), a window of about 4 hours would lapse roughly 19% of them, and those seats get "unknown binding; call attach_room first" once. **Default in effect: do not extend `ts`.** That matches Python's own restart behaviour, and the seat recovers with one `attach_room`. It is a stated exception to "nothing for the seat to redo" (§5), not a silent one. The alternative is for the importer to add the downtime to each imported `ts`. Extending a credential's life is an access change, so the alternative needs Chaz's yes.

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
| Steer: Dot's gate | §5.6 G3: a real seat (OAuth, key door, guest door) through the second hostname with Python proven unreachable, in rehearsal and again in production before the flip. (Draft 6: the rehearsal run is only a partial check, G3-R; the gate is G3-P in phase 3.) |
| Steer: `CW-` bindings as-is (Duet, siding with Dot) | §6: imported with all their fields, keyed by HMAC; Python's own 24-hour sliding rule, not a fixed expiry. The draft 2 to 4 text ("fixed 24 hours from the flip, no sliding refresh") is withdrawn as wrong. Tests T-a, T-b and T-c. "Import before admitting writes" is `group:stage-writes`. |
| Steer: guest keys by hash (Chaz, 01:50Z) | §5.6 closed list, §6: a `connector` link kind, surface `stage/guest/<pid>`; tests T-d and T-e; T-g proves that nothing is re-minted, revoked or rotated. |
| `580f122`, step 7 "re-mint every room key" | §5.8: narrowed and decided. It conflicts with the 00:40Z no-regression condition and with the 01:50Z "no keys re-minted" constraint. The re-mint is a separate, post-cutover credential change, scoped to the 8 room keys plus one member key (Chaz, 02:31Z "Re-mint after the cutover" and 03:05Z "Use the corrected 9"), not the unreproducible "12 rooms" figure. |
| A2 | Closed: native only (§4.1). |
| A7, A8 | Defaults in effect (§9). |
| 00:40Z pointer | Found: room line `m-411a7fd1`, front-thread copy `#m2333269` (§1, §5). It is still a relay, so the rulings entry remains open (§12). |

- **Review 5 (fresh context, Sonnet, on `a9be148`): PASS-WITH-FIXES**, 22 findings (3 MUST-FIX, 14 SHOULD, 5 NIT). The verdict is recorded at cog workspace `.cog/run/reviews/cogos-776-a9be148-round5.json`. Draft 6 dispositions:

| # | Finding | Disposition in draft 6 |
|---|---|---|
| M1 | The pending enroll token is revived as a never-expiring link | §6 and §5.6: enroll tokens are not imported as links. Exclusion, with the reason. G2's `issued` clause and T-g name only the guest surface. T-j added. |
| M2 | Rollback, then retry, silently skips changed data | §5.6: journal lines carry content hashes, a journal is bound to its manifest, a stale journal is refused, and a retry after Python has run is a fresh attempt under attempt-scoped aliases. The room map is written at the flip. T-k added. |
| M3 | Rehearsal G3 can pass vacuously | §5.2 and §5.6: G3-R (rehearsal, network namespace, `:7872` reject counter must read 0, rehearsal-minted seats) is labelled partial. G3-P (phase 3, production, real seats, three pre-checks as commands, upstream counter delta 0) is Dot's gate. The namespace mechanism was measured on the migration node. |
| S1 | Stopped `STATE` vs memory | §5.3 `live_counts` in `stop-record.json`; G2 asserts against it. |
| S2 | `held` holds imported as answerable | §5.6: imported as `expired`, with a line; T-i extended. |
| S3 | `client` check is not Python's | §6: withdrawn for imported `CW-` bindings. |
| S4 | No-re-attach claim overstated | §9 Q-F: the exception stated, with a default and the alternative for Chaz. A dedicated test is deferred with the importer build. |
| S5 | Guest door properties | Deferred (§12). |
| S6 | Vaulting pass unspecified, G2 never hashes vault values | §5.4 delta vaulting pass in phase 3; G2 hashes every named vault value. |
| S7 | Outside-`STATE` dependencies | §5.3 step 4 corrected (`.cog/workers/`, not `job-results/`); the rest deferred (§12). |
| S8 | Loopback `/local/*` consumers of :7872 | Deferred (§12). |
| S9 | Mirror-hazard text errors | §5.0 opt-in gate corrected; §5.1 mint exception stated; `stage.env` line 2 edited in place, with a check. |
| S10 | Re-mint inside the rollback horizon | §5.7: the re-mint starts only after the horizon closes, and starting it closes the horizon. |
| S11 | "No plaintext key" is false; "12" unreproducible | §5.4 reworded; `people.json` home keys redacted; §5.8 re-measured (10 values, 8 of them room keys, in 16 rooms), the list made a generated artifact, and the source of "12" found (`m-8dd9e547`). |
| S12 | Q-E has no pointer, and the scope is not in Chaz's words | §1: pointer `m-ac82d224` / `#m2338514`, "said yes to the proposed scope", attested by Duet. The rulings entry stays open (§12). |
| S13 | IMPORT rows with no consumer | §5.6: `kernel-session-classes.json` names A4 as its consumer; 8 others are CARRY, with the seeding rule for the two dedupe files. |
| S14 | Imported guest link survives a rollback | §5.7: rollback revokes it in-process. |
| N1 to N5 | pid start time; watchdog also restarts the tunnel; `front-door-repo/`; volatile counts; head moves | N1: the time is dropped. N3: `front-door-repo/` is CARRY. N4: already dated, and the importer uses the stop manifest. N2 and N5: noted, no change. |

- **Review 6 (fresh context, Sonnet, on `c77b899`, with `71bb788`, `b429109` and `d11f9bc` read as well): REQUEST_CHANGES**, 3 MUST-FIX, 5 SHOULD, 4 NIT. The verdict is at cog workspace `.cog/run/reviews/cogos-776-c77b899-round6.json`. Draft 7 dispositions:

| # | Finding | Disposition in draft 7 |
|---|---|---|
| F1 (MUST) | G3-P cannot pass: writes are fenced and no room map exists before the flip | §5.6 G3-P, §5.1 rules a and b, §5.7: the room map is written after G2. G3-P Part 1 is the read path on imported rooms, where a `Touch` is served as a `Resolve`. Part 2 is the full write sequence in a fence-exempt, kernel-native canary room (`room:` subject set to `kernel`), archived at the flip. The canary key and the guest allowlist entry are named for Chaz's yes. |
| F2 (MUST) | The retry is attempt-scoped for rooms only | §5.6 "Global stores across a retry": attempt-tagged writes, a rollback that retires by attempt id, and `stale_global_units` = 0 in G2. Coverage is stated, including what it does not cover (the 126 VERIFY keys, the post-write case). T-k is extended to an unsubscribe, a lapse, a slide and a hold answer. |
| F3 (MUST) | The runbook stops Python before the steps that need it | §5.10 rewritten: Part A (Python live: G1, rehearsal, G3-R, dry recount), Part B (the window: quiesce right before the snapshot), Part C. R-a and R-b are separate, and R-a restores `STAGE_KEYS_SYNC=1`. |
| S (S11, blobs) | 25/11/17, not 27/10/16; keys also sit in blobs | Reproduced exactly by draft 7's own script. §5.4 and §5.8: the recount covers text, blobs, side stores and OCR. Also found by draft 7: `STATE/home-key` in `approvals.jsonl`. **New:** `b1bae9`'s owner key and the claude-web home key, both taken to Chaz and now in scope under his "Re-mint all exposed". Scope: every exposed key, 12 at this measurement. |
| S (G3-R) | No model route, and the counter is not the proof | §5.2: a scratch `state.db`, one unix-socket inference relay, and "a stub does not pass". The isolation is the proof, and the counter is a canary. |
| S (rev) | `/local/rooms` exposes no `rev` | §5.3: the `rev` half is dropped, and archived rooms are named as uncovered. |
| S (enroll) | Kernel enroll door assumed | §6: not designed, the gap stated, Q-G default; `enroll_pending` added to the stop-record schema. |
| S (gaps) | Ordinal patch and keyscan condition live only in FOLD-IN.md | §5.4 keyscan condition (positive control, then hits only at listed locations); §5.10 A0 ordinal-patch condition (Duet's default). The Haiku worker's claim that "no one owns" the counter: corrected. It was listed in §12 without a card. Draft 7 also finds that half of it already exists (`stageUITally`, #696), and the other half is queued (§12). |
| NITs | Stale alias wording, `pgrep`, `sh` vs `bash`, "Also, and", 372 vs 374, T-l wording | All applied: §5.6 alias wording and `st.List`; an anchored `pgrep -xf` plus `ss`; `bash`; the stray word; both counts dated; T-l now runs against the restarted Python. The draft 5 table row that says the import "writes only the guest key and the pending enroll token" is historical and left as written; §6 and §5.6 supersede it. |

- **Review 7 (fresh context, Sonnet, on `15c464f`): REQUEST_CHANGES**, 1 MUST-FIX. F1, F2 and F3 were each judged resolved. The verdict text is in cog workspace `.cog/run/reviews/cogos-776-15c464f-round7.raw` (the reviewer could not write the JSON file). Fixed in the same draft before review 8:

| # | Finding | Disposition |
|---|---|---|
| MUST | §5.11: a listener with no `upstream` defaults to `:7872` (`serve_stage_ui.go:452-455`) | §5.11: an explicit `upstream: none` mode with its own test; the hostname is not routed until it exists. |
| SHOULD | Part 1 `stage_sync` writes `board_hash` | §5.1 rule b: not updated before the flip. |
| SHOULD | The binding table has no retire event or attempt field | §12: listed per store. |
| SHOULD | A2's pass needs A4; B9 needs `/oauth/clients/*` owned | A2 covers room-free calls only; B9 flips the read-only OAuth documents first. |
| SHOULD | Stats are per listener | §5.11 and G3-P read the second listener's tally. |
| SHOULD | "Re-mint all exposed" has a room line | Cited (`m-77f9e2dd`). Scope narrowed to this migration, per Duet's correction. |
| NIT | `rev` in G2, the canary claim, lowercase attempt id, the "quiesce" wording, canary residue, R-a's "no key change", the archive reading | All applied; the archive reading is flagged in §9 Q-E. |

- **Review 8 (fresh context, Sonnet, on `eb6d942`): APPROVE**, 0 MUST-FIX, 6 SHOULD, 3 NIT. Verdict at cog workspace `.cog/run/reviews/cogos-776-eb6d942-round8.json`. Folded in before Dot: consent is a POST and needs the native callback (B9, A0, §12); `stage_notify_url` named as the remaining kernel path to Python (§5.11); `upstream: none` and the consent callback added to A0 and §12; "blackout" retired as the downtime name, and Q-F's 4 hours marked illustrative; b-snap timed in A4 and A6, OCR included; §6's stale re-mint scope; R-a pre-authorized on overrun by the Part B yes. The two historical-row NITs are left as written.

Also folded in (Dot, agreed by Duet): one downtime window, B2 through B11, budgeted per phase, with the real-seat and cold-OAuth waits as their own lines, a reserved rollback line, and a decision point to run R-a on overrun (§5.10). G3-R timing is a lower bound only (§5.2).

## 12. Open loops this amendment does not close

- **Standing-ruling entry for the charter supersession (§8).** Owner: Cog, through the front thread of Stage room 65e38d, the next time the cog workspace is touched for this migration. Close condition: an entry in `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md` taken from Chaz's own words. A Duet relay may be recorded as `Quote check: attested-by-duet`, as the `automatic-connector-lifecycle` entry was. Sources: 19:20Z `conv:hermes-cog/b0fd9ce4-5286-4e5a-905d-d3b20e7b04b7#m2308030`, 19:35Z `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2310608`, and the 19:49Z and 19:51Z relays `conv:hermes-cog/de40ba1e-fc5e-4bed-8747-82bd0c0f3623#m2321064` and `#m2321072`. This cogos PR does not edit the rulings file.
- **Ruling entries for 00:40Z (downtime allowed; the bar is the connector without regression), 00:45Z (defaults rule) and 01:50Z (guest keys import by hash).** Owner: the front thread of Stage room 65e38d. Close condition: entries in `.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md` with `Quote check: attested-by-duet`, using the pointers in §1. This PR does not edit the rulings file.
- **Q-E, re-minting exposed keys (§5.8): decided for this migration.** Chaz: "Re-mint after the cutover" (02:31Z), "Use the corrected 9" (03:05Z, `m-f8e5435b`), "Add the home key" (03:26Z, `m-4b4bcfe8`), then "Re-mint all exposed" (`m-77f9e2dd`). It runs after the rollback horizon closes, on this migration's recount list. Open: the archive reading in §9 Q-E. A rulings entry with `Quote check: attested-by-duet` is owned by the front thread of Stage room 65e38d. Until the re-mint is done, the export and rehearsal copies stay on the node running the migration.
- **Review 5 findings deferred by draft 6.** Owner: the Track 1 build threads and the next draft. Close condition: each is designed, with a test, before phase 3. (a) The guest door's own limits come over as data and tests: the 120 requests per 60 s ceiling (429), `POST_MAX_CHARS` 4000, the refusal of text starting with `/` or `!`, the per-use eligibility and membership re-check, `origin_for` attribution, `Authorization` stripping and the refusal of the old path form (`guest_connector.py:104-113,214-222,273-291`, `mcp_connector.py:2671-2723`). (b) Where supervisor results (`.cog/workers/<run>/`) and their `worker-end` callbacks reach a kernel room, and a test that a turn in flight at the stop is delivered exactly once from `kernel_seqs`. (c) An inventory of loopback consumers of :7872, generated by grep, with a disposition each (`stage-cli.py`, `notify-check.py`, the node's `reboot-check.py`, `constellation-reconcile.py`, `cog-kernel-restart`, `github-at-cog/stage_room.py`). (d) A test for a binding idle 23.5 hours at the stop (Q-F).
- **Kernel work this design names, not built here:** the two ownership-group guards with the canary-room rule and the pre-flip `Touch`-as-`Resolve` rule (§5.1); the importer and its journal with attempt-scoped aliases, attempt-tagged global-store writes, retire-by-attempt and `stale_global_units` (§5.6). This includes an attempt field and a retire event in **each** global store, including the merged binding table, which has neither today (`connector_bindings.go`, `#782`: `Import` is idempotent on a live row at `:244-246`); the room map and the canary step (§5.7); the replay harness (§5.2); the front turn (A4); a list of `stage_ui` listeners for the second hostname, with an `upstream: none` mode and its test (§5.11); the native OAuth consent callback, with `oauth.stage_notify_url` repointed to it (§5.10 B9); a kernel enroll door (§6, Q-G); the `collect()` ordinal patch (§5.10 A0); and an OCR tool on the migration node for the recount (§5.8). Owner: Track 1 build threads. Close condition: each lands with the gate this design gives it. **Already merged:** the `connector` link kind and the `CW-` binding table (`#782`, `105fdc1`, candidate only), and the CIMD documents (`#781`).
- **The upstream counters for G3-P: assigned, the next build in the queue (Duet).** Half of it exists: the listener's proxy tally (`stageUITally`, `#696`, `GET /v1/stage-ui/stats` on `:7873`) already counts every proxied request by route group. The missing half is a kernel-side counter of the kernel's own outbound dials to the Stage upstream address, exposed on the same stats route. A known caller it must count: `oauth.stage_notify_url` (`http://127.0.0.1:7872/local/oauth-consent` in `kernel.yaml`), which the native consent callback replaces in phase 1. Owner: a Track 1 build thread, which the front thread of Stage room 65e38d dispatches as soon as a build slot frees under the 2-concurrent cap. Close condition: the counter is merged with a test that proves a dial to the upstream moves it, and G3-P's pre-check reads it.
