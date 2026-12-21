# Owner-only IRC browser admission

**Pilot candidate, not deployed.** This follows the owner-only relay in #842
and the read-only front door in #843. The candidate implements temporary
browser consent and its native consumer together (see the last section).
The durable lifecycle below remains a proposal.

## Why a new narrow record

Three checks answer different questions:

| Existing component | What it currently establishes | What it does not establish |
| --- | --- | --- |
| `stage_dev` and the native owner-device verifier | This browser holds a live credential for a trusted owner screen. | It may read or post in IRC. |
| Configured Stage Web OAuth grant, native OAuth door, and pilot seat binding | The specified Stage Web client grant maps to the configured IRC account and channel. | Another browser is allowed to use that account. |
| Native command approval broker | The owner answered a specific held operation. | A durable app session with independent expiry and revocation. |

A phone's device credential is not the Stage Web OAuth credential. A share
link is not an app entitlement and a generic identity grant is a separate
bearer credential; neither should be made an IRC browser session. OAuth
grant storage already models client consent and its expiry, but its
approver-grant dependency is specifically connector elicitation, not the
app permission proposed here. Do not silently reuse that meaning. The
pilot Stage Web renderer has a separate private gate and local sign-in;
the native browser route does not currently have the renderer or relay as
a guarded capability.

## Implement the consumer before publishing the grant

1. Add an opt-in, narrow **native browser IRC backend** with read and send
   over the same configured owner-only IRC adapter as the MCP tools. Today
   `registerStageIRCTools` has the relay provider in a closure. Give the native
   handler an explicit dependency on that provider when available. Do not
   manufacture an MCP session or impersonate the OAuth caller in context,
   duplicate the IRC login or journal, proxy arbitrary renderer paths, or
   expose any backend credentials to the browser. Keep raw IRC private.
2. Require the exact configured live Stage Web OAuth grant as an upstream
   policy dependency in this pilot. Check its client, actor, resource and
   connector scope and the continued trust/liveness of its approving
   device, independently of the visiting phone. Resolve the grant by the
   configured ID, not by the latest grant, token age or client name alone.
   Loss or replacement of that grant disables browser access; a replacement
   must be explicitly bound and approved. This does not create a browser
   OAuth token or assume that an OAuth access token never rotates.
3. Persist one **server-side IRC admission** for the exact pair of owner
   device link ID and configured relay grant ID, plus fixed app/channel
   (`irc`, `#myrgic`), permissions (read and post only), issued time,
   expiry and audit ID. No new bearer. For a single-node pilot, use a
   dedicated, bounded, replayable record store (follow the existing
   fail-closed ledger patterns). State writes succeed before any success
   page is sent. A bad replay or unavailable store disables the app; never
   consider pairing a fallback approval. Until restart behavior is designed
   and tested, fail closed rather than promising persistence. Provide an
   owner-side explicit revoke (“Disconnect this screen”) before rollout;
   revoking IRC here must never unpair the phone or revoke its other apps.
4. Make the owner-facing card visible on `GET /irc` only if the backend,
   grant and admission store can enforce the decision. No approval on GET.
   The card names the fixed channel, read/post scope, expiry and how to
   revoke. Approval and revocation are explicit same-origin POSTs: require
   exact configured HTTPS origin, reject a contradictory fetch-site header,
   JSON-only, a short-lived server-issued purpose-bound CSRF challenge
   scoped to the device, action, channel and exact relay binding, plus a
   live device/relay recheck before commit. Use the existing native page
   security conventions; do not send this challenge or any credential in a
   URL. No request field chooses identity, relay grant or channel scope.
5. Use the **same** joint admission check on the authenticated app entry,
   the `/irc` view, and every read, post and history continuation. Initially
   prefer bounded polling so a revoked screen does not keep a long-lived
   stream. Use the existing server-authored message IDs and send journal;
   no automatic replay after an unknown outcome. The anonymous root stays
   byte-identical to the static landing page and private responses are
   no-store. Keep Stage approvals, sign-in consent, rooms and tools
   unchanged.

## Required checks before the first live test

- Synthetic owners A and B: A's approval does not admit B; approval,
  revocation, expired challenge, wrong origin and missing paired cookie have
  explicit tests. Never use live credentials for this gate.
- Unpaired/expired/revoked device, revoked/expired admission, missing or
  replaced relay grant, corrupt state or disabled service never unlock a
  view, app listing or IRC operation. A revoked admission cannot be
  resurrected by replay or a node restart. Existing Stage rights remain
  unchanged. No new entitlements from HTTP Basic or browser display names.
- Assert the browser path cannot reach a different IRC channel, Stage
  tools, or a renderer endpoint outside the application. Keep this testing
  in the isolated fixture.
- After review and separate rollout approval: Chaz opens the Stage URL on
  his paired phone, approves this one app, then sees IRC on Stage home.
  With a separately authorized direct IRC peer, send a unique line from
  the phone, record the server Message ID announced through IRC, and send
  another unique line from the peer; verify both are observed once in Stage
  under the correct identities. A transport delivery response alone isn't
  proof of the round trip. Turn off the pilot if any prerequisite fails.

## Temporary pilot implementation

The current candidate deliberately uses **no durable browser authority**:
admission is in memory on the opted-in listener, expires after one hour, and
does not survive listener restart. The page says so. This is narrower than
the persisted lifecycle above. Read-only is the default; posting requires
an explicit checkbox and a fresh one-use proof when sending. A verified IRC
receipt is distinct from being approved to send. No background/automatic
retries. Both read and send use the configured provider and native send
journal, not the standalone Stage Web renderer.

Only with `upstream: none`, `native_doors: true`, `app_landing: true`,
`irc_browser: true`, and the listener's canonical HTTPS DNS hostname can
the native app be served. It additionally requires #842's explicit
owner-only backend, a live exact Stage Web relay grant and trusted owner
screen, and remains off in the checked-in config. The next deployment
decision, after formal review, is whether this temporary, device-local
permission is right for the private phone pilot. Do not treat this as
approval for durable browser grants, public routing or inviting anyone.
