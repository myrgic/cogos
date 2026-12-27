# RFC-0010: Owner-only Stage IRC browser pilot

| Field | Value |
| --- | --- |
| Status | Draft |
| Tracking | #848 |
| Design source | #844 |
| Scope | Temporary, owner-only pilot |

## Summary

Add a private native IRC browser view on an explicitly opted-in Stage
listener. A paired owner must approve this app separately. Stage home lists
IRC only while that screen is admitted; the signed-out landing page lists
no private inventory. Approval and its consumer ship together. This RFC
does not enable a listener, deploy code or authorize a live test.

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
3. Keep one temporary **server-side IRC admission** on the opted-in listener
   for the exact owner-device link and configured relay grant. It permits
   access only to the configured IRC channel; read-only is the default, and
   posting is separately opt-in. Issuing consent does not mint a bearer.
   Admission expires after one hour and is cleared on listener restart.
   The owner can explicitly revoke access from that screen without unpairing
   it or affecting other Stage apps. The page discloses the temporary
   lifetime. A durable, replayable store would require separate lifecycle
   review and is outside this pilot.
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
  replaced relay grant, unavailable state or disabled service never unlock a
  view, app listing or IRC operation. A revoked admission cannot be
  resurrected by replay or a node restart. Existing Stage rights remain
  unchanged. No new entitlements from HTTP Basic or browser display names.
- Assert the browser path cannot reach a different IRC channel, Stage
  tools, or a renderer endpoint outside the application. Keep this testing
  in the isolated fixture.
- After review and separate rollout approval: the owner opens Stage on
  a paired phone, approves this one app, then sees IRC on Stage home.
  With a separately authorized direct IRC peer, send a unique line from
  the phone, record the server Message ID announced through IRC, and send
  another unique line from the peer; verify both are observed once in Stage
  under the correct identities. A transport delivery response alone isn't
  proof of the round trip. Turn off the pilot if any prerequisite fails.
