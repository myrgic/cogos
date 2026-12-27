---
type: rfc-draft
title: "Maintenance windows for an org or a constellation"
status: draft
scope: "Design and first implementation"
relates:
  - "internal/maintenance"
  - "internal/engine/cli_maintenance.go"
  - "internal/engine/context_blocks_maintenance.go"
---

# RFC Draft: Maintenance windows

A maintenance window lets the operator say once, for a set time, what agents
may do without stopping to ask. It names the org or the constellation it
covers, it carries its own end, and once that has passed it tells every agent
that reads it to go back to asking and to get it cleaned up.

## Declaring one

```sh
cogos maintenance declare storage-move \
  --scope constellation:example --until 2026-03-02T00:00:00-05:00 \
  --allow "restart any service" --allow "restart the kernel" \
  --ask "rebooting a machine"

cogos maintenance list          # what agents see; --json for tools
cogos maintenance clear storage-move
```

`--for 4h` works in place of `--until`. `--member NAME` narrows the window to
named nodes or resources. The window is a file, so it can also be written by
hand as `.cog/config/maintenance/storage-move.yaml`:

```yaml
apiVersion: cog.os/v1
kind: MaintenanceWindow
name: storage-move            # must match the file name
scope: {kind: constellation, name: example}   # or kind: org
members: [node-a, node-b]     # optional; leave out for the whole scope
starts: "2026-03-01T14:00:00-05:00"
ends: "2026-03-02T00:00:00-05:00"
allows: ["restart any service", "restart the kernel"]
still_ask: ["rebooting a machine"]
conduct: "Announce each action before you take it, and say when it is done."
declared_by: sam
```

## What agents see

While any window is declared, the foveated context carries a `maintenance`
block, which is never dropped to fit the budget. Agents that do not get that
context can call `cog_read_maintenance_windows`.

| State | When | What the agent is told |
|---|---|---|
| scheduled | before `starts` | It grants nothing yet. |
| active | from `starts` until `ends` | What is allowed, what still needs asking, the scope, the end and the time left. |
| stale | at or after `ends` | It grants nothing. Go back to asking, and tell the person to clear it. |

State is worked out from the reader's clock each time and is never stored. The
text also gives the absolute end and tells the agent to compare it with the
current time before each action, because a block stays in the transcript after
the window closes. A stale window no longer lists what it allowed.

## Rules

- **Scope is always one named org or one named constellation.** Nothing
  assumes how many constellations exist, and there is no "all". A window for
  two constellations is two windows.
- **Unsure means ask.** The kernel has no registry of what belongs to an org or
  a constellation, so the agent matches the target to the scope. `members`
  removes the guesswork.
- **Asking wins.** Where two active windows cover the same target, anything
  either one says to ask about still needs asking.
- **A mistake grants nothing.** A file that cannot be read, does not end in
  `.yaml`, has an unknown field, has a time without an offset, or runs longer than 7 days is shown as
  unreadable. It does not hide the other windows.
- **Agents get no tool to declare one.** The MCP tool only reads. Declaring and
  clearing with the command is recorded in the ledger.

## Limits

- A window is guidance to agents, not an access control. It does not answer
  held approvals, and anything that can write `.cog/config` can write a window.
  `declared_by` is a claim.
- Windows live in one workspace. The kernel does not carry them to other nodes,
  so a window has to be declared in each workspace that should honor it unless
  something else already syncs that workspace.

## Open questions

1. How should a window reach every node in its scope? Signed declarations
   passed between constellation peers would also make `declared_by` provable,
   but the kernel's `ConstellationBridge` is still a no-op (ADR-099).
2. Should an active window answer held approvals for the actions it allows? It
   would need the same limits as room autonomy (`serve_approval_autonomy.go`).
