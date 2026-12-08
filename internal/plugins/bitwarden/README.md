# bitwarden plugin: user-level vaults

A **plugin** drives one kind of external system; a **provider** is one
configured instance of a plugin, declared by its owner inside a namespace
(`internal/plugin`). This plugin drives Bitwarden-protocol vaults: a
self-hosted Vaultwarden or a hosted Bitwarden account (bitwarden.com or
bitwarden.eu). The same code serves both; only the broker's `server` differs.

It is separate from a node's system vault (the Vaultwarden Cog unlocks
unattended). A user vault is the person's: they unlock it, Cog uses it on
their behalf, and Cog never sees a value.

## Pieces

| Piece | Where | Role |
| --- | --- | --- |
| `cog-vaultd` | `cmd/cog-vaultd`, `broker/` | One per provider. Runs as the vault's OS user, holds the `bw` session in memory, enforces folder, policy and sinks, serves the LAN unlock and approval pages. Runs without the kernel. |
| plugin + tools | this package | Kernel side. Loads declarations, talks to each broker over its Unix socket, registers `cog_vault_*` tools. |
| provider host | `internal/plugin` | Namespaces, declarations, observe-only reconcile entries (`secrets/<scope>.<owner>.<instance>`). |

## The invariant

No message between the kernel and a broker carries a secret value; the
protocol has no operation that could return one. Values go from the broker
into a **sink** its owner declared in the broker's own config (a command's
environment or stdin, an exact file path). A caller names a sink; it cannot
describe one. Tools return names, URIs (without userinfo, query or fragment),
field names, lengths and fingerprints. A fingerprint has the
ADR-node-secret-provider shape (first 6 and last 4 hex) but is an HMAC-SHA256
under a per-broker key kept in `appdata_dir/fingerprint.key`, so a short value
cannot be recovered by hashing guesses. TOTP codes get no fingerprint or length.

## Declaring a provider

The directory is the namespace; the file cannot claim another owner.

```yaml
# .cog/config/providers/user/alice/vault.yaml        → provider user/alice/vault
plugin: bitwarden
served_from: node-a        # node whose kernel can reach the broker socket
config:
  socket: /home/vault-alice/.cog/vaultd/vaultd.sock
```

Scopes: `user/<user>/…` (a person's vault), `node/<node>/…` (a node's own
vault behind a broker), `constellation/<name>/…` (a shared account, such as a
household organisation). The kernel's node name is `COG_NODE_NAME`, else the
short host name.

## Broker config (owned by the vault's OS user)

See the comment on `broker.Config` for every field. The essentials:

```yaml
vault: vault-alice
owner: alice
server: https://localhost:8224             # or https://vault.bitwarden.com
ca_file: /home/vault-alice/vaultwarden/tls/cert.pem
appdata_dir: /home/vault-alice/.cog/vaultd/bw   # never the system vault's bw state
socket: /home/vault-alice/.cog/vaultd/vaultd.sock
socket_mode: "0660"                        # group-shared with the kernel's user
unlock_listen: 192.168.1.20:8225           # LAN only, TLS required off loopback
tls_cert: /home/vault-alice/.cog/vaultd/tls/cert.pem
tls_key: /home/vault-alice/.cog/vaultd/tls/key.pem
apikey_command: [/opt/cog-node/bin/vault-get, --json, user-vault/alice-apikey]
exposed_folder: Cog                        # Cog sees only this folder
default_policy: ask                        # allow | ask | deny, per item in policies
idle_lock: 15m
hard_lock: 8h
notify_command: [/opt/cog-node/bin/ntfy-send, vault]
sinks:
  - {name: system-vault, kind: stdin, command: [/opt/cog-node/bin/vault-drop, --name, "{item}"]}
deposit_sink: system-vault
```

A literal master password or client secret in either file is refused.

## Unlock and approvals

1. `cog_vault_request_unlock` mints a one-time link (5 minutes) to the
   broker's unlock page and pushes it through `notify_command`.
2. The person opens it on the home network and types the master password.
   The broker pipes it to `bw unlock` through the child's environment and
   keeps the session key in memory. Never route this page through a
   TLS-terminating tunnel.
3. The session locks after `idle_lock` idle, after `hard_lock` in total, on
   `cog_vault_lock`, and when the broker stops.

For an item on `ask`, `cog_vault_inject`, `cog_vault_deposit` and
`cog_vault_ensure` first return `approval_required` with an approval id and a
link. Approving on that page needs the master password, so nothing that can
merely reach the page (the kernel, a prompt-injected agent) can approve its
own request; denying needs nothing. The caller then repeats the call with
`approval_id`. An approval covers one item (by id), one field, one sink and,
for ensure, the length and URI, once. At most 8 approvals wait at a time, and
an identical request reuses the pending one.

Only one unlock link is outstanding at a time, and wrong passwords (on the
unlock or approve page) back off exponentially up to 5 minutes. Status,
search and describe do not count as use, so polling cannot hold a vault open.
After `cog_vault_lock`, an opt-in unattended unlock stays off until the next
`cog_vault_request_unlock`.

## Tools

`cog_vault_providers`, `cog_vault_status`, `cog_vault_request_unlock`,
`cog_vault_lock`, `cog_vault_sync`, `cog_vault_search`, `cog_vault_describe`,
`cog_vault_inject`, `cog_vault_deposit`, `cog_vault_ensure`. Every one takes a
provider id except `cog_vault_providers`.

## Compatibility notes

- Secrets Manager (`bws`) is not used: Vaultwarden does not implement it.
- Tested end to end with `bw` 2026.11.1 against Vaultwarden 1.37.5. With
  Vaultwarden 1.36.0, `bw` 2026.10.0 and 2026.11.1 both failed to decode
  items in `bw list items` ("invalid type … expected a string"), so pair a
  current `bw` with a current Vaultwarden.

## Testing

`go test ./internal/plugin/ ./internal/plugins/...` runs against a scripted
fake `bw`. To run the end-to-end test against a real throwaway Vaultwarden:

```sh
COGVAULT_IT_SERVER=https://localhost:8224 COGVAULT_IT_CA=/path/cert.pem \
COGVAULT_IT_BW=/path/to/bw COGVAULT_IT_APIKEY_FILE=/path/apikey.json \
COGVAULT_IT_PASSWORD='…' COGVAULT_IT_ITEM=github/deploy-token \
COGVAULT_IT_SECRETS='VALUE1,VALUE2' \
go test -run TestToolsEndToEnd ./internal/plugins/bitwarden/
```

The account needs a `Cog` folder holding `COGVAULT_IT_ITEM`. The test fails if
any tool output contains a value from `COGVAULT_IT_SECRETS` or the password.

## Not done yet

- Reaching a broker on another node (calls to a provider served elsewhere
  return an error naming that node).
- Peer-credential checks on the socket: any process that can open it gets the
  full (value-free) API, so keep it in a 0750 directory shared only with the
  kernel's user.
- Per-user caller identity: the kernel does not yet know which person a tool
  call acts for, so a user-scoped provider relies on its owner's approvals and
  policies, not on caller checks.
- A browser-field sink, and Bitwarden's Agent Access SDK as the approval
  channel.
- Standing up a user Vaultwarden on a node (a deployment step, not code here).
