---
type: rfc-draft
title: "CogChat Telegram adapter"
status: draft
---

# CogChat Telegram adapter

**Status: Proposed for review.** This document does not implement or enable a feature.

**Proposal:** Use the Telegram Bot API with one named bot and explicit private chat or test group authorization. Do not automate a user login. Start in one approved chat, with native forum topics only if the pilot requires them.

Parent contract: [CogChat](cogchat.md).

## Adapter contract

- **Binding:** bot identity + chat ID; optional forum topic is part of the destination, not the message it replies to. Preserve provider sender type when reported and do not infer human identity from a visible name. [Bot privacy settings](https://core.telegram.org/bots/faq#what-messages-will-my-bot-get) can limit visibility; do not request changing them merely to claim parity.

- **Read/wake:** choose one [Bot API update method](https://core.telegram.org/bots/api#getting-updates), webhook or polling; never configure both for the same bot. Verify webhook origin with the supported mechanism if selected. Advance polling past an update only after durable handling; dedupe by bot + update ID. Updates expire after Telegram’s documented retention window (at most 24 hours); missing updates are an unknown interval, not proof of silence. Do not promise arbitrary chat backfill through the Bot API.

- **Reply:** `message_thread_id` selects a topic; `reply_parameters` references a particular message. Keep both typed. Don't silently fall back to a general chat if its topic is unavailable.

- **Write:** [sendMessage](https://core.telegram.org/bots/api#sendmessage) returns a Message. Report provider acceptance using the chat and returned message ID, not human read or work acceptance. Local intent dedupe remains essential when the provider outcome is uncertain.

## First proof

Run a fixture that delivers an update twice and simulates downtime beyond retention. One logical event should remain; the gap must be visible. Send one fixture reply in a permitted topic, verify the returned chat/message ID and separate reply reference, and deny a different chat. No bot installation, permission changes or real send from this draft.
