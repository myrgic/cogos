# RFC-0010: Lossless Inference Gateway

| Field    | Value |
|----------|-------|
| Status   | Draft |
| Author   | @chazmaniandinkle |
| Created  | 2026-12-08 |
| Tracking | TBD |
| Relates  | [RFC-0007 named-provider dispatch](0007-dispatch-provider-override.md), [RFC-0008 inference control plane](0008-inference-control-plane.md), [RFC-0009 consolidated MCP transport](0009-consolidated-mcp-transport.md), [PROVIDER-SPEC](../PROVIDER-SPEC.md) |

## Summary

The kernel already serves `POST /v1/messages` and `POST /v1/chat/completions` and routes
them to every provider the node has. What it does not do is carry a turn through without
losing parts of it, say what it changed, or keep a record of what each model was shown.

This RFC adds a gateway layer to the kernel with four parts:

1. **One lossless turn format** (`internal/gateway`), a superset of Anthropic Messages,
   OpenAI Chat Completions and OpenAI Responses: items (the Responses idea) of typed parts
   (the Messages idea), with opaque reasoning that keeps its provenance.
2. **Inbound and outbound adapters** for all three wire formats, including a new
   `POST /v1/responses` endpoint and a Responses outbound for OpenAI-compatible providers.
   Translation always goes through the core, never format to format.
3. **Feature negotiation.** Each route declares which features it carries. A feature the
   route lacks is passed, emulated, degraded with a note, or rejected; never dropped
   without a trace. Notes go back on the reply (`_meta.degraded` and `X-Cogos-Degraded`).
4. **Read receipts.** Every forwarded context window is stored as content-addressed blocks
   and logged as a receipt of block hashes, so any model call can be replayed exactly and a
   100k-token window costs a few hundred bytes when it repeats the last one.

It also adds a `relay` tool to the Stage MCP connector so artifact pages (which cannot fetch
other hosts) can reach the gateway through the connector, the same way `seat_proxy.py`
already forwards ACP seats.

## 1. Motivation

What is lost today, by file:

| Where | What happens | Effect |
|---|---|---|
| `serve_anthropic.go` `anthropicToOpenAIRequest` | Messages requests are rewritten into the Chat Completions shape, then into `CompletionRequest` | Everything Chat Completions lacks is gone before routing |
| `provider.go` `CompletionRequest` / `ProviderMessage` | String content, text and image parts only, tool arguments as strings, reasoning as one string | No signatures, documents, citations, cache breakpoints, effort, structured output, server-tool blocks |
| `anthropic_normalize.go` I6 | Strips **every** thinking and redacted_thinking block | A Claude tool loop through the kernel loses its reasoning each turn |
| `router.go` fallback chain | A request can land on another provider with no flag on the reply | `eclipse_inference.py` has to sniff the `model` field to notice a cloud fallback |
| ledger `cogblock.ingest` | Records `message_count`, not the window | No way to say what a model saw on a given call; `/v1/debug/last` keeps one snapshot |
| — | No `/v1/responses` | Codex-style and Responses-only clients cannot point their base URL at the node |

The three formats are alternatives at one layer (the model call), so they translate rather
than stack. Each has features the others lack: Messages has signed thinking, explicit
`cache_control`, citations, server tools, mid-conversation system messages and refusal
categories; Responses keeps state on the server, returns typed items, carries reasoning as
`encrypted_content`; Chat Completions has `n` and logprobs but no returned reasoning.

## 2. The turn format

```
Request
  model, conversation, instructions
  items[]  { role: user | assistant | system | tool, parts[] }
    parts  text{text, citations?} · image{source} · document{source, title, citations?}
           tool_call{id, name, input (object), raw? (exact text when not valid JSON)}
           tool_result{call_id, parts[], is_error}
           reasoning{provider, model, conversation, summary?, opaque}
           server_tool{provider, kind, opaque} · cache_mark{ttl?} · stage_context{events, rev}
           refusal{text}
  tools[] {name, description, schema, strict?, hints?}   hosted_tools[] {provider, type, raw}
  settings  max_output, effort, output_schema, json_object, tool_choice, parallel_tools,
            stop, n, temperature, top_p, logprobs, stream, passthrough (same-format only)
  meta      inbound format, strict, agent, previous_response_id, store

Reply
  items[], stop{reason: end|max_tokens|tool_calls|refusal|pause|stop_sequence|content_filter, raw, detail}
  usage{input, output, cache_read, cache_write, reasoning}, degraded[{feature, action, why}]
```

Stream events are the same parts as deltas: `start`, `part_start`, `text_delta`,
`tool_args_delta`, `reasoning_delta`, `part_end`, `usage`, `end`.

## 3. Rules

**Reasoning never crosses providers or models.** A reasoning part is replayed only to the
provider and model that produced it (and only within its conversation). Provenance is kept
by the gateway keyed on the provider's own token (Anthropic signature or redacted data,
Responses `encrypted_content`). When a reply goes back in a format that cannot carry its
reasoning (Chat Completions, or a Claude reply to a Responses caller), the reasoning is
stashed against the assistant turn (its text and tool-call ids) and re-attached when that
turn comes back. On the lossless path this replaces I6's strip-all; the legacy path keeps I6.

**Translation goes through the core only.** Adding a format is two adapters, not n.

**Negotiation, per feature.** Defaults per provider kind:

| Feature | Anthropic | OpenAI Chat | OpenAI Responses |
|---|---|---|---|
| temperature, top_p | degrade (API version 2026-10-21 rejects them) | pass | pass |
| forced tool choice | emulate on models that reject it (auto plus an instruction) | pass | pass |
| cache breakpoints | pass | emulate (`prompt_cache_key`) | emulate |
| n > 1 | emulate (parallel calls, non-streaming) | pass | emulate |
| stop sequences | pass | pass | degrade |
| images in tool results | pass | degrade (text marker) | pass |
| tool error flag | pass | emulate (`Error:` prefix) | emulate |
| document citations | pass | degrade | degrade |
| hosted tools | own provider only, else reject | | |

Routes may override any entry. A **pinned** route takes only its own format and turns every
degrade into a reject. `X-Cogos-Strict: true` (alias `x-hub-strict`) does the same per call.

**Receipts never bump a content revision.** They are an attention stream, not content.

## 4. Where it plugs into the kernel

| Piece | Location |
|---|---|
| Turn format, adapters, negotiator, store, receipts, HTTP orchestration | new `internal/gateway` package; no engine imports |
| `POST /v1/responses`, `GET /v1/responses/{id}` | `internal/engine/serve_gateway.go`. Same `inference` grant scope as the other two routes, loopback-only CORS tier, the same deny-policy checks before and after model resolution. A stored response is readable and continuable only by the agent that created it. |
| Lossless path for `/v1/messages` and `/v1/chat/completions` | `serve_anthropic.go`, `serve.go handleChat`, right after routing: when the request sends `X-Cogos-Gateway: lossless`, or `gateway_lossless: true` is set in kernel config and the request takes the clean-transport path, and the routed provider implements `GatewayRouter`. Otherwise nothing changes. |
| `GatewayRouter` interface | `internal/engine/gateway_provider.go`: `GatewayRoute(ctx, model) (gateway.Route, error)`. A provider describes its wire format, endpoint and auth headers; the gateway makes the HTTP call. Implemented by the API-key Anthropic provider (Messages) and the OpenAI-compatible provider (Chat Completions, or Responses with `gateway: {wire: openai-responses}` in `providers.yaml`). |
| Per-provider gateway config | optional `gateway:` block on a provider: `wire`, `pinned`, `features` (per-feature `pass`/`emulate`/`degrade`/`reject` overrides). |
| Receipts | every gateway call, including failed ones; blocks under `.cog/run/gateway/blocks/` (separate from `.cog/blobs/` so window blocks do not flood its manifest), receipts in `.cog/run/gateway/receipts.jsonl`, and an `inference.receipt` ledger event per call with counts and ids only, never content. `COGOS_GATEWAY_STORE_KEY` seals blocks, stored responses and index values with AES-256-GCM. |
| Relay tool | `stage-python/mcp_connector.py`: `inference_relay {format, body, strict}` forwards to the kernel with the stage's inference grant, like `seat_proxy.py` |

Not on the lossless path yet, and unchanged: the Claude OAuth subscription provider (its
requests need the Claude Code system prefix and beta set, which is a request change this RFC
does not make silently), CLI providers (claude-code, codex, pi), Ollama's native API, and
every embodied call. Requests that go to those keep the existing `CompletionRequest` path
and do not write receipts yet.

The Anthropic route sends the kernel's pinned `anthropic-version` (the same header every
other Anthropic call in the kernel sends), so the gateway does not change API behavior on
the operator's account. The negotiation table already assumes the stricter
`2026-10-21` rules (no `temperature`, `top_p` or `top_k`), so moving the pin later needs
no table change.

## 5. Phases

1. `internal/gateway` with all adapters, negotiation, provenance, receipts, and tests that
   round-trip tools and streaming through mock providers in every format. **Done in the
   first PR.**
2. `/v1/responses`, `GatewayRouter` on the HTTP providers, opt-in lossless path on the
   Messages and Chat routes. **Done in the first PR.** Remaining: a strict no-fallback
   routing flag, receipts on the legacy path, and the Claude OAuth provider (needs a
   declared, noted request change for its system prefix).
3. Relay tool on the Stage connector. **Separate stage-python PR.**
4. Context assembly on the turn format (embodied calls lossless).

## 6. Open questions

1. **Does the gateway change requests?** Record only (default here), or also append stage
   events at the end of requests for agents that opt in.
2. **Retention of context windows.** Blocks hold file contents and secrets. Proposed:
   private layer, optional AES-GCM at rest, a retention period set in config.
3. **Degrade or reject by default.** This RFC degrades with a note and rejects only on pinned
   routes or strict calls.
4. **Should artifact pages run jobs for the hub** (via `sample`)? Out of scope here.
5. **Which embodiment mode do seats run in?** If Claude seats through `seat_proxy.py` are
   nucleus-bound, they stay on the lossy path until phase 4 unless they send
   `X-Cogos-Gateway: lossless`.
