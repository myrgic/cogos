---
type: rfc-draft
title: "Relay planes: Slack and mail as declared observable planes"
status: draft
relates:
  - "myrgic/cogos#825"   # Slack plane
  - "myrgic/cogos#826"   # mail plane
scope: "Spec for the INTERIM(declared-observables) Slack and mail planes and what replaces them"
---

# Relay planes: Slack and mail as declared observable planes

## 1. Rulings this spec builds to

Chaz, Dec 15 2026:

- "we should treat slack explicitly as a projection surface and not a source of truth"
- "think of slack like a declared observable plane"
- "registry for now is fine, just make sure that there's a mark"
- "Approval should be a type, not a prose" (standing design stance)

Everything below that is not a quote is design, open to change.

## 2. What a relay plane is

A relay plane is an outside surface (a Slack workspace, a mailbox) that the
kernel observes and projects into. It is never the record.

- **Record first.** Every inbound observation is written to the kernel ledger
  before it is acknowledged to the surface. Every outbound send is written as
  `<plane>.message.sending` before the surface is called, and as `.sent` or
  `.failed` after. If the first record fails, nothing is sent.
- **Provenance.** Each record carries its plane, its sender as the surface
  names it, and `verified`, which is true only for the kernel's own identity
  on that surface. A seat named inside a message (the `cog-relay: 1`
  envelope) is a claim. Outbound records carry the caller's verified grant
  (`grant_id`, `surface`, `actor`). The HTTP routes refuse to send when no
  caller resolver is installed, and refuse with 403 when the resolver finds
  no verified grant on the request, so every send over HTTP names who
  asked; only a send from code inside the kernel is recorded with
  `"caller": {"kind": "in-process"}`.
- **No authority.** Nothing that arrives on a plane approves anything. A Slack
  button press is recorded as `slack.action.received` with
  `"authority": "none"`. Approvals stay typed and are answered only on the
  owner's paired device.
- **Declared scope.** Only declared channels are observed or posted to, and
  only declared recipients are mailed.
- **Secrets.** The vault is the holder. A plane's tokens reach the kernel
  in one of two ways, and never appear in argv, logs, records or errors:
  - an environment variable rendered at service start, read once at package
    init and unset (this wins when set);
  - otherwise the plane reads the vault item its yaml names
    (`bot_token_item`, `app_token_item`, `password_item`) through the node's
    vault CLI, `scripts/cog-vault.py get <item>`, which unlocks from the node
    identity, so the kernel holds no vault token. Which items a plane may
    name is fixed in its code, not its yaml: the Slack plane only `slack/*`,
    the mail plane only `cog-gmail-*`. The shared reader
    (`internal/providers/vaultitem`) enforces the prefix itself, on every
    read, whoever calls it. If the read fails the plane runs without that
    secret (it fails closed: no listener, sends refused) and tries again
    after two minutes. The read holds no lock while the CLI runs, is
    detached from the caller's cancellation (so a client that hangs up does
    not count as a failure), and is bounded by its own timeout. The CLI's
    stderr is never passed on: a failure is reported as one of a fixed set
    of messages (item not found, no secret field, vault unlock failed,
    timed out, exited N).
  The second way means a new plane needs no new line in the node's
  env-render script, which today can only be changed by an edit the owner
  approves. It does not widen what the kernel process could already read as
  its own user; the per-plane prefix guards against a yaml naming another
  plane's item.

## 3. Replay and dedupe (Slack)

- A message is named by channel + `ts`, its `dedupe_key`. A reaction is
  named by its Slack event id; one that arrives with no event id is named by
  channel, item `ts`, user, reaction and `event_ts`.
- The kernel record decides what was recorded. Before the listener first
  connects, the plane reads its own `slack.message.received` and
  `slack.reaction.received` records of the last seven days back from the
  ledger, marks each message (channel + `ts`) and each Slack event id seen,
  and sets each channel's cursor to the newest message recorded there. It
  reads every kernel session to its end and keeps the newest 20,000 records
  of each type; the cursors and freezes come from those, and the newest
  2048 of their dedupe keys are kept. A
  Slack retry, of a message or a reaction, or a history page carrying
  something already recorded is skipped, across kernel restarts.
- `.cog/run/slack-relay/state.json` saves that read between restarts: the
  cursors and the last 2048 keys. It is written by one background writer
  that always writes the newest state, never under the message lock. If it
  is lost, the rebuild from the ledger restores it. If the ledger read
  fails, the plane records a `replay-rebuild-failed` listener state, retries
  on each reconcile tick, and starts anyway, and a consumer can collapse
  any repeat by `dedupe_key`.
- On every (re)connect the plane reads `conversations.history` after each
  channel's cursor and records what it missed, oldest first, with
  `"via": "history"`. Live records carry `"via": "socket"`. A channel the
  plane has never seen starts at the hello less one minute. The cursors are
  frozen at the hello, before the next frame is handled: a live message
  that arrives during the fill does not move its channel's cursor, and the
  cursor moves only when every fill running on that channel has finished
  and the last one succeeded. After a failed fill the next connect starts
  from the same place again.
- Each fill ends in a `slack.listener.state` record, `gap-filled` or
  `gap-fill-failed`, naming the channel, `from`, `upto`, how many messages
  it recorded and whether it stopped at the page limit (ten pages of 200,
  `truncated`). The freeze is kept in `state.json` and in these records, so
  a gap that was not filled survives a restart: the rebuild from the ledger
  takes each channel's newest fill outcome, and a failure freezes the
  channel at its `from` again, ahead of the newer live messages that would
  otherwise have moved the cursor past it.
- Known gap: `conversations.history` returns top-level messages only, so
  thread replies sent while the kernel was down are not recovered.

## 4. What is INTERIM

Until declared observables have kernel code (the declared-observables spec,
`.cog/conf/spec/rfc/declared-observables.cog.md` in the workspace):

- each plane is a reconcile provider registered in the provider registry;
- each plane's declaration is a file, `.cog/config/slack-relay.yaml` and
  `.cog/config/mail-relay.yaml`;
- the routes are mounted from `internal/providers/all`.

Every such place carries an `INTERIM(declared-observables)` marker that names
the declared-observables spec, and this file as the plane's design. When declared observables land, the planes move there and the
markers go.

## 5. Out of scope

- Reading mail (IMAP) and acting on replies.
- Wake consumers that act on recorded messages.
- Thread-reply gap fill.
