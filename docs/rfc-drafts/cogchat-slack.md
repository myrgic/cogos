---
type: rfc-draft
title: "CogChat Slack adapter"
status: draft
---

# CogChat Slack adapter

**Status: Proposed for review.** This document does not implement or enable a feature.

**Proposal:** Use a dedicated Slack app installation on one approved workspace and test channel. Start read-only. Add a single approved bot post only after the scope and attribution checks pass. Do not impersonate the user or discover all workspace rooms.

Parent contract: [CogChat](cogchat.md). Extends the observation-only [Slack and mail relay planes draft](relay-planes-slack-and-mail.md); it does not replace a working deployment or make a Slack event an authorization grant.

## Adapter contract

- **Binding:** workspace/team + app installation + channel; actor from Slack, not guessed from a display name. Enforce local channel scope even where the provider installation could see more. Collect only the minimum installed permissions for this pilot; private channels and replies require separate validation under the actual token type and membership.

- **Read/wake:** ingest only authorized [Events API](https://docs.slack.dev/apis/events-api/) types. Verify provider provenance before committing, deduplicate `event_id` in the installation context, and treat a retry as the same event. A pagination cursor from [conversation history](https://docs.slack.dev/reference/methods/conversations.history/) is not a replay watermark. Backfill bounded gaps if permitted; otherwise show incomplete coverage. Channel and timestamp identify provider message observations.

- **Threads:** channel is the conversation; root `thread_ts` and message timestamp are separate. Normalize an explicit reply target without silently turning replies into new top-level posts. Verify history and replies access independently if that feature is enabled.

- **Write:** send through [chat.postMessage](https://docs.slack.dev/reference/methods/chat.postMessage/) on the one bound channel using its installed identity. Return channel + `ts` from successful provider acceptance, not human receipt. Use local intent dedupe and reconcile unknown outcomes; rate limit rather than retry blindly.

## First proof

Deliver the same event twice, show one CogChat message, then reply to the authorized root thread. Verify Slack displays the installed actor and native reply, the returned provider ID matches the transcript, the neighboring channel is denied, and a stale cursor is marked incomplete. No installation, external posts, workspace-wide access or cross-provider routing are authorized by this draft.
