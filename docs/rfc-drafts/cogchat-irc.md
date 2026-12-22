---
type: rfc-draft
title: "CogChat IRC adapter"
status: draft
---

# CogChat IRC adapter

**Status: Proposed for review.** This document does not implement or enable a feature.

**Proposal:** Expose the existing native Stage IRC pilot via the common CogChat contract, rather than reimplement the IRC wire protocol. Stage holds a scoped connector grant; the established IRC server provides history and delivery evidence. One authorized channel and one exact account are the first profile. Existing raw IRC stays private.

Parent contract: [CogChat](cogchat.md). Builds on the [Stage IRC relay draft](irc-stage-relay.md), [authenticated pilot](stage-irc-authenticated-pilot.md), and [RFC-0010](../rfcs/0010-owner-only-stage-irc-browser-pilot.md). Does not change IRC admission or hosting.

## Adapter contract

- **Binding:** server instance + exact channel + approved IRC account. Use the authenticated account tag for attribution when present; preserve nick as display only. Neither browser pairing nor reading a channel implies IRC post authority.

- **Read:** use negotiated [IRCv3 CHATHISTORY](https://ircv3.net/specs/extensions/chathistory), preserving server message IDs and timestamps when available. Verify the anchor before advancing. If the history capability, anchor, or retained history is missing, return an explicit gap or unsupported state. Never invent a durable cursor from a nick or wall-clock timestamp alone.

- **Write:** bind a stable request ID to exact account, channel and text, then publish through the adapter with the established size/format limits. A [labeled response](https://ircv3.net/specs/extensions/labeled-response) correlates a server response with the operation; a matching server echo with a message ID is positive message observation. A generic acknowledgment or socket write is not equivalent to echo, and neither is proof a person read it. For ambiguous outcomes, inspect authorized history before considering another action; no blind replay with a new ID.

- **Native differences:** no general thread/reply/edit parity. Only advertise a capability when both server and adapter can verify it. No raw IRC command execution through the common API.

## First proof and limits

Map the [existing browser pilot design](../rfcs/0010-owner-only-stage-irc-browser-pilot.md) onto CogChat. An independent peer sees one outbound matching the server ID, sends a unique inbound marker, and observes no duplicate after replay. Revoke access and verify the owner can no longer read or post. Add a history-gap fixture. An isolated round trip is not proof of live paired-device routing or scope. No new listens, grants, users or bridges from this RFC.
