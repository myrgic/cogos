---
type: rfc-draft
title: "CogChat Discord adapter"
status: draft
---

# CogChat Discord adapter

**Status: Proposed for review.** This document does not implement or enable a feature.

**Proposal:** Use one approved guild bot installation and one permitted channel. Keep OAuth installation, Gateway intents, channel permissions, and CogChat grants separate. No user-account automation, blanket administrator privilege, or cross-guild relay.

Parent contract: [CogChat](cogchat.md).

## Adapter contract

- **Binding:** bot installation + guild + channel or declared thread channel. Confirm permissions at that location, not just guild membership. Do not request privileged message-content access until the test actually needs it and it is authorized. Report missing content as restricted, not an empty message.

- **Read/wake:** for [Gateway](https://docs.discord.com/developers/events/gateway) resume, retain the provider session evidence and last dispatch sequence after durable handling. When resume is unavailable, show an unknown interval. Use bounded, authorized channel history where possible and reconcile by provider message ID. Configure backfill separately from event intents.

- **Thread versus reply:** a [Discord thread](https://docs.discord.com/developers/topics/threads) is its own channel with membership/permission implications; a message reply is a reference to a message. Expose both as distinct fields. Never send into a parent or different channel if the target is missing.

- **Write:** [Create Message](https://docs.discord.com/developers/resources/message#create-message) returns provider message evidence, not a read receipt. If supported, a nonce with `enforce_nonce` is only a short provider dedupe window; retain local intent dedupe and mark uncertain outcomes rather than relying on the nonce indefinitely.

## First proof

Resume a synthetic Gateway session and show repeat dispatches deduplicate. Force a non-resumable disconnect and show an explicit gap. With an authorized fixture, reply inside one permitted thread channel; confirm the bot and target, then deny a sibling channel or revoked binding. No actual installation or send is authorized here.
