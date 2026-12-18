---
type: rfc-draft
title: "Composable workflows: workflows as modules with typed inputs, outputs and events"
status: draft
relates:
  - "myrgic/cogos#832"   # read_cogdoc gap, and the schema-in-code comment
  - "myrgic/cogos#829"   # the PR that sat waiting because nothing woke its seat
scope: "How declared workflows compose, how rooms pin them, and the PR loop as the first worked example"
---

# Composable workflows

## 1. Rulings this spec builds to

Chaz, Dec 18 2026, by voice:

- "each workflow or each room should be a workflow by definition … a default workflow … that should be a labeled type of room … customized or even a new one created from scratch"
- "workflows are a type of document. And the room references that document or like a version of it"
- "we can define a room itself as a cogdoc, which includes a field and reference for its intrinsic workflow"
- on drift: "we don't want to silently just keep adding dependencies … having versions like major and minor versions … something like Flux"
- "define the relative resources as their own separate declarations, and then reference those resources inside of the Helm release. Which then gets reconciled by the cluster reconciler. So I think that's the shape"
- "a place where the ratified cogdoc schema is defined in code and declared as a kind of thing that we can actually use"
- "look at this from the perspective of a Cog native workflow engine … declare these workflows in a way that allows us to compose them together. Like you can with typical HCL things"

Everything below that is not a quote is design, open to change.

## 2. Prior art this must reconcile with

This is a composition layer, not a new engine. It has to land on top of what
is already declared, not beside it. Read these before ratifying (the Stage
connector can't open the workspace ones yet; see #832):

- **Declared Workflows** (`cog://workspace/.cog/conf/spec/rfc/declared-workflows.cog.md`): "a workflow, a daemon, and the kernel are one resource type at three parameter settings." This draft assumes that resource type and only adds module calls, typed I/O and events to it. If that RFC already defines inputs or triggers, its names win.
- **The Workflow Grammar As Practiced** (`cog:mem/semantic/research/2026-09-16-workflow-grammar-as-practiced.cog.md`): 633 scripts and 661 journals, the de facto spec any declared-workflow standard has to reconcile against.
- **CogOps: Cognitive GitOps** ADR and **Reconcilable provider contract: OpenGitOps alignment** RFC: declared state, pulled, reconciled continuously.
- **rooms-as-declared-resources** RFC (implemented in `internal/providers/room`): rooms are already declared, hash-chained resources. The room's workflow reference lands there.
- **Relay planes** draft (this folder): record first, provenance on every record, no authority from a surface. Events here follow the same rules.
- Code: `pkg/substrate/reconcile` (the `Reconcilable` contract, `cog.reconcile.*` events), `internal/providers/marginbridge` (GitHub polling → ledger + bus wake for an attached seat, with trust tiers and echo suppression), `internal/nodedecl` (strict `.node.hcl` reader on `hashicorp/hcl/v2`), `.github/workflows/pr-review.yml` (the review gate: posts a verdict, can never merge).

## 3. Problem

- **Rooms carry their own config, and it drifts.** In stage-python each room held its parameters. Older rooms kept stale ones and started failing. Nothing tied a room to a versioned definition.
- **Workflows don't compose.** A loop like *open PR → review → merge → redeploy → tell the seat* is hand-wired, or not wired at all. #829 had green CI and four rounds of review fixes, and sat as a draft because nothing woke the seat that opened it when the verdict landed. The review gate's own header says merging "belongs to a human or their delegated operator workflow reacting to the verdict." No such workflow is declared.
- **Who to wake is guessed.** The only hint of which seat opened a PR is a branch prefix (`dot/…`).
- **Kinds live in prose.** The cogdoc envelope and any `workflow` or `room` kind exist only in ADRs and spec docs, so every writer guesses at them (#832 comment).

## 4. Goals and non-goals

Goals

1. A workflow is a versioned cogdoc that declares typed `input`s, `output`s and the `event`s it emits.
2. A workflow can call another workflow as a `module` and wire outputs to inputs, the way Terraform modules compose.
3. Triggers are subscriptions to typed events, not polling scripts or prose.
4. Every event carries provenance, including the seat that originated the work, so a downstream wake needs no guessing.
5. Rooms pin a workflow by semver range. The reconciler resolves the pin to a content hash and writes it to status.
6. Kinds (`workflow`, `room`, and later others) are registered in code, with a schema per version.

Non-goals

- A general-purpose programming language. HCL expressions are for wiring references, not logic.
- Replacing the reconciler or the provider contract. Workflows are reconciled resources.
- Granting authority. An event never approves anything. Approvals stay typed and answered on the owner's device.
- Fork-PR or untrusted-repo automation. Same-repo only, same as the review gate.

## 5. The model

### 5.1 Kinds are registered in code

The kernel holds a kind registry. Each entry is a Go type per schema version, with JSON Schema generated from it. The validator, the connector (`read_cogdoc` returns `kind` and `schema_version`) and the reconciler all read the same registry. This is the schema-in-code point from #832, and it comes first, since everything below depends on it.

A cogdoc names its kind and schema version in its envelope. A doc whose version the kernel no longer supports is flagged by the reconciler, loudly, not left to throw errors later.

### 5.2 A workflow

```hcl
# .cog/workflows/wake-seat.cog.hcl
workflow "wake-seat" {
  version        = "1.0.0"
  schema_version = 1

  input "seat"    { type = seat }        # a resolved seat reference, not a string
  input "message" { type = string }
  input "refs"    { type = list(uri), default = [] }

  step "wake" {
    uses = provider.seat.wake            # a Reconcilable-backed action
    with = { seat = input.seat, text = input.message, refs = input.refs }
  }

  output "woken_at" { value = step.wake.at }
  emits  "seat.woken"
}
```

- **inputs** are typed and validated on reconcile. A wrong type fails the reconcile instead of half-working. Defaults are explicit.
- **steps** call provider actions (`uses = provider.…`) or other workflows (`module` blocks, §5.3).
- **outputs** are what callers can wire.
- **emits** declares the event types this workflow can produce. Undeclared emits are refused.

### 5.3 Composition: modules

```hcl
module "notify" {
  source  = "cog:workflows/wake-seat"    # a cogdoc URI; resolved by the observatory
  version = "~> 1.0"                     # semver range; the reconciler resolves it to a hash
  seat    = event.provenance.origin_seat
  message = "Review on ${event.subject.ref}: ${event.data.verdict}"
}
```

Same shape as a Terraform module call: a source, a version constraint, inputs as attributes. Outputs come back as `module.notify.woken_at`. Modules nest. Cycles are refused at plan time.

### 5.4 Triggers are event subscriptions

```hcl
on "github.pr.review_verdict" {
  where = event.subject.repo == "myrgic/cogos"
  # body: modules and steps, with `event` in scope
}
```

`on` blocks are the only entry points. There's no `cron` inside a workflow: a schedule is just one more event source (`schedule.tick`), declared once in the shared scheduler, per his rule about not ad-hocing cron jobs.

### 5.5 The event envelope

Every event any workflow sees or emits has one envelope, recorded to the ledger before anything reacts to it:

```json
{
  "type": "github.pr.review_verdict",
  "id": "sha256:…",
  "at": "2026-12-18T16:04:11Z",
  "source": { "plane": "github", "observer": "marginbridge/pr", "verified": true },
  "subject": { "repo": "myrgic/cogos", "ref": "pull/829", "head": "a421737" },
  "provenance": {
    "origin_seat": "cog-dot",
    "origin_claim": "branch-prefix",
    "caused_by": "sha256:…"
  },
  "data": { "verdict": "approve", "check": "cog-review" }
}
```

- **`provenance.origin_seat`** is the seat that started the work. It's set when the work begins (a seat opens a PR through a kernel tool, which records `github.pr.opened` with the seat it knows), and is copied forward on every event that follows. `origin_claim` says how it was known (`kernel-recorded` beats `branch-prefix` beats `none`). A wake on a weak claim is still allowed, but it's marked.
- **`caused_by`** chains events, so a merge traces back to its verdict and its PR.
- **No authority.** Same as relay planes: nothing in `data` approves, merges or deploys by itself. Steps that act go through providers, under the caller's grant, and anything gated still waits on a typed approval.

### 5.6 Versioning and pinning (the HelmRelease shape)

| Flux | Here |
|---|---|
| `HelmRepository` | not needed; the observatory already indexes `.cog/` by content hash |
| chart + version | `workflow` cogdoc with `version` (semver) and `schema_version` |
| `HelmRelease` | `room` cogdoc (or a module call) with `workflow { ref, version = "1.x" }` |
| values | `values`, restricted to the workflow's declared `input`s |
| `status.lastAppliedRevision` | `status.resolved = "<name>@<version> (sha256:…)"`, written only by the reconciler |

- Patches and minors roll in by themselves. A major only moves when the referrer changes its range.
- The kernel supports a declared window of workflow schema versions (say, the last two). Anything older is flagged as an upgrade, not carried forever. That's the guard against the dependency pile.

### 5.7 Reconciliation

A `workflow` provider implements `Reconcilable`:

- `LoadConfig` parses `.cog/workflows/**` and `.cog/rooms/**` with a strict HCL/YAML reader (it extends `nodedecl`'s, see open questions).
- `FetchLive` is the set of active subscriptions and resolved pins.
- `ComputePlan` resolves version ranges to hashes, validates typed wiring end to end, and diffs subscriptions.
- `ApplyPlan` installs or removes subscriptions and writes `status.resolved`.
- `Health` reports per workflow: Synced/OutOfSync, and Healthy/Degraded if a subscribed event source is down.

Running an `on` block is not a reconcile. It's a run, recorded as `workflow.run.*` events with the event that triggered it as `caused_by`.

## 6. Worked example: the PR loop

The loop #829 needed. Four small workflows, one composition.

```hcl
# .cog/workflows/pr-loop.cog.hcl
workflow "pr-loop" {
  version        = "0.1.0"
  schema_version = 1

  input "repo"           { type = string }
  input "merge_on"       { type = string, default = "approve" }   # standing ruling: merge after a passing blind review
  input "redeploy_node"  { type = node,   default = null }

  # 1. A verdict lands: tell the seat that opened the PR, whatever the verdict.
  on "github.pr.review_verdict" {
    where = event.subject.repo == input.repo

    module "tell_seat" {
      source  = "cog:workflows/wake-seat"
      version = "~> 1.0"
      seat    = event.provenance.origin_seat
      message = "Review ${event.data.verdict} on ${event.subject.ref}"
      refs    = [event.subject.ref]
    }

    # 2. If it passed and CI is green, merge.
    module "merge" {
      source  = "cog:workflows/merge-when-green"
      version = "~> 1.0"
      enabled = event.data.verdict == input.merge_on
      pr      = event.subject
    }
  }

  # 3. On merge: redeploy the node that runs this repo, then report.
  on "github.pr.merged" {
    where = event.subject.repo == input.repo && input.redeploy_node != null

    module "redeploy" {
      source  = "cog:workflows/redeploy-kernel"
      version = "~> 1.0"
      node    = input.redeploy_node
      commit  = event.subject.merge_commit
    }

    module "tell_seat" {
      source  = "cog:workflows/wake-seat"
      version = "~> 1.0"
      seat    = event.provenance.origin_seat
      message = "Merged ${event.subject.ref}; redeploy ${module.redeploy.status}"
    }
  }

  # 4. CI finished red: the opening seat owns the fix.
  on "github.pr.checks_completed" {
    where = event.subject.repo == input.repo && event.data.conclusion == "failure"

    module "tell_seat" {
      source  = "cog:workflows/wake-seat"
      version = "~> 1.0"
      seat    = event.provenance.origin_seat
      message = "CI failed on ${event.subject.ref}: ${join(", ", event.data.failed_checks)}"
    }
  }

  emits "pr-loop.merged"
  emits "pr-loop.redeployed"
}
```

And a room that runs it:

```yaml
# .cog/rooms/cogos-dev.cog.yaml
type: room
id: cogos-dev
spec:
  workflow:
    ref: cog:workflows/pr-loop
    version: "0.x"
  values:
    repo: myrgic/cogos
    redeploy_node: cog-node
status:                      # written by the reconciler
  resolved: pr-loop@0.1.0 (sha256:…)
```

What this needs that doesn't exist yet:

- **A PR observer.** `marginbridge` is the template: outbound polling, trust tiers, echo suppression, persistent cursor, ledger + bus emission. A sibling observer emits `github.pr.opened`, `.review_verdict`, `.checks_completed` and `.merged`.
- **Origin-seat recording.** The kernel tool a seat uses to open a PR records `github.pr.opened` with the seat it already knows. The observer joins later events to it by `repo` + PR number. A PR opened outside the kernel falls back to `branch-prefix`, or to `none`.
- **Three provider actions:** `seat.wake` (exists in spirit as the margin-bridge wake), `github.merge` (under the seat's grant, gated on the required checks), and `node.redeploy`. Redeploy is the one that will want a typed approval until the node is declaratively deployed.

## 7. Migration

1. Kind registry in code, with `workflow` and `room` as the first two kinds. Validator and `read_cogdoc` read it (#832).
2. The PR observer and origin-seat recording. This is useful alone: wakes on verdicts close the #829 gap even before composition lands.
3. The `workflow` provider: parse, resolve pins, validate wiring, install subscriptions.
4. The PR loop as the first declared workflow, in the cogos dev room.
5. Link-feed ingest (the share-sheet target) as the second, to prove a non-GitHub source.
6. Port the stage-python room configs to `room` cogdocs pinned to a default `chat` workflow, then retire per-room config.

## 8. Open questions

1. **Expressions vs strict literals.** `nodedecl` accepts literals only, on purpose. Module wiring needs references (`event.…`, `input.…`, `module.…`) and a few functions (`join`). Allow a fixed, kernel-defined set of references and functions, and nothing else?
2. **HCL or YAML for workflows.** HCL composes better. Rooms could stay YAML. Do we allow both for both kinds, or one per kind?
3. **Where `origin_seat` comes from** when a PR is opened by a human, or outside the kernel. Wake the room instead of a seat?
4. **Run isolation.** Does an `on` block run inside the kernel, or dispatch to a worker (local runners on Eclipse, a cloud worker) through the dispatch tool? Probably both, chosen per step.
5. **Exactly-once.** Events are recorded first, so a run can be replayed. Do steps need idempotency keys, or does the ledger's event id serve?
6. **Relationship to the Declared Workflows RFC.** Is this an amendment to it, or does it replace that RFC's trigger model? Needs that RFC read against this one first.
7. **The supported schema window.** Two majors, or something else?
