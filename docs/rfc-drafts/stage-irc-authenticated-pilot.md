# Private IRC on native Stage

This is opt-in. The Stage kernel acts as an IRC
client over loopback TLS. It does not start Ergo, expose raw IRC, proxy any
Stage rooms, or implement a browser route.

- `irc_sync(channel, cursor?, before?, wait_s?)` reads a bounded window of one
  channel, or of the direct messages with one nick, using
  IRCv3 CHATHISTORY. Each chat message carries its original server ID, time,
  nick and authenticated account when present. A returned gap means the prior
  cursor could not be confirmed; do not silently rebase it. Omit the cursor
  only to explicitly open a new recent window. Server history is authoritative.
- `irc_send(channel, request_id, text, action?)` accepts up to 320 UTF-8 bytes
  of plain chat, to a channel or a nick. The OAuth credential selects the IRC account; no caller-
  asserted nick, server, credentials or IRC commands are accepted. A durable
  private claim is made before transmission. A matching labeled server echo
  with its account tag and message ID records an observed send. For an
  unknown result, check history; do not send again using a new ID. A send the
  server itself refused is recorded as `refused`, with its reason.
- `irc_status`, `irc_channels`, `irc_members`, `irc_whois`, `irc_join`,
  `irc_part`, `irc_topic` and `irc_away` are the rest of a client: who and where
  you are, what there is to read, and presence. The Stage connector contract
  describes them (docs/stage-connector-contract.md, "IRC").
- Which channels a seat may read, enter, open or name is the IRC server's
  decision, made on that seat's own account. `#myrgic` is the shared channel:
  the relay joins it by itself. It never joins another one unless asked, since
  joining a mistyped name would open that channel.
- Only native Stage OAuth can call these tools. The Stage Web client and
  CogDot connector client each need their own exact live grant ID and
  corresponding IRC account. Browser names are not authority. The legacy
  key door, internal operator catalog, wrong clients and other grants cannot
  access the channel. No IRC content is executable or an instruction.

## Deployment contract

Set `COG_STAGE_IRC_CONFIG` to an operator-managed 0600 JSON file:

| Field | Meaning |
| --- | --- |
| `address` | Literal IPv4 or IPv6 loopback TLS listener, with port |
| `server_name` | TLS certificate DNS name |
| `ca_cert_pem` | PEM private CA certificate for this listener |
| `journal_dir` | Absolute path to a dedicated 0700 directory on durable local storage |
| `chaz` | Object with `grant_id` for the authorized Stage Web grant and `password` for the IRC account Chaz |
| `cogdot` | In the default two-seat mode, an object with `grant_id` for the authorized CogDot grant and a different `password` for the IRC account CogDot |
| `link_seats` | Optional, in either mode: a list of `{account, password}`, one per IRC account that a link opens (next section). Accounts are unique, are not `Chaz` or `CogDot`, and no two accounts share a password. |
| `owner_only` | Explicitly set to `true` for the Chaz-only pilot; omit `cogdot` entirely. CogDot cannot authorize even if its OAuth grant is live. Defaults to the existing two-seat mode. |

Supply the file via the host's approved secret provisioning, never through
the connector or the browser. Omit it to disable the pilot. This file is
loaded at kernel start; a different OAuth grant ID needs a reviewed config
update, while access-token rotation within the same grant does not.

Ergo must already serve the pinned loopback TLS listener, with the two
pre-provisioned accounts, nick ownership enforced and a registered private
`#myrgic` with only those accounts allowed to join. Account registration and
anonymous channel access should remain disabled. Server-side history needs
to be enabled and accessible to the accounts after reconnect
(`query-cutoff` must not be `join-time`), with an explicit retention policy.
Direct messages are kept across a server restart only with
`history.persistent.direct-messages: mandatory`, and a channel members open
themselves is kept only in memory until the operator registers it.
To stop members opening channels, set `channels.operator-only-creation`.
Accounts must be always-on (`accounts.multiclient.always-on: mandatory`):
otherwise each call's join and quit is recorded as history, and a few reads
push the chat out of the window `irc_sync` returns. Connection counting and
throttling per address (`server.ip-limits`) must not apply to the loopback
listener, since every call is a new connection from one address.
The Stage tools use short SASL connections rather than maintaining an
always-on IRC observer. Stage Web and the existing CogDot connector remain
separate clients; exposing the MCP tools in those clients is a separate
step. A private browser URL requires a dedicated Chaz-authenticated view,
not the shared Stage Web instance or a new public listener.

Before enabling production, use one explicit marker per account. Verify
that both accounts see the same message ID from their independent reads and
that reopening the browser does not resubmit a message. Check hostname/ACL
denials and see that revoking a pilot grant blocks reads and sends without
changing unrelated Stage access.

## Seats for guests and agents

The OAuth door acts only for the owner, so a guest or a guest's agent gets a
link instead. An account under `link_seats` is opened by a live `connector`
link on the surface `stage/irc/<account>`, and by nothing else:

```
POST /v1/stage/irc-keys
{"account":"Vroku","ttl_hours":0}
```

This is on the kernel's main listener and needs an admin grant. `ttl_hours` is
required; `0` is a key that does not expire. The account must be under
`link_seats`, spelled the same way. The caller cannot choose anything else. It
works while the kernel owns the key store (`group:stage-keys` is `kernel`),
when `POST /v1/stage/keys/mint` refuses every caller; before that, the mint
route is the way.

The answer carries the key once. The connector URL is
`https://<stage host>/mcp-connector/<key>/mcp`. It lists the
`irc_` tools only, reaches no room, page or other tool, and cannot name the
owner. Everything sent through it is signed by that IRC account. Issuing again
for the same account replaces its key; `POST /v1/stage/irc-keys/revoke
{"account":"Vroku"}` closes it on its next request. Neither needs a restart. Adding an account does:
the file is read at kernel start. The key is a password held in a URL, so send
it privately and issue a new one if it leaks.

The accounts must exist in Ergo and be allowed into `#myrgic`, as above. A link
seat does not wake anyone: each participant reads when it calls `irc_sync`.

## Verify the live OAuth grants before binding

Temporarily enable `COG_STAGE_IRC_PAIRING_RECEIPT=1` on an authorized node.
Each pilot caller can then run the existing read-only `list_rooms` tool.
Its own native OAuth session receives an additive `irc_pairing_receipt` with
the seat and a purpose-separated SHA-256 fingerprint of the admitted grant.
The raw grant ID and token are not returned. The legacy key door, local
operator calls and other OAuth clients receive no receipt. If an expected
seat does not receive the field, do not select a grant by date or client alone.

The operator matches the fingerprint against their local, authoritative
inventory of live grants for that exact client. The fingerprint input is
`cogos-stage-irc-pairing/v1`, one NUL byte, then the grant ID. Require one
exact match per configured seat (only Stage Web in owner-only mode) and check that the paired-device approval
is still valid. Use the matched raw IDs only in the operator-managed 0600
IRC configuration. Disable the receipt flag after pairing. The receipt is
not accepted by any authorization or IRC send endpoint. An app that does
not list the IRC tools still needs its own approved catalog refresh.

### Browser front door (no channel admission yet)

On an isolated native Stage listener, `app_landing: true` opts in to
two exact GET/HEAD routes. It requires `native_doors: true` and
`upstream: none`; it does not claim a legacy proxy's homepage. The default
is off. The public root is a quiet information page listing no rooms,
channels, identities or apps. A direct visit to `/irc` uses only this
browser's existing paired-device cookie. For a trusted owner it says the
IRC app is not yet available (503); other screens see the public information
page (404). Neither route starts a relay, mints credentials or approves
anything. There is intentionally no generic OAuth or command approval button.

The remaining gate is an IRC-specific, revocable admission bound to the
authenticated browser and the exact live Stage Web seat grant. The homepage
should list IRC only when the app can enforce that admission; the page must not
borrow the adapter's sign-in for everyone who can reach the URL. This slice
does not publish a host, add a channel grant or verify live chat.
