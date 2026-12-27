# Kernel reference

The surfaces of the kernel in one place: how it is organized, how it assembles
context, its HTTP and MCP tools, its library packages. For what CogOS is and how
to start it, see the [README](../README.md). For the reconcile loop, see
[The reconcile loop](RECONCILERS.md).

## How the kernel is organized internally

```
┌──────────────────────────────────────────────────────────────┐
│  API Layer         HTTP API · MCP Server · Inference Router  │
│                    Anthropic proxy · Event Broker (SSE)      │
├──────────────────────────────────────────────────────────────┤
│  Workspace         Context Assembly · Memory · Ledger        │
│                    Salience · Blob Store · Traces            │
│                    Conversation Sidecars · Kernel Log        │
├──────────────────────────────────────────────────────────────┤
│  Process Core      Process Loop · Identity · Reconcile Loop  │
│                    Maintenance Agent · Event Bus · Tool Gate │
└──────────────────────────────────────────────────────────────┘
```

**API Layer** is the kernel's HTTP and MCP surface: OpenAI- and
Anthropic-compatible chat endpoints, the MCP Streamable HTTP server, an
Anthropic Messages proxy, the event broker, and the config API. It routes each
inference request to a local or cloud provider. Binds to `127.0.0.1:6931` by
default.

**Workspace** is where state lives: memory documents, the append-only
hash-chained ledger, per-session conversation sidecars, traces, and the blob
store. Context assembly reads from here.

**Process Core** keeps the kernel running between requests: a continuous loop
through four states (Active, Receptive, Consolidating, Dormant), node identity,
the reconcile loop, and a small maintenance agent that only wakes when
something is unhealthy (see below).

## Context assembly

A client asks for context with `POST /v1/context/foveated` or the
`cog_assemble_context` MCP tool, for example from a Claude Code
`UserPromptSubmit` hook that you wire up. The kernel then:

1. Ranks workspace documents by keyword relevance to the prompt, combined
   with git-derived salience (how recently and how often a file has been
   edited). An optional learned ranker can be loaded; it is off unless
   configured.
2. Assembles a context window in a fixed order, arranged so the parts that
   change least come first and the prompt cache stays warm:

| Order | Contents | Behavior |
|-------|----------|----------|
| 1 | Identity card | Always present, most stable |
| 2 | The client's own system prompt | Stable for the session |
| 3 | Conversation history | Scored by recency and relevance; evictable |
| 4 | Selected workspace documents | Re-ranked every turn, so placed late |
| 5 | The current message | Always present |

3. Injects the result before the prompt reaches the model.

The model sees a focused window instead of everything or nothing.


## Feature summary

### Context and memory

- **Context assembly** for a prompt, on request over HTTP or MCP.
- **Workspace memory.** Markdown memory documents with frontmatter, full-text
  search (SQLite FTS5), and salience ranking. Memory lives in the workspace, so
  it is the same across sessions, models, and tools.
- **Conversation persistence.** `turn.completed` ledger events plus a
  per-session sidecar at `.cog/run/turns/<sessionID>.jsonl` keep full prompt and
  response text.

### Inference and routing

- **Multi-provider routing.** OpenAI- and Anthropic-compatible endpoints in
  front of LM Studio, MLX, Anthropic, Claude Code, Codex, and any
  OpenAI-compatible server. Local models are preferred when available.
- **Anthropic Messages proxy** at `POST /v1/messages`, with streaming, so
  Anthropic-API clients can run through the kernel.

### Observability

- **Hash-chained ledger.** Routing decisions, context assemblies, state
  transitions, turns, tool calls, and config changes are appended to a
  content-addressed ledger (SHA-256, RFC 8785 canonical JSON) with optional
  chain verification.
- **Three separate lanes:** the ledger (durable events), traces (attention and
  tool-call activity, internal requests), and the kernel log (structured runtime
  logs). Each has an MCP tool, an HTTP endpoint, and an on-disk file.
- **Live event bus** with SSE streaming at `/v1/bus/:id/events/stream`.
- **Reconcile health** at `/v1/reconcile/convergence` (see [The reconcile loop](RECONCILERS.md)).

### Coordination

- **Reconcilers.** See [What it reconciles today](RECONCILERS.md#what-it-reconciles-today).
  `cogos reconcile --help` lists what your build registers.
- **Sessions and handoffs.** A session registry and a handoff registry with
  atomic first-wins claims, enforced at the bus. The bus is the source of truth;
  the registries are rebuilt from it on startup.
- **MCP Streamable HTTP** at `POST /mcp` (JSON-RPC 2.0, sessions with a
  30-minute idle expiry). Frequently used tools are listed directly; the rest
  are discoverable through `cog_tool_search` and callable through
  `cog_tool_invoke`.
- **Config API.** Read, merge-patch (RFC 7396), and roll back config over MCP
  or REST, with atomic writes and rotating backups.


## Exposure surfaces

| Lane | What it captures | MCP tool | HTTP | On disk |
|------|------------------|----------|------|---------|
| **Ledger** | Durable hash-chained events (turns, config changes, tool calls, state changes) | `cog_read_ledger` | `GET /v1/ledger` (`?verify_chain=true`) | Append-only chain |
| **Traces** | Attention events, tool-call activity, internal requests | `cog_search_traces` | `GET /v1/traces` | `.cog/run/*.jsonl` |
| **Kernel log** | Structured runtime logs | `cog_tail_kernel_log` | `GET /v1/kernel-log` | `.cog/run/kernel.log.jsonl` |

The event bus is a fourth surface for real-time subscribers: SSE at
`/v1/bus/:id/events/stream`, plus the `cog_tail_events` and `cog_read_events`
MCP tools.

## Library packages (pkg/)

Importable Go packages in a `go.work` multi-module workspace. The ones most
useful outside the kernel:

| Package | What it provides |
|---------|-----------------|
| `pkg/reconcile` | The `Reconcilable` interface, plan/action types, registry, topological ordering |
| `pkg/cogblock` | Content-addressed block format and the hash-chained ledger (canonicalization, chain verify) |
| `pkg/coordination` | Claim, handoff, and broadcast primitives |
| `pkg/bep` | Block Exchange Protocol types for node-to-node sync |
| `pkg/modality` | Module interface, bus, and channels for voice and other media |
| `pkg/cogfield` | Graph types over workspace documents |
| `pkg/uri` | `cog:` URI parsing and namespaces |
| `pkg/skills` | Skill discovery and frontmatter parsing |
| `pkg/substrate` | Umbrella module re-exporting the substrate-shaped packages |

Smaller utilities: `pkg/alias`, `pkg/filelock`, `pkg/pathsafe`,
`pkg/cogdoc_review`.


## Maintenance agent

Most of the time nothing intelligent happens. Each tick, the kernel probes every
reconciler and runs deterministic self-heal on the unhealthy ones (plans are
pure diffs, no model involved). Only if something stays unhealthy, or a trigger
is pending, does it escalate to a small agent running inside the process:

- It calls the local model named by `harness_provider` in config (for example
  an LM Studio backend).
- It assesses the situation and picks one of `sleep`, `observe`, `consolidate`,
  `repair`, `propose`, or `escalate`, then may act using the kernel's own tools
  (memory search and read/write, URI resolution, coherence check, event emit,
  file read and grep, state and field queries).
- A crash in the agent goroutine doesn't take down the kernel.
- It is controllable over MCP (`cog_list_agents`, `cog_get_agent_state`,
  `cog_trigger_agent_loop`, `cog_dispatch_to_harness`) and REST
  (`/v1/agents[/...]`).


## HTTP API

Inference, MCP, most write routes, and most routes that read what the kernel has
stored (conversations, blobs, managed sessions, the ledger, the kernel log, context,
tool calls, bus events, the config) require a grant. The kernel mints one at
first boot and writes it to `~/.cog/vault/node-root-grant` (mode 0600). Send it
as `X-Cogos-Grant`, `Authorization: Bearer`, or `x-api-key`.

| Endpoint | Description |
|----------|-------------|
| `POST /v1/chat/completions` | OpenAI-compatible chat (streaming and non-streaming) |
| `POST /v1/messages` | Anthropic Messages proxy (streaming passthrough) |
| `POST /v1/context/foveated` | Context assembly (the route name predates the current vocabulary) |
| `GET /v1/context` | Current context state |
| `GET /v1/models` | Model menu: intent aliases (`foreground`, `deliberation`, `local`) plus every model a registered provider serves, each with its locality tier and context window |
| `GET /v1/inference` | Inference engines, pinned models, queue, and health on one route |
| `GET /v1/reconcile/convergence` | Per-reconciler cycle time, anomalies, quarantine |
| `GET /v1/reconcile/coherence` | Reconcile-loop coherence summary |
| `POST /v1/reconcile/{type}/resume` | Lift a quarantine by hand |
| `GET /v1/ledger` | Read the ledger; `?verify_chain=true` walks the chain |
| `GET /v1/traces` | Search traces |
| `GET /v1/proprioceptive` | Legacy trace view, kept byte-compatible for the dashboard |
| `GET /v1/kernel-log` | Kernel log tail |
| `GET /v1/vitals` | Node health history |
| `GET /v1/unifi/devices` · `GET /v1/unifi/clients` | Read-only UniFi gateway inventory for periodic observers; needs a grant with the `network:read` scope, even for GET (see [internal/unifi/README.md](../internal/unifi/README.md)) |
| `GET /v1/conversation` | Turn history with full prompt and response text |
| `GET /v1/tool-calls` | Tool-call records and correlation state |
| `GET /v1/config` · `PATCH /v1/config` | Read or merge-patch configuration |
| `POST /v1/config/rollback` | Restore a previous backup |
| `GET /v1/agents` · `GET /v1/agents/:id/state` · `POST /v1/agents/:id/trigger` | Agent control |
| `GET /v1/dispatch-jobs/{id}` | Poll a dispatched job |
| `POST /v1/sessions/register` · `POST /v1/sessions/{id}/heartbeat` · `POST /v1/sessions/{id}/end` | Session lifecycle |
| `GET /v1/sessions/presence` | Active-session roster |
| `POST /v1/handoffs/offer` · `POST /v1/handoffs/{id}/claim` · `POST /v1/handoffs/{id}/complete` · `GET /v1/handoffs` | Handoffs between sessions (first claim wins) |
| `GET /v1/claude-code/projects` · `POST /v1/claude-code/spawn` | List Claude Code projects and sessions; spawn or resume one |
| `GET /v1/bus/:id/events/stream` | SSE stream of bus events |
| `GET /health` | Liveness (identity, state, trust); no grant needed |
| `GET /` | Embedded dashboard |
| `POST /mcp` · `DELETE /mcp` | MCP Streamable HTTP |

### MCP tools

| Group | Tools |
|-------|-------|
| **Observability** | `cog_read_ledger`, `cog_search_traces`, `cog_tail_kernel_log`, `cog_tail_events`, `cog_read_events`, `cog_vitals_window` |
| **Conversations and tool calls** | `cog_read_conversation`, `cog_read_tool_calls`, `cog_tail_tool_calls`, `cog_search_conversations`, `cog_get_conversation_turn`, `cog_list_conversations` |
| **Agents and dispatch** | `cog_list_agents`, `cog_get_agent_state`, `cog_trigger_agent_loop`, `cog_dispatch_to_harness`, `cog_poll_dispatch` |
| **Config** | `cog_read_config`, `cog_write_config`, `cog_rollback_config` |
| **Sessions and handoffs** | `cog_register_session`, `cog_heartbeat_session`, `cog_end_session`, `cog_list_sessions`, `cog_fork_session`, `cog_offer_handoff`, `cog_claim_handoff`, `cog_complete_handoff`, `cog_list_handoffs` |
| **Memory** | `cog_search_memory`, `cog_read_cogdoc`, `cog_write_cogdoc`, `cog_patch_frontmatter`, `cog_check_coherence`, `cog_memory_toc`, `cog_memory_index`, `cog_resolve_uri` |
| **Architecture docs** (decision records, found by name) | `cog_architecture_search`, `cog_architecture_list`, `cog_architecture_read`, `cog_architecture_resolve`, `cog_architecture_propose`, `cog_architecture_write`, `cog_architecture_audit`, `cog_architecture_project` |
| **Context and workspace** | `cog_assemble_context`, `cog_ingest`, `cog_query_field`, `cog_get_state`, `cog_emit_event`, `cog_read_file`, `cog_grep_files`, `cog_render_peer_awareness_packet` |
| **Experiments** | `cog_run_experiment`, `cog_list_experiments`, `cog_get_experiment_status`, `cog_pin_baseline` |
| **Catalog** | `cog_tool_search`, `cog_tool_invoke` |
| **UniFi gateway** (read-only, network admins only; see [internal/unifi/README.md](../internal/unifi/README.md)) | `cog_unifi_status`, `cog_unifi_sites`, `cog_unifi_devices`, `cog_unifi_clients`, `cog_unifi_networks`, `cog_unifi_wifi`, `cog_unifi_wans`, `cog_unifi_firewall` |
| **Voice (Mod³ bridge)** | `mod3_speak`, `mod3_stop`, `mod3_voices`, `mod3_status`, `mod3_tail_logs`, `mod3_register_session`, `mod3_deregister_session`, `mod3_list_sessions` |

### Providers

Adapters for OpenAI-compatible servers (LM Studio and others), a supervised MLX
server, Anthropic, Claude via local OAuth, Claude Code, Codex, and pi, plus
vLLM scaffolding. New providers implement
[a small interface](writing-a-provider.md); `default_options` in config
shapes requests per provider.

## Logs and troubleshooting

The kernel writes structured logs (JSON, one record per line) to
`<workspace>/.cog/run/kernel.log.jsonl`:

```sh
tail -f /your/workspace/.cog/run/kernel.log.jsonl | jq -c .
```

The same log is available over MCP (`cog_tail_kernel_log`) and HTTP
(`GET /v1/kernel-log`). `cogos doctor` checks build tags, providers, endpoints,
and credentials in one pass.
