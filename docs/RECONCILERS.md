# The reconcile loop

What the kernel keeps in line with your declarations today, and how it behaves
when it can't. For what the loop is for, start with the [README](../README.md).

## What it reconciles today

Every row implements one seven-method contract
([`pkg/substrate/reconcile`](../pkg/substrate/reconcile/types.go)) and is driven by
one daemon loop ([daemon reconcile loop driver](adrs/095-daemon-reconcile-loop-driver.md)).
A live kernel on the author's node runs 28 instances. They split honestly into
two kinds.

**Converging** (15 instances): the plan is applied, so reality changes.

| Declared state | Reconciler | Design doc |
|---|---|---|
| Which model is loaded on which LM Studio backend, at what context length (local or over LAN) | `lms-model-state/<backend>` | [lms-model-state reconciler](adrs/104-lms-model-state-reconciler.md) |
| The kernel's own version, from GitHub releases (SHA-256 checked) | `self-update` | `internal/providers/selfupdate` |
| Static sites: content-hash drift, then deploy (runs [myrgic.com](https://myrgic.com)) | `site` | `internal/providers/site` |
| Agent git worktrees: alive, orphaned, or reclaimable | `worktree-reconciler/<repo>` | [worktree reconciler](adrs/096-worktree-reconciler.md) |
| The archive of agent conversations, from every harness that writes them | `conversations` | `internal/conversations` |
| Derived views of the notes corpus (lineage, decision graph, open questions) | `projection-compiler`, `lineage-projection-*` | [lineage observatory](adrs/094-lineage-observatory.md) |
| Signals from a GitHub repo turned into wake events for an agent | `margin-bridge` | `internal/providers/marginbridge` |

A supervised `mlx_lm.server` (`mlx-inference/<name>`) and a Discord server
layout (`discord`) are full reconcilers too; neither is active on the author's
node right now.

**Observed** (13 instances): health is probed every cycle and reported, but
nothing is applied yet. Agents, identity, MCP tools, services, external
gateways, evaluation, workspace components (drift is reported, not fixed),
workspace pins, and node health history (which records and compacts on its own
schedule, outside plan/apply), plus the aggregate `lms-model-state`
and `mlx-inference` entries that summarize their per-backend reconcilers.

Promoting an observed row to a converging one means writing its plan and apply
steps; the loop, backoff, and reporting come for free. Memory and context
assembly are not reconciled; they are services the kernel runs.

## How it fails

A control loop is only as good as its behaviour when reality won't cooperate.
These are the decisions that took the most iterations to get right:

- **Five health states, not two.** `Healthy`, `Degraded`, `Progressing`,
  `Missing`, `Suspended`. Self-heal acts on `Degraded`, `Missing`, and out-of-sync. A backend
  that is simply switched off or off the LAN is `Suspended`, not `Degraded`, so
  the daemon doesn't spend the night trying to load a model onto a laptop that's
  asleep ([lms-model-state reconciler, §2](adrs/104-lms-model-state-reconciler.md)).
- **One provider can't take down the others.** Each cycle is isolated; a panic
  or error in one provider is logged and counted, and the loop keeps ticking.
- **Backoff, then quarantine, then automatic release.** Consecutive failures
  back off exponentially with jitter (up to 32 ticks, ~16 minutes). After 12 in a
  row, roughly two hours, the daemon stops *acting* on that provider but keeps
  observing it. Quarantine lifts on its own when the provider's config
  fingerprint changes, i.e. when someone has actually changed what was failing.
- **A persistent condition is one anomaly, not one per tick.** Anomalies are
  tracked as episodes that open and close, so a stuck provider shows up once in
  the log instead of 700 times ([one condition, one anomaly](https://github.com/myrgic/cogos/pull/524)).
- **Convergence, not a metronome.** A reconciler that "fixes" something every
  cycle is itself a bug; the conversations reconciler did exactly that until
  [it was made to converge](https://github.com/myrgic/cogos/pull/480).
- **Observable.** `GET /v1/reconcile/convergence` reports per-provider cycle
  time, over-budget cycles, degraded cycles, open anomaly episodes, and
  quarantine.

**Known gaps, stated rather than hidden** (as of this writing):

- There are no leases yet. An experiment that needs the GPU must flip the
  declaration off and restart the kernel; a plain `lms unload` is undone within
  a cycle.
- A remote LM Studio backend with a bad credential fails every load. After
  12 failed cycles it is quarantined, as designed: the loop is working and the
  credential is not.
- The aggregate `lms-model-state` health entry reports `Degraded` while the
  per-backend entries are healthy: a reporting bug, not a serving one.
- Two reconcilers (`conversations`, one worktree instance) regularly exceed
  their cycle-time budget.
