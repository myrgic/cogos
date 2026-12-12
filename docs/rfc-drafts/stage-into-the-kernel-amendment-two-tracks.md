---
type: rfc-draft
slug: rfc-stage-into-the-kernel-amendment-two-tracks
title: "Amendment 1 to Stage into the kernel: connector first, UI as its own later track"
status: draft
amends: "docs/rfc-drafts/stage-into-the-kernel.md"   # sections 2 and 10, plus new open questions
scope: "Changes the definition of done and the phase order. No code or live config changes."
relates:
  - "docs/rfc-drafts/stage-connector-gap-list-2026-12-12.md"   # the evidence: Track 1 and Track 2 gap lists
  - "docs/migrations/stage-into-the-kernel-step-log.md"
author: "Cog work thread b-497715 (Opus), 2026-12-12"
---

# Amendment 1: connector first, UI as its own later track

> Unreviewed draft. It changes §2 (definition of done) and §10 (phase order) of the RFC and adds open questions to §13. Where this amendment and the RFC disagree, this amendment is the one under review. The tool-by-tool evidence is in the companion file `stage-connector-gap-list-2026-12-12.md` and is not repeated here.

## 1. What Chaz said

Both quotes are Chaz's words, relayed via Cog on Duet on 2026-12-12. They were relayed, not countersigned.

> 19:20Z: "I want to have the connector become the full-featured core of the whole apparatus, and the default UI to be only one way of configuring it."

> 19:35Z: "I think it should probably move into the kernel's UI, but I think maybe that is a separate thing from moving the connector over there. ... the main thing is like to get rid of Stage Python, which currently is the UI and the connector. We need to replicate both the UI and the connector. And the first most important thing is the connector itself. And then we honestly don't even need a UI at first because we already can just use the existing interfaces that we already have the connector attached to."

> 19:42Z, on the earlier stage-python parity builds: "Fold it in."

## 2. Was this already written down?

The principle was not written down as a definition of done anywhere I searched: this RFC, the cogos ADRs (`docs/adrs/`), the cog workspace ADRs and RFCs (`architecture/`), the standing rulings (`.cog/mem/semantic/rulings/chaz-standing-rulings.cog.md`), the insights, and `cog memory search`. The closest precedents are:

| Where | What it says | Why it is not this principle |
|---|---|---|
| Cog workspace `architecture/adrs/ADR-identity-notary-and-connector-projection.cog.md` (ADR 122, draft, 2026-11-28), Context, last paragraph | "Chaz's steer (2026-11-28): the Stage connector protocol is the universal interface for the Stage, and everything is to be wired through it." | Same direction, but it is used only to put identity at the connector first. It sets no parity rule or definition of done. |
| Chaz, 2026-11-29 ("design north star", in Cog's user profile): "any interface for everything" | every surface is a complete window onto the same Cog | A product principle. It sets no migration gate. |
| Cog workspace `.cog/mem/semantic/projects/stage-v2-phase-zero-charter.cog.md` (2026-12-03), and its report `.cog/mem/working/2026-12-03-connector-first-class-phase-zero.md` §5 | the "connector as first-class" campaign | It recommended keeping the connector inside stage-python as a package. That was a recommendation, not adopted, and Chaz's words above supersede it. |
| This RFC §2 and §9: "One connector. Stage tools and UI tools share the kernel's one `/mcp`." | one endpoint | One endpoint is not the same as parity. Nothing in the RFC says the UI may not keep paths the connector lacks. |

So this amendment adds the principle; it does not restate one.

## 3. New definition of done (replaces the RFC's §2 headline)

**Done means Python gone, reached through two tracks:**

- **Track 1, the connector, comes first.** Everything a person or seat can do on the Stage today can be done through the kernel's `/mcp` stage tool set, through the same kernel API any UI will use. Nothing is left that only a UI path can do, except the Held list (§5). The existing connector clients (Claude, ChatGPT, the Duet seats, Hermes over ACP) are the interface during Track 1. No UI work blocks it.
- **Track 2, the UI, comes later.** The Stage's screens move onto the kernel's UI server and consume the same API as the connector. Its shape is open (§7 A1).
- **stage-python retires only when both tracks are done.** RFC phase 5 is unchanged in content.

The rule behind both tracks: **a slice that adds a capability lands it in the kernel API and on the connector first. A UI consumes that API and never gets a parallel path.** Held items (§5) are the only capabilities a UI may have that the connector never gets.

## 4. Phase order: separate tracks, not connector-first inside each phase

**The call: split the work into two tracks with their own phases, and pull the RFC's phase 4 connector flip ahead of the room moves.** Doing connector-equivalents before UI-equivalents *inside* each existing phase does not work, for three reasons I checked:

1. **stage-python is frozen** (step log Entry 1, Chaz 17:48Z). During the overlap the Python UI cannot be changed to read a kernel API. Inside one phase there is no "UI half" that could follow the connector half; a UI port only exists once Track 2 exists. Kernel-first boards and runs are the exception, because they are flag flips (`STAGE_BOARD_KERNEL`, `STAGE_RUNS_KERNEL`) that already exist in the frozen code.
2. **The pad socket hub is the largest port** (RFC §13 Q1). It is pure UI. In RFC phase 3 it sits in front of every room move, so leaving it there makes the connector wait on the UI, which is the reverse of what Chaz asked for.
3. **The connector door can move before the room state does.** The listener already proxies to Python. A kernel `/mcp` that serves the tools it owns and forwards the rest to Python, by the room ownership record (built, `serve_stage_ownership.go`, #768), keeps one writer per room. Every seat is on the kernel from then on. The forwarded call carries the caller's own bearer token or key, so Python's gate still sees the real seat (ADR 122 attribution survives).

New order. "Was" names the RFC phase each piece comes from.

| Phase | Track | Work | Was | Exit gate |
|---|---|---|---|---|
| 0. Get ready | both | **Unchanged.** HCL declaration, one restarter, keys import and slice 0.1 stay exactly as in the RFC. | 0 | As in the RFC |
| 1. Connector shadow | 1 | Wire per-caller scoping: a listener route that calls `WithMCPToolSet` with the set chosen from the *resolved principal*. No caller does this at `645b7e8`; the set exists (`mcp_tool_sets.go:55-61`) but nothing reaches it. Add the multi-host guard. Fill the stage set with a forwarding entry for every one of the 29 connector tools (not 28, see gap list T1 #15), plus the MCP Events methods. Run it on the second hostname. Do the token continuity check here rather than in phase 4. Replay every tool against both servers. | 1 (minus pad test), 4 (token check) | Replay matches field by field. The catalog listed as each kind of caller shows no operator tool. A token held by a real seat introspects. |
| 2. Connector door flip | 1 | `/mcp` and `/mcp-connector/{key}` become kernel-owned. Each tool is answered natively for kernel-owned subjects and forwarded for Python-owned ones. Connector bindings (gap list T1 #3) move to a kernel store, because RFC §8 has no row for them. | 4 (flip), pulled ahead | Every seat's connector works unchanged. No external caller sees an operator tool. `events/subscribe` keeps working. |
| 3. Native connector tools, by family | 1 | In order: memory and node (the Kernel-4 aliases plus shape adapters); inference proxy with JevLab's calls (row 27); boards kernel-first, then the kernel as reader, plus board boot import (row 21); work as runs (rows 6, 7, 8); then the Gap and New families from the gap list, each with its inherited constraints (gap list T1, "Inherited constraints"). Track-neutral loops ride here for scheduling only: model catalog (15, 16), usage warnings (13), repo board view (19). | 2 (inference, boards, loops), 3 (runs) | Each tool is native, and its replay against the forwarded version matches. |
| 4. Room state onto the kernel, one at a time | 1 | History import; the ownership flip; **the room's front-turn runtime on kernel managed sessions** (new, see below); approvals with hold and YOLO expiry, *projected* to the connector but not granted (rows 3, 4); session lifecycle (9, 17); needs-you inbox as `list_pending`'s source. | 3 (minus screens) | Count and last-id checks pass. Fail-safe tests for rows 3, 4, 9 and 17 pass. Reverse export is rehearsed. |
| U1. Static UI and apps | 2 | Static UI, avatar packs, MonEngine, energy (as a UI artifact), oracles, Oscine and studio bridges (rows 23, 24), OAuth consent page and CIMD documents, pairing and devices pages. | 2 (UI groups) | Each group is owned with no 502s for a quiet stretch. |
| U2. Room screens | 2 | Pad socket hub, presence, heartbeat and pointer check (row 11), push, and the pad-socket conformance test with a forced reconnect. | 1 (pad test), 3 (screens) | The client is seen reconnecting. Every Track 1 tool the screen uses goes through the same kernel API. |
| U3. Paired surfaces and Home | 2 | The paired-device answer surface for approvals and pending items (Held from the connector, so only a UI can carry it); Home last. | 3 (Home) | Every room, Home included, is on the kernel. |
| 5. Retire Python | both | Unchanged: voice and ear to mod3, Discord into the plugin (rows 1, 14), retire rows 2, 5, 10, 12 and 18. | 5 | Nothing routes to :7872. |

Track 2 can start any time after phase 0, and nothing in Track 1 waits on it. One known coupling is named in §7 A3: a room that needs paired-device approvals cannot flip in phase 4 until U3 exists, because the answer is Held off the connector.

**Something the RFC is missing, which phase 4 needs:** the room's front turn. Today `post_message` calls `Room.submit` (`rooms.py:1123`), and Python then runs Cog's turn over ACP or kernel managed sessions and streams the reply into the room's history. That turn loop is neither UI nor a connector tool. For a kernel-owned room the kernel has to run it, or `post_message` writes a line that nobody answers. RFC §7's 28 loops do not list it, because it runs per request, not as a background loop.

## 5. Held: off the connector for every client, permanently

This is a deliberate exclusion, not a gap. Pairing and devices; approvals at the grant level; answering a pending item from elsewhere; edit mode; secret reveal; member add, role and rekey; the device-local surfaces (presence socket, heard band, push-subscribe, app rooms and app pages); and the operator `cog_*` tools, which live on a separate catalog. Over ACP, `session/request_permission` is relayed only to the already-paired surface. No agent approves another agent.

The set is chosen from the resolved principal and never from caller input. An unknown set gets zero tools. The fail-closed half is in code (`scopedLocked`, `mcp_tool_sets.go:188-200`). The "chosen from the principal" half is only documented until phase 1 adds the caller.

**Forward pointer:** approvals may be *projected* (shown as having happened, with their state) without projecting the grant. Duet is bringing a design for this. Phase 4's approvals work waits for it, and this amendment does not reconstruct it.

## 6. Connections flagged, not resolved

- **Declarations family and slice 0.1.** The target map's Declarations family (`read_declaration`, `declare`, `commit`, `reconcile`, plus a workflow subset whose shape is open) would make node declarations first-class kernel MCP tools. That is supporting evidence for the kernel reading its own node declaration natively in Go, which b-873cc4 is testing. Where slice 0.1 lives is b-873cc4's call.
- **Prior parity builds.** Following "Fold it in", their findings are constraints on the kernel versions (gap list, "Inherited constraints"). None of their code is merged into frozen stage-python, and nothing there needs further action.

## 7. Open questions added to §13

Chaz decides these. Where a slice waits on one, it is named.

- **A1. Does stage-ui feed the kernel's UI server, or stay a separate client of the kernel API?** Open, and not decided here. It blocks the *shape* of U1 to U3, not their order, and no Track 1 slice waits on it.
- **A2. Forward or native-only for Python-owned rooms.** Phase 2 as written forwards to Python. The alternative is that kernel tools serve only kernel-owned rooms, and the door flips once every room is on the kernel, which pushes phase 2 behind phase 4. Recommendation: forward. Blocks phase 2.
- **A3. Approvals for a kernel-owned room before U3.** Answers are Held off the connector, so a room that raises approvals has no answer surface until U3. Options: keep those rooms on Python until U3, or build U3's paired answer surface early, ahead of the rest of Track 2. Blocks phase 4 for any room that needs approvals.
- **A4. Who owns the room front-turn runtime on the kernel** (§4)? Close to RFC Q4. Blocks phase 4.
- **A5. Conversations: which store is the truth?** Stage's `list_sessions` reads Hermes `state.db` (`stage.py:888`); the kernel's `cog_list_conversations` reads the observatory index. The target map aliases them, but they differ (gap list T1 #18). Blocks the native `list_conversations` and `read_conversation` in phase 3.
- **A6. `subscribe_events` as a tool, the existing `events/*` methods, or both?** Survey: both, because the methods are part of the frozen contract (gap list T1 #51). Blocks the Events family in phase 3.

How the RFC's own §13 questions fall under this order: Q1 to Q3 (pad hub, presence, pad events) now affect only Track 2 (U2). Q4 (session lifecycle) blocks phase 4. Q5 (needs-you source) blocks the widening of `list_pending` and the inbox work in phase 4. Q6 (Discord) is phase 5. Q7 (second hostname and one connector) blocks phase 1. Q8 (ownership record) is built (#768); its caching rule blocks phase 2's per-room forwarding. Q9 (per-caller scoping) is answered by the code: one `*mcp.Server` per named set (`mcp_tool_sets.go`). Q10 (live-line reconciliation) is overtaken by the freeze at `611027f`.

**Numbering caveat.** The relayed target map refers to its own open questions 1 to 8 and says question 7 ("the orphaned Python parity builds") is answered by "Fold it in". I have not seen that list. In this RFC's §13, question 7 is the second-hostname question, which is still open. The two numberings are different lists and should not be merged.

## 8. Evidence

`docs/rfc-drafts/stage-connector-gap-list-2026-12-12.md`, measured at stage-python `611027f` and cogos `645b7e8`:

- **Track 1:** 52 rows in 10 families, plus the Held list, the inherited review constraints, and a reconciliation table against the prior 30-name list. It marks 13 disagreements with the map and the prior list and 5 findings neither had.
- **Track 2:** all 118 distinct routes (64 UI-only, 12 partial), 34 pad-socket message types and 13 home API values, each with `file:line` on both sides.
