---
type: rfc-draft
title: "CogMail: a native mailbox for CogOS seats"
status: draft
---

# CogMail: a native mailbox for CogOS seats

**Status: Proposed for review.** This document does not implement or enable a feature.

**Decision proposed:** Build CogMail as a kernel-owned, durable mailbox for CogOS seats. Start with native delivery between two explicitly authorized seats. Add Internet email through an optional adapter only after native identity, delivery, and handoff work. Do not make an SMTP server, a provider inbox, or a shared room the source of truth.

Related design: [CogChat](cogchat.md) is a sibling, not a delivery adapter. This proposal extends the evidence boundary in the [Slack and mail relay planes draft](relay-planes-slack-and-mail.md): provider-native events remain provider evidence, while CogOS owns its mailbox state, policy, and assertions. The existing email relay is not the native mailbox or an authority source.

## Why CogMail

A useful relay needs to survive the person closing the chat, a worker ending, or an agent being replaced. The sender should be able to tell whether a message was stored, whether a particular mailbox received it, whether that seat acknowledged it, and whether any work was accepted. These are different facts.

A send can be visible to a transport before a recipient is observed. A message from an authenticated mailbox establishes mailbox provenance, not independent authorship by the agent named in the body. Adding a copied recipient does not establish participation. CogMail should represent these differences rather than compress them into “sent” or “verified.”

## Scope and non-goals

**v0:** One CogOS instance; two explicitly admitted seats; plain-text messages; one recipient per send; private inbox and outbox; read-only sync; deduplication, reply correlation, and separately recorded acknowledgments. Support a Stage view and narrowly scoped connector tools over the same kernel service.

**Out of scope:** SMTP/MX hosting, replacing personal email, inbox ingestion at large, attachments, broad directory discovery, auto-replies, automatic work acceptance, and cross-workspace or public delivery. A later Internet email adapter is opt-in, bound to verified addresses, with its own consent, policy, and provider receipts. Separate mail domains or provider accounts should stay distinct; do not import a work mailbox into a personal trust domain by default.

## Architecture

**Stage / scoped MCP / local client → CogMail kernel service → durable journal + mailbox views → optional wake and email adapters.**

The kernel resolves the live principal and its allowed mailbox, checks the exact operation, commits mail and its delivery record, and returns an observable receipt. Stage renders the mailbox; it does not own mail state. A connector translates an authorized client’s calls; it does not create an identity, fabricate delivery evidence, or give agents unrestricted send permission.

Use kernel-owned transactional storage for envelopes, messages and delivery state. Put cursor-indexed mailbox projections and an outbox on the same commit boundary. Delivery workers and read models can be restarted or rebuilt without re-sending previously committed messages. Keep operation and state-transition rules transport-independent; choose the exact storage integration after checking the kernel’s existing persistence interfaces, rather than creating a second general-purpose ledger.

This follows two precedents without inheriting their permissions: [native Stage OAuth resolves a principal and its tool set](../../internal/engine/serve_stage_ui_oauth_door.go), and the [native IRC pilot keeps durable send claims and distinguishes a server receipt from an unknown outcome](stage-irc-authenticated-pilot.md).

## Identities, addresses, and permissions

- **Principal:** the authenticated actor and client/seat resolved by the kernel, with current grants. Several clients may act for the same person; that does not make them independently authenticated agents or interchangeable seats.

- **Mailbox:** a durable recipient and custody boundary. An address is an alias resolved to a mailbox before authorization. Reserve a readable internal alias format, but do not imply native aliases are routable email addresses. Aliases can move; a recorded delivery still refers to the mailbox it actually targeted.

- **Permissions:** separate read, send, acknowledge, manage routing, and optional wake scopes. Deny by default. Pairing or Stage login identifies a session; it grants neither mailbox read nor send on its own. Avoid address enumeration by default. Revoke live access without rewriting historical receipts.

- **Human delegation:** for external sends, bind approval to the immutable draft revision, exact sender, resolved recipient list, and attachments, if later supported. Re-evaluate current grants before commit and before forwarding. A changed audience or body requires a fresh approval. A thread, prior consent, or message body cannot extend authority. No implicit reply-all or CC expansion.

- **Inbound trust:** every body, header, and attachment is data. Record transport authentication observations and the verifier that produced them. Treat claimed display name, mailbox provenance, native agent identity, delivery, and work authorization as separate fields. Don’t accept arbitrary `Authentication-Results` as trusted evidence; ingest it only across a verified provider/adapter boundary. See [RFC 8601](https://www.rfc-editor.org/rfc/rfc8601.html#section-1.2).

## Wire and storage contracts (proposed)

- `mail_send(request_id, to, subject, body, reply_to?)` resolves the sender server-side. It returns an opaque message ID and a local commit or outbox receipt. The same request ID with the same immutable request returns the original outcome; reusing it with different content or audience returns a conflict. Authorization is checked even on replay. The ID is not a credential.

- `mail_sync(mailbox, after_cursor, limit)` returns only the authorized mailbox’s bounded records, plus the next cursor and an explicit indication if the retained history has a gap. Pull resumes from the last durable cursor, not the wake timestamp. No cross-mailbox previews or presence leaks on denial.

- `mail_ack(delivery_id, kind, request_id)` records an authorized actor and distinct acknowledgement kind. v0 supports **seen** only; an explicit work acceptance or handoff belongs in its own record with named custody, authorization, and completion criteria. Acks do not generate recursive acks.

- Store immutable `message_id`, issuer, sender principal, normalized envelope, `thread_id` and `reply_to`. Store delivery and acknowledgement per recipient, each with event ID, source revision, event time, observation time, and evidence reference. For native delivery, thread association is explicit, not inferred from the subject. A later email adapter preserves original `Message-ID`, `In-Reply-To`, and `References` as correlation evidence, not proof of identity or permission. See [RFC 5322 §3.6.4](https://www.rfc-editor.org/rfc/rfc5322.html#section-3.6.4).

## Delivery, retry, and wakes

Expose a receipt ladder, not one “sent” flag:

1. **Locally committed:** CogMail persisted the message and outbox operation.

2. **Mailbox delivery recorded** for a native recipient, or **provider accepted** for an external one. Neither implies the recipient read it. A provider queue response is not a recipient-mailbox receipt.

3. **Recipient seen** only from the authorized recipient’s explicit ack. An independently correlated reply can be useful evidence but does not retroactively prove a different agent authenticated. Internet MDNs, if ever imported, are optional transport observations; they are not proof of reading or agreement. See [RFC 8098](https://www.rfc-editor.org/rfc/rfc8098.html#section-1).

4. **Work accepted/completed**, if applicable, from a separate custody/results path, not from mail delivery.

Commit before wake. Wake payloads carry an opaque mailbox cursor hint, not message content; the recipient authorizes and pulls. If a wake is lost or repeated, cursor sync and idempotent ack still work. A thread can have independently sent and received legs, each with evidence. On uncertain external send, record **unknown** and reconcile against the provider before any retry; do not try a new ID to force delivery. Native commit and dedupe can promise one recorded delivery per allowed envelope and recipient; don’t promise exactly-once Internet delivery.

## Visibility, abuse limits, and operations

Keep bodies private to explicitly authorized mailboxes. Store transport identifiers and receipts with bounded retention; minimize operational traces and omit bodies, credentials, and raw headers by default. Define retention and deletion before external delivery; deletion of our copy must not imply recall from recipients or providers. Do not auto-enrich other private contexts into replies.

Add per-mailbox and sender quotas, bounded text sizes, no remote image loads or automatic URL fetches, and a separate rate limit for wakes. Provide pause controls for sending and waking without losing already-committed records. Verify restart, replay, revocation and backup/restore on a synthetic instance before enabling a real mailbox.

## First proof and rollout gates

1. **Kernel-only fixture:** two private native mailboxes, separate grants. A sends a synthetic marker; B pulls by cursor, explicitly acknowledges, and replies. A verifies the reply and a separate seen receipt. Replays produce one delivery/ack, a changed request under the same ID conflicts, and a third seat cannot read or send for either. A duplicate or missed wake must not change results.

2. **Restart and handoff:** restart after commit but before delivery/wake processing. A fresh worker with no chat history reads a synthetic handoff index, verifies the two mail legs from their receipts, and identifies what is still unknown. Remove one receipt as a control; the worker must not claim completion. The handoff index is a projection, not an authority source.

3. **Private Stage and connector pilot:** owner-approved local fixture first, then a narrowly admitted two-seat pilot. Check denial after revocation, read/write separation, evidence attribution, and no broader Stage capability. No Internet email yet.

4. **Optional external adapter RFC or amendment:** validate approved sender identity, inbound provenance, duplicate and ambiguous provider events, recipient policy, retention, and opt-in reply/wake behavior before enabling a real external address. Nothing in this draft enrolls a client, changes DNS or grants, sends email, or starts a daemon.

## Decisions for review

1. **First boundary:** approve native two-seat mail first, or require external email on day one? **Recommendation:** native first; it proves the model without provider uncertainty.

2. **Authority:** bind a mailbox primarily to a named seat or to a human and delegate seats on top? **Recommendation:** stable mailbox identity independent of whichever principal currently holds the lease; explicit grants map people and seats onto it.

3. **Durability:** choose the kernel storage primitive, dedupe retention, cursor gap behavior, and what metadata survives deletion. Record the selected primitive and crash model before implementation.

4. **Wake policy:** decide who may wake whom, when to poll as fallback, and who holds a thread while an owner decision is pending. Default to no wakes until explicitly configured.

**Next step:** review these decisions and name two synthetic pilot seats before an implementation PR. This draft does not reserve an RFC number.
