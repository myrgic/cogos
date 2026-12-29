---
type: rfc-draft
title: "CogChat: one contract for protocol-native conversations"
status: draft
---

# CogChat: one contract for protocol-native conversations

**Status: Proposed for review.** This document does not implement or enable a feature.

**Proposed decision:** CogChat is one interface for conversations across IRC, Slack, Discord, and Telegram. CogOS owns the interface, policy, and receipts. Each adapter preserves its protocol’s identity, permissions, history, and delivery semantics. A shared interface does not make every conversation a Stage room, and it does not relay messages between services by default.

Prior art: [Slack and mail relay planes](relay-planes-slack-and-mail.md) defines the interim external surfaces as observable projections; [Stage IRC relay](irc-stage-relay.md) and [RFC-0010](../rfcs/0010-owner-only-stage-irc-browser-pilot.md) define the narrower IRC implementation and operator admission. This family extends the contracts rather than replacing or enabling them. A provider is the source of native event evidence, not the authority for CogOS access or for assertions about agent identity, human receipt, and task acceptance.

## The RFC family

CogChat defines the common contract. Its adapter RFCs define what each network can prove and do. [CogMail](cogmail.md) is a sibling: a durable addressed mailbox with delivery and acknowledgment, not another chat adapter. Reuse evidence and custody concepts across both, not their state machines.

- [IRC adapter RFC](cogchat-irc.md)

- [Slack adapter RFC](cogchat-slack.md)

- [Discord adapter RFC](cogchat-discord.md)

- [Telegram adapter RFC](cogchat-telegram.md)

## Architecture and ownership

**Stage UI / scoped MCP / local client → CogChat service → granted conversation binding → protocol adapter → provider.**

Stage supplies the operator identity and app surface. CogChat resolves real authority and chooses an adapter. The adapter owns credential handling, provider requests, cursor translation, and provenance. The provider remains canonical for its own conversation; CogOS owns the binding, normalized observations, outbound commitments, and what it can actually prove. Use the [native IRC pilot](../rfcs/0010-owner-only-stage-irc-browser-pilot.md) as the first vertical slice, not a dependency on a running external deployment for the contract.

## Contract, not a lowest common denominator

- **ConversationRef** = adapter + account/workspace/server + opaque provider conversation ID; thread/topic references are optional and typed. Human names are display only. Keep IDs namespaced; never merge two identities based on matching names.

- **Capability report:** `enabled`, `unsupported`, or `unverified` for each binding and operation. Core is discover authorized bindings, read/sync, and explicit send. Replies, threads, edits, deletion, reactions, and history depth depend on provider and credential. Do not emulate missing capabilities silently.

- **Observation:** retain source message/revision, native actor ID and actor kind when known, provider time and observed time, coverage/gap, and raw source references where safe. Cursor is per binding and opaque outside its adapter. Update current state per source and revision; a late snapshot must not overwrite fresher evidence.

- **Send:** authorize exact binding, sender identity, operation, body and reply target. Commit a local intent with stable request ID before provider I/O; same ID + same immutable intent reconciles, changed intent conflicts. Distinguish local accepted, provider accepted, correlated live echo/readback, and unknown. A peer reading a message or accepting work is a separate receipt. No automatic retry of unknown sends under a new ID.

- **Wake:** a bounded opaque hint to pull authorized events, not a copy of chat and not an assignment. Durable cursor sync remains the fallback. A late wake, duplicate webhook, or model restart cannot create duplicate work.

## Trust and isolation

On each operation intersect current Stage grant, adapter binding, provider permission and local policy. Reads and sends are separate. The app tile is discovery, not authority. Human, bot/app, and native seat remain distinguishable even when they share an owner. No caller-supplied credentials, actor spoofing, global chat catalog, or provider admin surface through the chat adapter. Approved commands and confirmation prompts live separately from chat data.

A common inbox can group links without crossing permission boundaries. **Cross-posting is a different product feature**, off by default: a separately approved route, both audiences verified, explicit attribution, receipt correlation and loop prevention. No automatic mirroring, backfill, cross-workspace content transfer or prompt execution. A message that asks an agent to do something is not authorization.

## Delivery plan and review gates

1. **IRC first:** map today’s private vertical slice to the shared contract. Test a real two-way exchange with an independent peer, replay without duplicate, denied access after revoke, and an explicit history gap. A fixture round trip is not proof of a live rollout on a paired device.

2. **Pick one hosted adapter:** Slack is the first candidate because it exercises a different native identity, threads and provider events. Start read-only in a fixture or expressly allowed test room; add one approved send only after denial and provenance tests pass. Do not delay IRC for this choice.

3. **Add Discord and Telegram** only once conformance tests can demonstrate what each adapter supports without making emulated features look native. Keep CogMail’s first implementation separate.

For every adapter: require an RFC with exact permission mapping, gap and replay behavior, current scope, and one operator acceptance test. Pin the reviewed revision and verify existing Stage capabilities remain unchanged. This draft opens no routes, installs no apps, and sends nothing.

## Open decisions

- Initial canonical binding shape: use the existing Stage binding registry as a source where appropriate, or add a dedicated registry with explicit lifecycle and aliases. **Recommendation:** reuse family conventions, keep mailbox and provider bindings visibly distinct.

- Whether to have a separate CogOS-native room adapter later. **Recommendation:** test the contract first against IRC and one hosted service; don't rebrand Stage rooms prematurely.

- Which hosted network gets the first real pilot and whether the first shared UI is read-only across multiple providers or one complete network at a time. **Recommendation:** one complete authorized adapter before fan-out.
