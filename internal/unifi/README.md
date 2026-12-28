# UniFi gateway tools (read-only)

`cog_unifi_*` lets a kernel on your LAN read the state of a UniFi OS console
(Cloud Gateway, Dream Machine and similar) through its local Network
Integration API.

## Who this is for

This is an observability connector for **the administrator of the network it
points at**. It gives whatever can call the kernel's MCP tools a view into your
network: every device, every connected client, your networks, firewall zones
and policies. If the kernel's MCP endpoint is reachable from outside your LAN
(a tunnel, a remote connector), then a remote caller gets that view too.

**Don't configure it if you don't want a remote connector having a window into
your network.** With no config file the tools stay registered, report "not
configured", and never touch the network.

## What it can and can't do

UniFi API keys can't be scoped: a key has the full admin rights of whoever
minted it. Read-only is enforced in this package instead:

- The client sends only `GET`. There is no code path for any other method.
- Every path must match a fixed allowlist of read endpoints (info, sites,
  devices, device statistics, clients, networks, WiFi broadcasts, WANs,
  firewall zones and policies). Action endpoints (restart, port cycle, client
  block, vouchers) are refused before a request is built.
- Responses are redacted: any value under a key like `passphrase`, `password`,
  `secret`, `psk` or `privateKey` becomes `[redacted]`.
- Redirects are never followed, and the egress proxy is bypassed, so the key
  goes only to the configured LAN host.

Control (writes) is deliberately out of scope for now. Adding it would mean a
separate, opt-in tool set with its own confirmation step.

## Setup

1. On the console: **UniFi Network → Settings → Control Plane → Integrations
   → Create API Key**. Put it straight into the node's vault; don't paste it
   anywhere else.
2. Create `.cog/config/unifi/config.yaml` in the workspace:

   ```yaml
   host: 192.168.1.1          # console LAN address, no scheme
   site: default              # id, internalReference or name
   api_key_command: [path/to/vault-get, cog:secret/unifi/<site>]
   tls_fingerprint_sha256: "" # fill in from cog_unifi_status, see below
   timeout: 10s
   ```

   A literal `api_key:` in this file is refused. The key comes from
   `api_key_command` (stdout, trimmed; stdout is never echoed in errors) or the
   `UNIFI_API_KEY` environment variable.
3. Call `cog_unifi_status`. It does a TLS handshake only (no key sent) and
   reports `tls_observed_sha256`. Check it against the console, then set
   `tls_fingerprint_sha256` to pin the console's self-signed certificate.
   Without a pin, normal CA verification applies, which a self-signed console
   cert will fail.
4. Call `cog_unifi_status` again: `api_ok: true` and the key's fingerprint
   (`sha256:` + 12 hex chars, never the key) mean you're set.

## HTTP surface for observers

A script that polls on a timer shouldn't need an `/mcp` grant, which carries
the `write` scope. It can use two read-only routes instead:

```
GET /v1/unifi/devices?offset=0&limit=200&filter=...
GET /v1/unifi/clients?offset=0&limit=200&filter=...
X-Cogos-Grant: <grant with scope network:read>
```

- 200: `{"result": {offset, limit, count, totalCount, data: [...]}}`, redacted
  like the MCP tools. `limit` is capped at 200.
- 403: no verified grant with `network:read` (or node-root). The handler
  checks the scope itself, so it still refuses when
  `disable_write_route_grant_auth` turns the gate off.
- 503: `{"error": ..., "configured": false}` when unconfigured, or the console
  error when it can't be read.

Use the kernel's own listen address. Each node has its own port, so don't
hard-code one. Mint a dedicated `network:read` grant for the observer and
keep it in the vault, just like the API key.

## Not covered by the Integration API

Event streams, historical statistics and alarms live only in the older
session (username and password) API. They're not wired here.
