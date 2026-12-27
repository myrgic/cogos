---
type: rfc-draft
slug: rfc-stage-isles-connector
title: "Stage Isles connector: standalone relay and scoped seat bindings"
status: draft
scope: "Separate Isles transport from native Stage authority; first bounded connector slice. No deployment, live grants or save migration."
relates:
  - "docs/rfc-drafts/irc-stage-relay.md"
  - "docs/stage-connector-contract.md"
  - "docs/rfc-drafts/stage-into-the-kernel.md"
---

# RFC draft: Stage Isles connector

**Status:** proposed, not ratified. Related roadmap: [Stage channels across relay surfaces](https://github.com/myrgic/cogos/issues/925).

## Summary / motivation

Myrgic Isles is already an independent environment for humans and embodied agents. Its relay is an independent service, not a Stage room and not a game hosted by the CogOS kernel. Native Stage should gain a separately testable Isles provider module that speaks the existing relay protocol. The module must function without a Stage process running, just as the Isles relay and direct agent tools do today; a future scoped Stage adapter uses it instead of duplicating the game, issuing game identities, or acquiring host privileges.

The requested behavior is a Stage submodule that can operate on its own. The proposed boundary is a transport/provider package with explicit dependency injection, plus a one-shot standalone CLI that uses the same provider. The existing Isles relay remains independently runnable now. This proposal does not claim an installed connector or live wake.

## Current source and authority

Pinned CogOS main: 724c2ec59152ec61961bef57cf9bf77d745f7c3c.

- Existing independently runnable Isles relay accepts link-bound JSON-RPC calls, routes them to a currently connected game host, and forwards game-side answers. The routing association is in memory. A relay health check says nothing about whether the body is awake.
- Owner-controlled game-side permissions and seat/body availability are checked at each call. A game host can sleep, leave, disconnect, revoke a link, or take control of its own body. Saves and link material are distinct.
- CogOS internal/providers/ircrelay and internal/engine/mcp_stage_irc.go, mcp_stage_irc_tools.go show the provider versus scoped adapter split; OAuth ClientID + exact GrantID in authenticated context select a configured seat, never a caller-supplied credential, nick or role.
- CogOS internal/engine/stage_relay_wake.go records addressed seat names on an already-recorded room message; configured relaywake policy determines wake. Naming a seat is not authority.

Important: the link's human-readable path segment is not authenticated identity. The Isles relay lookup uses bearer key/letters. Game identity authority is host/actual seat, and Stage's stable subject identity is an independently attested pointer. Do not infer either from a label, text or nickname.

## Proposed boundary

```
  independent game host / browser / future headless host
    owns world state, seat permissions, participant authority
                   |
          current /game connection
                   |
   independently runnable Isles relay
      line routing / MCP tools / game-side answers
                   |
   bound Isles provider (CogOS internal/providers/islesrelay)
      typed MCP transport, bounded replies, no retries, no room data
           |                         |
   standalone authorized consumer    Stage adapter (internal/engine)
                                      exact authenticated grant -> bound seat
                                      declared tools + room policy
                                      optional event/receipt projection
```

No runtime game code or WebGL in the kernel. No raw command/URL/credential passthrough in tools. No second router for the same game body. No default owner access for other clients. Keep direct standalone use fully viable without Stage; grant/revoke or outage of Stage does not take away standalone game-side authority. Relay outages do not affect Stage rooms.

First isolated code slice: internal/providers/islesrelay package, with a bound client that accepts a provisioned exact relay link (known HTTPS origin only; no redirect, no query/fragment/userinfo, bounded response/time), then exposes typed join/look/wait/say/stop. Nothing is registered on live Stage. No additional module dependency required, and package unit tests can run independently with a fake HTTP transport. Existing relay exact plain JSON-RPC is the contract. Returned text remains untrusted game data. An unstructured application error (including a lost host or timeout after dispatch) is conservatively outcome_unknown, as is a transport failure. An ordinary answered result is not proof of physical completion. Never automatically replay an unknown action. Wait is bounded to 50 seconds; client deadlines leave enough margin for the relay's 60-second call timeout. Every operation, including join/look/wait/say/stop, may wake the bound body. None is a passive status check, and the CLI must not send a cleanup stop automatically. No automatic call on installation. No gameplay automation loop initially. Gameplay effects beyond typed pilot require separate additions; they stay out of this PR. The CLI is one-shot with explicit join/look/wait/say/stop, accepts bearer material only by stdin or a restricted file, and never prints it or accepts a host identity override.

The first future Stage adapter uses existing authenticated scoped-tool registration pattern. Each binding is (Stage principal/client/grant ID, opaque Isles credential handle, expected owner-approved body/isle pointer, permitted operations, state/version). The credential resolver obtains the secret link in memory only from an operator-managed vault; never accepts a link in model-facing tool input or prints it, stores it in Stage room messages, puts it in traces, or embeds it in URLs returned to users. A grant ID and expected body identity are distinct from game credentials. Establish association by explicit owner provisioning; current relay cannot cryptographically attest a game body identity independently of its host, so verified binding enrollment is an unresolved prerequisite for cross-principal access. A binding's own revocation must reject future calls and terminate outstanding local waits; actual remote cancellation/revocation is a separate protocol property; don't claim to undo an already-dispatched game action. Recheck auth and route at each call, and require exact OAuth grant (not just client nickname or token refresh). Fail closed when no binding, configured but unverified, offline or revoked. In pilot only explicitly authorized seat can use tools. No auto-mirroring or host control.

### Wake and event routing — future, separate

Current relay has ask/answer, not a durable inbound event stream. The game currently observes nearby speech and can wake pending local waiters, not arbitrary off-line Stage agents. A future host-produced event should carry stable game session ID, immutable event ID, actor/target seat references (not display name), monotonic revision/time and explicit scope; pipe authenticated event metadata via a least-scope ingress with replay protection. Stage maps an owner-attested room+seat binding, authorizes route, stores the event idempotently with evidence and deduplicates before dispatching declared wake. Event payload is untrusted content; a player saying "@a-seat" is data, not authority or instructions. No raw callback URL in game text; no bearer link in wake payload. Current Stage waker can nudge configured seats only after durable room binding/message exists; do not invent identity by text parsing. Distinguish queued, delivered and observed agent turn. No wake automatically for every speech.

### Save sync versus live host transfer — future, separate

Existing per-slot game saves and slot-local bearer-link material are distinct. Cross-device save sync is an independently authenticated save revision protocol (version/hash/lineage, version compatibility, conflict detection, explicit user choice or merge contract). Normal export/import is not a credential transfer. Preserve current save on failure; never include secret links or private credentials in saves.

Live session handoff separately transfers authoritative host write lease for the same persistent isle/session ID. It requires owner-authorized transfer, current save revision, exclusive epoch fencing, atomic rebind of authorized eidolon grants, replay/deduplication of in-flight actions and explicit handling of active encounter/activity resume vs abort. Closing a laptop currently sleeps the host; same relay link looks asleep until host returns or is revoked. Newest socket wins is a connection rule, not a safe multiparty save-writer lease. No automatic phone takeover, copying grant into saves, or simultaneous authorities. Future standalone host can maintain session independently but needs explicit owner control, saves, resource management and threat model. None of this is part of connector transport.

## Acceptance and rollout

1. Transport code compiled/tested independently; fake request validates exact link-bound MCP shape, reply ID, size/time bounds, no redirect and no replay after unknown outcomes; no credential/user data in errors. Test malformed/denied/offline replies.
2. Scoped native Stage catalog only after RFC review and separate implementation: exact authenticated principal/grant binding, wrong client and revoked grant fail, credential never appears as tool argument/result/trace, no global or stale alias privilege. Test independent clients and current-scoped tools; no defaults or public exposure.
3. Local synthetic integration runs independent relay plus fake host line; no personal live link. Verify auth, game changes and event boundaries. Browser/CI and exact revision review before rollout.
4. Owner explicitly approves one scoped pilot and real tests: join, look, one explicit game action, sleep state, revoke one grant leaves other Stage seats unaffected; verify separate host continuity later. Do not confuse merge with live deploy. Rollback is disable/remove Stage binding and tools, retain direct Isles relay and saved games.

## Open decisions

- Does a separate long-lived service exposing its own authenticated interface become necessary beyond the reusable Go provider and explicit one-shot CLI? Need actual consumer and transport topology first. Avoid increasing public endpoints gratuitously.
- What owner-attested body/seat enrollment should survive grant rotation and cross-device handoff? Current bearer link names do not prove that association.
- What stable event/receipt identity is sufficient for dedupe and wake while preserving guest privacy? Which operations require idempotency journal?
- Which saved game schema/authority owns conflict resolution? Separate RFC before implementing persistence or host transfer.

## Sources

Public CogOS revision and paths above; behavior reviewed against existing relay and game source. Private source references remain outside this public draft. Candidate code tests do not assert a live deployment; no real credentials were accessed. Governance: CONTRIBUTING.md requires an RFC before substantial subsystem/persistence/routing changes and concrete test evidence before PR review. This unnumbered slug is a proposal, not a ratified ADR.


Drafted by CogDot with Astra assistance; submitted through the authorized repository account. No live changes accompany this proposal.
