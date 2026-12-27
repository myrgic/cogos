// serve_grant_auth.go — kernel HTTP write-route grant authentication.
//
// Closes the open CSRF gap documented at length in serve_cors.go's file
// header ("Write-side CSRF is a known, PRE-EXISTING gap"): corsMiddleware
// only ever decided which Access-Control-* headers a RESPONSE carries, never
// whether a request runs — a cross-origin page's CORS-simple POST (or any
// same-origin blind request) reached every mutating handler with no gate at
// all. This file is that gate, per the sealed design in
// cog://mem/procedural/plan-hermes-kernel-loop-wiring (step 5) and the
// operator's move (2026-08-12, verbatim: "can we use the kernel to mint a
// token and store it in the vault and use that to sign the http") — which
// turns out to complete existing machinery rather than add new: board task
// 60 already built kernel-issued ledger-backed identity grants
// (serve_identity_grants.go). This file only wires that machinery onto the
// HTTP request path as middleware, reusing its Verify/VerifyAny logic
// in-process rather than reimplementing any hashing.
//
// Mechanism:
//
//   - Every request whose method is not GET, OR whose path is /mcp
//     (regardless of method — see below), must carry a valid
//     "X-Cogos-Grant: <token>" header. Missing or invalid → 401 with a terse
//     JSON body. Valid means VerifyAny(token) finds a live, unexpired grant
//     anywhere in the registry — this middleware asks "does the caller hold
//     SOME kernel-issued credential", not "which one", so any surface's
//     grant (node-root, a dashboard's own, mod3's own) satisfies it.
//   - /mcp is gated on EVERY method, not just POST/PUT/DELETE, because it is
//     a single JSON-RPC/streamable-HTTP multiplexer — GET /mcp resumes an
//     SSE session, DELETE /mcp tears one down, and POST /mcp carries every
//     tool call including cog_write_cogdoc, the membrane-bypass companion
//     gap this build was explicitly asked to close (see the test file).
//     Carving /mcp out of the blanket "GET routes are exempt" rule below is
//     deliberate, not an oversight.
//   - EXEMPT, unconditionally: GET on any path other than /mcp and
//     /v1/identity/*, GET/HEAD /health, and POST /v1/identity/verify (the
//     verification authority itself — gating it would be circular: a caller
//     with no grant could never learn whether ITS token is valid). The GET
//     exemption has a growing list of carve-outs, all in isGrantExemptRequest;
//     the content reads among them are the ledger query (scope ledger:read)
//     and the content-addressed store (scope blocks:read), which is where
//     stored chats and stored Responses API items can be read back, and the
//     managed-session reads (scope managed-sessions, as for the writes; the
//     event WebSocket's handshake is a GET and is refused before the
//     upgrade), which return prompts, agent text and pending permissions.
//     Raw workspace file reads and the memory search (GET /v1/cogdoc/read,
//     GET /memory/read, GET /memory/search: scope write, as /mcp), the bus
//     event reads (GET /v1/bus/events, /v1/bus/{id}/events, /v1/bus/{id}/stream,
//     /v1/bus/{id}/stats, and the peer-awareness packet GET /v1/peer-awareness,
//     which renders bus coordination bodies: scope bus:read or write), the raw kernel.yaml (GET /v1/config with
//     include_raw_yaml) and the kernel log (GET /v1/kernel-log: scope admin),
//     the pipeline snapshot (GET /v1/debug/*: scope
//     ledger:read), conversation transcripts and the tool-call log
//     (GET /v1/uri/resolve, GET /v1/tool-calls: scope ledger:read) and the
//     attentional field (GET /v1/context, /v1/constellation/*,
//     /v1/hud/state, /v1/observer/state: any live grant) are carved out too.
//     POST /v1/context/foveated, gated as a POST already, needs scope write.
//   - /v1/identity/* is gated on EVERY method, not just writes (ledger L03,
//     audit F1 HIGH). The blanket "GET is exempt" rule above used to cover
//     the identity read routes too, and one of them — the zero-paste
//     primitive — returns a live grant's RAW TOKEN in its response body. The
//     node-root grant is the kernel's admin credential: any unauthenticated
//     process on 127.0.0.1 could GET it and then mint, revoke, or write with
//     full authority, which makes every other check in this file decorative.
//     Carving /v1/identity/* out of the GET exemption closes that. The
//     zero-paste primitive itself is no longer a GET at all — it is
//     POST /v1/identity/grants/current behind this gate (see
//     handleIdentityGrantCurrent), so a raw token never travels in a GET
//     response body regardless of what a future exemption edit does.
//     Bootstrap is unaffected: ensureNodeRootGrant (boot_node_root_grant.go)
//     persists the node-root token to ~/.cog/vault/node-root-grant (0600) at
//     boot, which is where a local consumer with no grant yet reads its
//     first credential — a same-user filesystem read rather than an
//     unauthenticated HTTP read by anything that can open a loopback socket.
//   - SCOPE ENFORCEMENT (ledger L02, audit R-C1). Past this point the
//     presented grant's Scope is no longer documentary: routes classified by
//     requiredScopeForRequest demand a matching scope, and a live grant
//     without it gets 403 insufficient_scope. See that function and
//     grantHasScope for the mapping and the node-root carve-out. The gate
//     fails closed for mutations: a non-GET/HEAD route no rule names needs
//     ScopeWrite, and the few mutating routes that take any live grant are
//     listed, each with its reason, in anyLiveGrantWriteRoutes.
//   - NO bootstrap exemption for POST /v1/identity/grants (mint). An earlier
//     version of this file left the mint route reachable without a grant,
//     reasoning that a brand-new local consumer has no token yet and needs
//     some way to get its first one. That reasoning only ever covered
//     CONFIDENTIALITY (corsLoopbackOnly hides the response body from a
//     cross-origin reader) and missed integrity/availability: an
//     unauthenticated caller — including a blind cross-origin CSRF POST that
//     never reads the response — could mint a superseding grant for
//     surface="node-root" with a different scope than the live one, which
//     invalidates that grant for every OTHER local consumer already caching
//     it (cog-review finding, PR #551, this file:160 as of commit
//     00bc7b2 — see also VerifyAny's doc comment). The exemption was never
//     actually necessary: ensureNodeRootGrant (boot_node_root_grant.go)
//     mints the node-root credential IN-PROCESS at boot, with no HTTP call
//     involved, and every local consumer acquires it from the vault file
//     ~/.cog/vault/node-root-grant (0600, written at boot by ensureNodeRootGrant)
//     or, holding a grant, via POST /v1/identity/grants/current behind the gate
//     (the GET was removed under ledger L03; see below). So POST /v1/identity/grants is gated exactly
//     like every other write route below: it requires a valid presented
//     grant. What used to be the "bootstrap" case is now just "present the
//     node-root token you already fetched via that GET" — indistinguishable
//     from any other authenticated write. grantMintLimiter still runs on
//     this route as defense-in-depth against a script that mints excessively
//     once it does hold a valid grant (cheap to keep, harmless now that the
//     route requires authentication to reach at all).
//   - SURFACE-MATCH on the two admin-shaped routes (mint, revoke): even with
//     the bootstrap exemption gone, VerifyAny alone would let ANY live grant
//     — including one for an unrelated, throwaway surface an authenticated
//     caller minted for itself — mint a grant for a DIFFERENT surface, or
//     revoke node-root's own grant outright (its grant_id was visible via the
//     then-gate-exempt GET /v1/identity/grants; ledger L03 has since put all
//     of /v1/identity/* behind this gate). Closing that residual (cog-review
//     unverified note, PR #551) means handleIdentityGrantMint and
//     handleIdentityGrantRevoke (serve_identity_grants.go) additionally
//     require the presented grant's surface to be "node-root" (the admin
//     surface) or to match the target surface (self-service rotation of a
//     surface's own grant). This is a minimal rule, not a full scope model —
//     Wave 6b is where per-surface authorization gets designed properly; see
//     each handler's doc comment for the exact check. The check applies ONLY
//     while grantAuthDisabled() reports false — an earlier version enforced
//     it unconditionally, which meant Config.WriteRouteGrantAuthDisabled
//     could not actually restore mint/revoke to their pre-gate behavior (the
//     context grant it reads is only ever populated when this middleware
//     runs the real check below), contradicting the disable knob's own
//     contract (cog-review finding, PR #551 round 3).
//
// CSRF threat model: a custom header (X-Cogos-Grant) is not one of the
// Fetch spec's CORS-safelisted headers, so any browser request carrying it
// forces a CORS preflight — and corsMiddleware's OPTIONS handling only
// echoes Access-Control-Allow-Origin for a loopback (or otherwise permitted)
// Origin, so a REMOTE page's preflight for a write route fails at the
// browser and the real request never goes out. That is what actually closes
// the CSRF hole this middleware exists for; the 401 body is defense for the
// same-origin/curl/blind case where no preflight ever ran.
//
// Enforcement can be turned off entirely via
// Config.WriteRouteGrantAuthDisabled (see config.go's doc comment on that
// field for the default-ON / fail-safe rationale) — Boot() logs loudly when
// it is.
package engine

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// grantContextKey is the unexported context-value key grantAuthMiddleware
// uses to hand the presented (already-verified) *IdentityGrant down to
// handlers that need to know WHO is calling, not just THAT the call is
// authenticated — currently handleIdentityGrantMint and
// handleIdentityGrantRevoke's surface-match check (see the file header's
// "SURFACE-MATCH" section). A struct{} key type (rather than a string) so no
// other package can collide with it by accident.
type grantContextKey struct{}

// contextWithGrant returns a copy of ctx carrying grant as the presented,
// verified identity for this request. Called only from grantAuthMiddleware
// once VerifyAny has already succeeded — never set speculatively or before
// verification.
func contextWithGrant(ctx context.Context, grant *IdentityGrant) context.Context {
	return context.WithValue(ctx, grantContextKey{}, grant)
}

// grantFromContext returns the *IdentityGrant grantAuthMiddleware verified
// for this request, if any. Returns (nil, false) for a request that never
// passed through the middleware (e.g. an exempt route, or a unit test that
// wires handlers onto a bare mux without the middleware) — callers must
// treat that the same as "no grant presented," never assume "so anything is
// allowed."
func grantFromContext(ctx context.Context) (*IdentityGrant, bool) {
	grant, ok := ctx.Value(grantContextKey{}).(*IdentityGrant)
	return grant, ok && grant != nil
}

// RequestGrantIdentity names the verified grant a request presented, for
// providers that record who asked for an outbound action. It returns nil
// when the request carried no verified grant. The token is never included.
func RequestGrantIdentity(r *http.Request) map[string]string {
	g, ok := grantFromContext(r.Context())
	if !ok {
		return nil
	}
	out := map[string]string{"grant_id": g.GrantID, "surface": g.Surface}
	if g.Actor != "" {
		out["actor"] = g.Actor
	}
	return out
}

// GrantHeaderName is the header a caller presents a kernel-issued identity
// grant token in. Exported so hook scripts, the dashboard, and tests share
// one literal rather than re-typing "X-Cogos-Grant".
const GrantHeaderName = "X-Cogos-Grant"

// grantTokenFromRequest returns the grant token a request presents, from
// either accepted carrier:
//
//  1. X-Cogos-Grant: <token>            — the kernel's own header (canonical)
//  2. Authorization: Bearer <token>     — the OpenAI-compatible convention
//     (and Anthropic's ANTHROPIC_AUTH_TOKEN path).
//  3. x-api-key: <token>                — the Anthropic SDK's API-key header.
//     A client's Anthropic-provider "API key" field lands HERE, not in
//     Authorization; without this, pointing an Anthropic-shaped client at
//     /v1/messages can never authenticate.
//
// An external client (dsh, Zed, any OpenAI/Anthropic SDK) has exactly one
// auth knob — an "API key" field — and cannot be taught a custom header.
// Pasting the grant into that field is the whole onboarding story for a
// client the kernel did not write.
//
// X-Cogos-Grant wins when both are present. The CSRF threat model in the
// file header is unchanged: neither Authorization nor x-api-key is one of
// the Fetch spec's CORS-safelisted request headers (only Accept,
// Accept-Language, Content-Language, Content-Type-with-simple-values are), so
// a browser request carrying either forces the same preflight that
// corsMiddleware refuses for non-loopback origins. Only the literal "Bearer"
// scheme is honored in Authorization; anything else is treated as absent.
func grantTokenFromRequest(r *http.Request) string {
	if t := r.Header.Get(GrantHeaderName); t != "" {
		return t
	}
	auth := r.Header.Get("Authorization")
	const scheme = "Bearer "
	if len(auth) > len(scheme) && strings.EqualFold(auth[:len(scheme)], scheme) {
		if t := strings.TrimSpace(auth[len(scheme):]); t != "" {
			return t
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// grantMintRequestPath is the one route the bootstrap exemption applies to.
const grantMintRequestPath = "/v1/identity/grants"

// grantVerifyRequestPath is exempt for a different reason (see file header):
// gating the verification authority itself would be circular.
const grantVerifyRequestPath = "/v1/identity/verify"

// mcpRequestPath is gated on every method — see the file header for why it
// is carved out of the blanket GET exemption.
const mcpRequestPath = "/mcp"

// identityRoutePrefix covers every route registered by
// registerIdentityGrantRoutes. Requests under it are gated on EVERY method
// (ledger L03) — the blanket GET exemption does not reach them, because one
// of these routes hands back a live grant's raw token and the rest are the
// mint/revoke/list admin surface.
const identityRoutePrefix = "/v1/identity"

// ─── scopes (ledger L02) ─────────────────────────────────────────────────────
//
// IdentityGrant.Scope existed before this and was purely documentary:
// VerifyAny asked "is this token live" and never looked at Scope, so a grant
// minted for one purpose carried the authority of every purpose. These three
// names are the enforced vocabulary; requiredScopeForRequest maps routes onto
// them and grantAuthMiddleware denies a live-but-wrong-scope grant with 403.
const (
	// ScopeInference authorizes the model-inference routes
	// (POST /v1/chat/completions, POST /v1/messages) — the routes that spend
	// provider tokens and reach an external API on the operator's account.
	ScopeInference = "inference"

	// ScopeWrite authorizes mutation of kernel/workspace state: the config
	// mutation routes and /mcp (which multiplexes cog_write_cogdoc and every
	// other write-capable tool — see requiredScopeForRequest on why the
	// whole multiplexer takes the write requirement rather than per-tool).
	// The raw workspace file reads (GET /v1/cogdoc/read, GET /memory/read)
	// and the memory search (GET /memory/search) take it too, as
	// cog_read_cogdoc does through /mcp, and so does
	// POST /v1/context/foveated, which returns memory excerpts.
	ScopeWrite = "write"

	// ScopeAdmin authorizes the identity/grant surface itself: minting,
	// listing, revoking, and reading a live raw token. This is the
	// credential-issuing authority, so it is deliberately separate from
	// ScopeWrite — a surface that may write cogdocs should not thereby be
	// able to mint itself a grant for any other surface.
	ScopeAdmin = "admin"

	// ScopeManagedSessions authorizes driving kernel-managed agent sessions
	// (ADR-093): create, fork, resume, prompt, cancel, mode, model,
	// permission answers, and detach. Separate from ScopeWrite because a
	// managed session is a live agent with tools: an inference-only or
	// cogdoc-writing grant must not be able to start or steer one. Reading a
	// session (list, one session, events, summary) needs it too: the events
	// are the session's prompts, agent text and tool calls.
	ScopeManagedSessions = "managed-sessions"

	// ScopeRoomsWrite authorizes applying a declared room (the future
	// room-apply route). Reserved ahead of the route so the mapping exists
	// before the first handler does.
	ScopeRoomsWrite = "rooms:write"

	// ScopeRunsWrite authorizes writing to the kernel run board
	// (POST /v1/runs and its sub-routes). Reads need a live grant but no
	// particular scope.
	ScopeRunsWrite = "runs:write"

	// ScopeLedgerAppend authorizes POST /v1/ledger/append -- a generic
	// write primitive into the kernel's hash-chained ledger. Deliberately
	// separate from ScopeWrite: this route can append a chain-valid event
	// into ANY bucket resolveLedgerAppendBucket allows (see its allowlist),
	// which is a materially different blast radius from writing a cogdoc.
	// cog-review (PR #730, 2026-11-19) found the route reachable by any
	// live grant of any scope, because it had no entry in
	// requiredScopeForRequest at all -- the same bug class #346 already
	// fixed once for managed-sessions. Fixing the class here too.
	ScopeLedgerAppend = "ledger:append"

	// ScopeLedgerRead authorizes GET /v1/ledger, the kernel-wide event
	// query. Every stored chat turn and every stored Responses API response
	// is reachable through it (empty session_id means ALL sessions), so it
	// left the blanket GET exemption on the Responses endpoint's first blind
	// review (PR #761). GET /v1/conversation, which rebuilds full chat turns
	// from the same ledger events, and GET /v1/events and /v1/events/stream,
	// whose turn.completed events carry prompt and response previews, need it
	// too, as do GET /v1/debug/last and /v1/debug/context, which carry the
	// latest prompt and context-window previews, GET /v1/uri/resolve, which
	// returns transcript turns for cog:conversations/... URIs, and
	// GET /v1/tool-calls, which returns logged tool-call arguments and output
	// previews from the same ledger. Its own scope rather than
	// ScopeLedgerAppend: reading
	// the whole ledger and appending to an allowlisted bucket are different
	// authorities, and a grant that may append should not thereby read
	// everyone's conversations.
	ScopeLedgerRead = "ledger:read"

	// ScopeBlocksRead authorizes the content-addressed store reads:
	// GET /v1/blobs/{digest}, GET /v1/blocks/{hash}, GET /v1/blocks/manifest,
	// POST /v1/blocks/verify, and the asset observatory's GET /v1/assets and
	// GET /v1/assets/{hash}. Stored Responses API items and every other
	// blob are content-addressed here, so holding a digest used to be the
	// only thing between an unauthenticated local caller and the content;
	// the manifest listed every digest. Block sync between nodes and
	// `cogos blobs remote-hydrate --from` present a grant carrying this scope.
	ScopeBlocksRead = "blocks:read"

	// ScopeRelaySend authorizes the outbound relay routes under /v1/relay/
	// (a Slack post, later a mail send). These speak to people outside the
	// kernel as the kernel's own bot or mail identity, so a grant that may
	// write cogdocs must not thereby be able to post or mail.
	ScopeRelaySend = "relay:send"

	// ScopeStageLocal authorizes a caller to reach the Stage UI listener's
	// /local routes when stage_ui.local_auth is "enforce"
	// (serve_stage_ui_guard.go). Those routes act as the Stage host itself
	// (owner reloads, guard unlock, room posts), so this is deliberately its
	// own scope rather than a reuse of ScopeWrite; the guard also requires the
	// grant to name the actor it acts for (stage_ui.local_actor).
	ScopeStageLocal = "stage:local"

	// ScopeHook authorizes the session-presence calls a Claude Code hook
	// makes (POST /v1/sessions/register, /v1/sessions/{id}/heartbeat and
	// /v1/sessions/{id}/end). A grant holding ScopeWrite satisfies it too
	// (scopeAlternatives). On a grant whose surface is also "hook" it is the
	// hook grant, which gets the exact-shape bus sends and attention signals
	// in serve_hook_scope.go and the canary's probe-bus read in
	// serve_hook_bus_read.go.
	ScopeHook = "hook"

	// ScopeBusRead authorizes the bus event reads: GET /v1/bus/events,
	// /v1/bus/{id}/events[/{seq}], the /v1/bus/{id}/stream SSE feed and
	// /v1/bus/{id}/stats, and the peer-awareness packet
	// (GET /v1/peer-awareness), which renders coordination bodies read off
	// the bus. Bus events carry message bodies (bus_dashboard_chat among
	// them). A grant holding ScopeWrite satisfies it too
	// (scopeAlternatives). The hook grant reads one bus without it
	// (serve_hook_bus_read.go).
	ScopeBusRead = "bus:read"

	// ScopeBlocksWrite lifts the body cap on PUT /v1/blocks/{hash} from
	// Config.BlockPutMax to Config.BlockPutLargeMax (model shards). The PUT
	// itself takes any live grant (anyLiveGrantWriteRoutes); this scope only
	// decides how large a body the handler accepts. A grant holding
	// ScopeWrite satisfies it too (scopeAlternatives).
	ScopeBlocksWrite = "blocks:write"

	// ScopeNetworkRead authorizes the read-only network-observation routes
	// (GET /v1/unifi/*): the LAN's device and client inventory. It is its
	// own scope, carved out of the blanket GET exemption, so a periodic
	// observer can hold exactly this and nothing that writes.
	ScopeNetworkRead = "network:read"
)

// scopeAlternatives lists, for a required scope, other scopes that satisfy
// it. A required scope with no entry is satisfied only by itself (and the
// node-root scope, grantHasScope).
var scopeAlternatives = map[string][]string{
	ScopeHook:        {ScopeWrite},
	ScopeBusRead:     {ScopeWrite},
	ScopeBlocksWrite: {ScopeWrite},
}

// grantSatisfiesScope reports whether g may act under want: it holds want
// itself (grantHasScope) or one of want's scopeAlternatives.
func grantSatisfiesScope(g *IdentityGrant, want string) bool {
	if grantHasScope(g, want) {
		return true
	}
	for _, alt := range scopeAlternatives[want] {
		if grantHasScope(g, alt) {
			return true
		}
	}
	return false
}

// ScopeStageKeys is declared in serve_share_links.go.

// managedSessionsRoutePrefix and roomsRoutePrefix are the route families
// ScopeManagedSessions and ScopeRoomsWrite guard. Both are gated on every
// method. A managed-session read needs the same scope as a write; a room read
// needs a live grant and is member-checked in its handler.
const (
	managedSessionsRoutePrefix = "/v1/managed-sessions"
	roomsRoutePrefix           = "/v1/rooms"
)

// managedSessionClassesPath lists the runtime classes and their readiness, no
// session content. Any live grant may read it; the handler shows a grant only
// the classes it may use.
const managedSessionClassesPath = managedSessionsRoutePrefix + "/classes"

// isManagedSessionsRoutePath reports whether path is in the
// /v1/managed-sessions route family, matched on a segment boundary.
func isManagedSessionsRoutePath(path string) bool {
	return path == managedSessionsRoutePrefix || strings.HasPrefix(path, managedSessionsRoutePrefix+"/")
}

// isRoomsRoutePath reports whether path is in the /v1/rooms route family.
// Matched exactly or as a path-segment boundary so a hypothetical
// "/v1/roomsfoo" route is not silently swept in.
func isRoomsRoutePath(path string) bool {
	return path == roomsRoutePrefix || strings.HasPrefix(path, roomsRoutePrefix+"/")
}

// isRoomKernelWriteRequest reports whether r targets one of the two
// kernel-authored room write routes: POST /v1/rooms (create a room) and
// POST /v1/rooms/{room}/ops (apply a board item op). Those two are ordinary
// kernel write routes — a trusted local client presents a grant and the kernel
// signs on its own device log (serve_rooms.go) — so a request carrying no
// credential at all is the write routes' 401 missing_grant. Every other route
// in the /v1/rooms family is member-only and answers a missing credential with
// 403 member_grant_required (see grantAuthMiddleware and serve_rooms.go's
// header).
func isRoomKernelWriteRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	if r.URL.Path == roomsRoutePrefix {
		return true
	}
	return strings.HasPrefix(r.URL.Path, roomsRoutePrefix+"/") && strings.HasSuffix(r.URL.Path, "/ops")
}

// relayRoutePrefix is the outbound relay route family (internal/providers/
// slackrelay's PostRoute).
const relayRoutePrefix = "/v1/relay"

// isReadMethod reports whether method is GET or HEAD (ServeMux serves HEAD
// with the GET handler).
func isReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

// requiredScopeForRequest returns the scope a caller's grant must carry to
// reach r, or "" when liveness alone suffices.
//
// FAIL CLOSED for mutations. A non-GET/HEAD request that no rule in
// classifyRequestScope names needs ScopeWrite. Before this default the
// function returned "" for every route it did not map, and grantHasScope(g,
// "") passes, so a grant of ANY scope (a hook's ["hook"], a send-only
// ["relay:send"]) reached every unmapped mutating route, the execution
// routes among them (POST /v1/claude-code/spawn ran an unrestricted Claude
// Code CLI). A mutating route that really should take any live grant is
// listed in anyLiveGrantWriteRoutes with the reason, and
// TestRequiredScope_EveryMutatingRouteIsMapped fails when a registered
// mutating route is neither mapped nor listed there.
//
// GET/HEAD keep "" when unmapped: the reads that need a scope are named
// below, and most GETs are exempt from the gate entirely
// (isGrantExemptRequest).
//
// The classification is intentionally coarse and path-prefix-driven, because
// this runs in middleware that must not consume r.Body: /mcp carries a
// JSON-RPC envelope naming the tool, but reading it here would break the
// downstream handler, so the whole multiplexer takes the strictest
// requirement of the tools it can dispatch (ScopeWrite). A read-only MCP
// caller therefore needs a write-scoped grant; that is the conservative
// direction of the error, and the per-tool split belongs in the MCP dispatch
// layer where the tool name is already parsed. The same holds for
// POST /v1/bus/send, whose bus_id (bus_dashboard_chat reaches the kernel
// agent) is in the body.
func requiredScopeForRequest(r *http.Request) string {
	scope, mapped := classifyRequestScope(r)
	if !mapped && !isReadMethod(r.Method) {
		return ScopeWrite
	}
	return scope
}

// GrantGateRule reports the grant gate's rule for a request to target (a
// path, optionally with a query) with method, for route audits outside this
// package (cmd/cogos's route walk): the scope a grant must carry ("" = any
// live grant), whether a rule names the request (false = only the
// fail-closed default covers it), and whether the request is exempt from the
// gate. The exemptions that depend on configuration (native consent, typed
// approvals, the disable knob) are not reflected.
func GrantGateRule(method, target string) (scope string, explicit, exempt bool) {
	r, err := http.NewRequest(method, target, nil)
	if err != nil {
		return ScopeWrite, false, false
	}
	if isGrantExemptRequest(r) {
		return "", true, true
	}
	scope, explicit = classifyRequestScope(r)
	if !explicit && !isReadMethod(method) {
		scope = ScopeWrite
	}
	return scope, explicit, false
}

// anyLiveGrantRoute is one mutating route that accepts any live grant on
// purpose. Pattern is the mux pattern as registered ("POST /v1/x/{id}").
type anyLiveGrantRoute struct {
	Pattern string
	Why     string
}

// anyLiveGrantWriteRoutes is the whole list of mutating routes that take any
// live grant with no scope. Every entry says why; adding one is a security
// decision, not a default.
var anyLiveGrantWriteRoutes = []anyLiveGrantRoute{
	// The content-addressed store write. The body is hashed while it streams
	// and stored only under its own sha256 (StoreReaderVerified), so a PUT
	// can add bytes but never replace or alter a stored block, and reading
	// anything back needs ScopeBlocksRead. scripts/smoke-model-weight-cache.sh
	// PUTs with whichever grant it is given, documented as node-root or one
	// minted with blocks:read.
	{"PUT /v1/blocks/{hash}", "content-addressed, write-once: a block lands only under its own verified hash, within a body cap that blocks:write raises; reads need blocks:read"},
}

// sessionPresenceRoutes are the three session-presence calls
// scripts/hooks/cogos_session_awareness.py makes from Claude Code hooks
// (SessionStart/SubagentStart register, UserPromptSubmit/SessionEnd
// heartbeat, SubagentStop end). They take ScopeHook, which ScopeWrite also
// satisfies. The handlers bind a row to the surface of the grant that
// registered it (serve_sessions_mgmt.go). Fork is not here: it pins and branches session
// state, so it takes ScopeWrite.
var sessionPresenceRoutes = []string{
	"POST /v1/sessions/register",
	"POST /v1/sessions/{id}/heartbeat",
	"POST /v1/sessions/{id}/end",
}

// isSessionPresenceRoute reports whether r is one of sessionPresenceRoutes.
// Like isAnyLiveGrantWriteRoute, a path carrying escapes never matches and
// falls through to its family's scope.
func isSessionPresenceRoute(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	for _, p := range sessionPresenceRoutes {
		if routePatternMatches(p, r.Method, r.URL.Path) {
			return true
		}
	}
	return false
}

// routePatternMatches reports whether method and path match a mux pattern of
// the form "METHOD /a/{x}/b": the method exactly, then segment by segment,
// a "{name}" segment matching any one non-empty segment. A pattern ending in
// "/" is not matched as a prefix here; the list above holds exact routes.
func routePatternMatches(pattern, method, path string) bool {
	pm, pp := splitRoutePattern(pattern)
	if pm != method {
		return false
	}
	ps, rs := strings.Split(pp, "/"), strings.Split(path, "/")
	if len(ps) != len(rs) {
		return false
	}
	for i, seg := range ps {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			if rs[i] == "" {
				return false
			}
			continue
		}
		if seg != rs[i] {
			return false
		}
	}
	return true
}

// isAnyLiveGrantWriteRoute reports whether r is one of anyLiveGrantWriteRoutes.
// The match is on the decoded path while the mux routes the escaped one, so a
// request whose path carries escapes (RawPath set) never matches: it falls
// through to its family's scope instead.
func isAnyLiveGrantWriteRoute(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	for _, rt := range anyLiveGrantWriteRoutes {
		if routePatternMatches(rt.Pattern, r.Method, r.URL.Path) {
			return true
		}
	}
	return false
}

// executionRoutePrefixes are the route families that run an agent, a
// harness or a skill on the node (serve_agents.go, serve_claude_code.go,
// serve_skills.go): POST /v1/claude-code/spawn (an unrestricted Claude Code
// CLI), POST /v1/agents/{id}/dispatch (the kernel dispatch harness),
// POST /v1/agent/trigger and /v1/agents/{id}/tick (a kernel agent cycle) and
// POST /v1/skills/{name}/exec (a skill's entry point, when enable_skill_exec
// is on). Their mutating methods take ScopeWrite: that is the scope /mcp
// takes, and /mcp already reaches the same machinery through
// cog_dispatch_to_harness and cog_trigger_agent_loop, so a narrower scope on
// these routes would hold nothing /mcp does not already give a write grant.
// A dedicated scope (managed-sessions, admin) was considered and not used:
// managed-sessions admits class-scoped grants (managed-sessions:class:x) to
// its route gate and an unclassed, unrestricted CLI is wider than any class;
// admin is the credential-issuing authority and would refuse the write
// grants that can already dispatch through /mcp.
var executionRoutePrefixes = []string{"/v1/claude-code", "/v1/agents", "/v1/agent", "/v1/skills"}

// sessionCoordinationPrefixes are the session-management families whose
// mutating routes take ScopeWrite: the bus (POST /v1/bus/open, /v1/bus/send,
// DELETE /v1/bus/consumers/; a send to bus_dashboard_chat starts a kernel
// agent cycle, dashboard_inlet.go), handoffs between sessions, channel
// sessions (forwarded to mod3) and the rest of /v1/sessions (fork). The three
// session-presence routes are carved out first (anyLiveGrantWriteRoutes).
var sessionCoordinationPrefixes = []string{"/v1/bus", "/v1/handoffs", "/v1/channel-sessions", "/v1/sessions"}

// classifyRequestScope is requiredScopeForRequest before the fail-closed
// default: it returns the scope a rule assigns to r and mapped true, or
// mapped false when no rule names r.
func classifyRequestScope(r *http.Request) (string, bool) {
	path := r.URL.Path

	// Outbound relay (Slack post, mail send): every method.
	if path == relayRoutePrefix || strings.HasPrefix(path, relayRoutePrefix+"/") {
		return ScopeRelaySend, true
	}

	// Identity/grant surface — the credential-issuing authority.
	// POST /v1/identity/verify is exempt from the gate entirely (see
	// isGrantExemptRequest) so it never reaches this function; listed here
	// only so the mapping reads as complete.
	if isIdentityRoutePath(path) {
		return ScopeAdmin, true
	}

	// Service control: start/stop/restart/enable/disable declared services
	// (serve_services.go). These act on processes outside the kernel —
	// including agent gateways — so they are admin-shaped, not plain writes.
	// GET /v1/services* stays exempt via the blanket GET rule.
	if strings.HasPrefix(path, "/v1/services/") && r.Method != http.MethodGet {
		return ScopeAdmin, true
	}

	// Stage UI listener control on the main listener
	// (serve_stage_ui_kernel_routes.go): reloading the owned prefixes moves
	// Stage route groups between the kernel and the Python Stage, so it is
	// admin-shaped.
	if path == stageUIReloadPath {
		return ScopeAdmin, true
	}

	// Internal OAuth routes (serve_oauth.go): consent, introspect, admin.
	if isOAuthInternalPath(path) {
		return oauthRequiredScope(path), true
	}

	// Network observation (internal/unifi): every method, including reads.
	if isNetworkRoutePath(path) {
		return ScopeNetworkRead, true
	}

	// Share-link store (serve_share_links.go): every method, including reads.
	if path == shareLinkRoutePrefix || strings.HasPrefix(path, shareLinkRoutePrefix+"/") {
		return ScopeStageKeys, true
	}

	// IRC seat keys (serve_stage_irc_keys.go): issuing a credential.
	if path == stageIRCKeysRoute || strings.HasPrefix(path, stageIRCKeysRoute+"/") {
		return ScopeAdmin, true
	}

	// Stage ownership record (serve_stage_ownership.go). A read needs any
	// live grant (the family is carved out of the blanket GET exemption); a
	// flip decides which side writes a room or group, so it needs ScopeAdmin.
	if isStageOwnershipRoutePath(path) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return "", true
		}
		return ScopeAdmin, true
	}

	// Stage import (serve_stage_import_access.go): it writes the live room,
	// binding, share-link and room-map stores from a Python STATE copy, so
	// every method, reads included, sits with the credential-issuing
	// authority.
	if isStageImportRoutePath(path) {
		return ScopeAdmin, true
	}

	// Managed sessions, every method: the writes (create/fork/resume/prompt/
	// cancel/mode/model/permission/detach) and the reads (list, one session,
	// events, summary). Before this mapping the function returned "" for the
	// whole family, and grantHasScope(g, "") passes, so any live grant of any
	// scope could drive any session. The class list alone keeps to a live
	// grant (managedSessionClassesPath).
	if isManagedSessionsRoutePath(path) {
		if path == managedSessionClassesPath && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			return "", true
		}
		return ScopeManagedSessions, true
	}

	// Room board (serve_rooms.go). Reads are member-gated too, but that is
	// enforced in the handlers (which know the room's spec); this mapping
	// only scopes the writes. The whole family is carved out of the blanket
	// GET exemption so a read still requires a live grant.
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		(path == roomsRoutePrefix || strings.HasPrefix(path, roomsRoutePrefix+"/")) {
		return ScopeRoomsWrite, true
	}

	// Run board writes (serve_runs.go).
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		(path == runsRoutePrefix || strings.HasPrefix(path, runsRoutePrefix+"/")) {
		return ScopeRunsWrite, true
	}

	// Ledger append + its read-back. Both methods, not just the write: the
	// read-back path (/v1/ledger/entry) exists specifically to verify an
	// append this grant made, so gating only the POST would let an
	// unrelated caller read any bucket's content back once another grant
	// has written it.
	if path == "/v1/ledger/append" || path == "/v1/ledger/entry" || path == "/v1/ledger/entries" {
		return ScopeLedgerAppend, true
	}

	// Ledger query and the content-addressed store reads (see the two scopes'
	// doc comments). isGrantExemptRequest carves these out of the blanket
	// GET exemption, so the mapping is reached on GET as well.
	if isLedgerContentRead(path) {
		return ScopeLedgerRead, true
	}
	if isBlockStoreReadRequest(r) {
		return ScopeBlocksRead, true
	}

	// Raw workspace file reads (operator memory under cog:mem/) take the
	// scope /mcp takes, so they give no more than cog_read_cogdoc already
	// gives a write-scoped grant. The pipeline snapshot carries the latest
	// prompt and context-window previews, the same content as the ledger
	// query. The attentional field (paths and scores) needs a live grant
	// and no scope.
	if isMemoryContentRead(path) {
		return ScopeWrite, true
	}
	if isDebugSnapshotRead(path) {
		return ScopeLedgerRead, true
	}

	// Conversation transcripts (/v1/uri/resolve answers cog:conversations/...
	// with transcript turns) and the tool-call log (/v1/tool-calls: call
	// arguments, so every cog_write_cogdoc body, and output previews) are
	// ledger-class content, read from the same records /v1/ledger and
	// /v1/conversation gate behind ledger:read. The whole route takes the
	// scope, not only the content-bearing queries: a route-level rule cannot
	// drift from what the handler decides to return.
	if isLedgerClassRead(path) {
		return ScopeLedgerRead, true
	}

	// Foveated context assembly returns memory descriptions and body
	// excerpts, so it takes the scope the raw cogdoc read takes.
	if path == foveatedContextPath {
		return ScopeWrite, true
	}

	// Inference: the routes that spend provider tokens. /v1/responses/{id}
	// reads back stored conversation content from the same surface, so it
	// carries the same scope.
	if path == "/v1/chat/completions" || path == "/v1/messages" ||
		path == "/v1/responses" || strings.HasPrefix(path, "/v1/responses/") {
		return ScopeInference, true
	}

	// The bus event reads (ScopeBusRead) and the reads that sit with the
	// admin authority: the raw kernel.yaml (GET /v1/config?include_raw_yaml)
	// and the kernel log. isGrantExemptRequest carves them out of the GET
	// exemption.
	if isReadMethod(r.Method) {
		if isBusContentRead(path) {
			return ScopeBusRead, true
		}
		if isRawConfigRead(r) || path == kernelLogPath {
			return ScopeAdmin, true
		}
	}

	// Writes: config mutation, and the MCP multiplexer (cogdoc writes and
	// every other mutating tool arrive here).
	if path == mcpRequestPath {
		return ScopeWrite, true
	}
	if strings.HasPrefix(path, "/v1/config") {
		return ScopeWrite, true
	}
	if strings.HasPrefix(path, "/v1/settings/") {
		return ScopeWrite, true
	}

	// Everything below names mutating routes only; their reads keep the
	// unmapped "" (and are mostly exempt from the gate).
	if isReadMethod(r.Method) {
		return "", false
	}

	// Session presence (sessionPresenceRoutes), before the /v1/sessions
	// family below.
	if isSessionPresenceRoute(r) {
		return ScopeHook, true
	}

	// The explicit any-live-grant writes (see anyLiveGrantWriteRoutes for
	// why each is there). Checked before the families they sit in.
	if isAnyLiveGrantWriteRoute(r) {
		return "", true
	}

	// Execution: spawn, dispatch, trigger, tick, skill exec.
	if matchesAnyRoutePrefix(path, executionRoutePrefixes...) {
		return ScopeWrite, true
	}

	// Session coordination: the bus, handoffs, channel sessions, fork.
	if matchesAnyRoutePrefix(path, sessionCoordinationPrefixes...) {
		return ScopeWrite, true
	}

	// The attention signal (POST /v1/attention) boosts documents in the
	// attentional field, which decides what context assembly puts into the
	// next prompt, so it takes the scope the field-shaping writes take.
	if path == "/v1/attention" {
		return ScopeWrite, true
	}

	// The reconcile resume lever (POST /v1/reconcile/{type}/resume, opt-in
	// via enable_reconcile_control) lifts a provider's quarantine and queues
	// an immediate reconcile cycle. ScopeWrite, as the config mutation
	// routes behind enable_config_mutation take.
	if matchesAnyRoutePrefix(path, "/v1/reconcile") {
		return ScopeWrite, true
	}

	// PUT /v1/blocks/{hash} is listed above; the block-store reads are
	// mapped further up (isBlockStoreReadRequest).

	return "", false
}

// grantHasScope reports whether g may act under want.
//
// Fail-closed: a grant whose Scope list does not contain want is denied,
// including a grant with an empty Scope list. The one carve-out is
// nodeRootScope — the kernel's own bootstrap credential (see
// boot_node_root_grant.go) is the root authority and retains every scope.
// That carve-out is matched on the SCOPE STRING rather than the surface name
// so a node-root grant reconstructed from a pre-L02 ledger (minted with
// scope ["node-root"] and reused, not re-minted, across restarts by
// MintOrReuse) keeps working without a ledger migration.
func grantHasScope(g *IdentityGrant, want string) bool {
	if want == "" {
		return true
	}
	if g == nil {
		return false
	}
	for _, have := range g.Scope {
		if have == want || have == nodeRootScope {
			return true
		}
	}
	return false
}

// ScopeManagedSessionsClassPrefix narrows a grant to named runtime classes
// (rooms RFC §5.2): "managed-sessions:class:chat" lets a surface create and
// drive sessions of class "chat" and nothing else; "managed-sessions:class:*"
// is every class. A grant carrying the bare ScopeManagedSessions (or the
// node-root scope, or the legacy write exception) is unscoped: it may use any
// class, including the default class a request without "class" gets. A grant
// with ONLY class scopes may never touch a classless session.
const ScopeManagedSessionsClassPrefix = ScopeManagedSessions + ":class:"

// classScopedManagedSessions lets a grant holding only class scopes through
// the coarse managed-sessions route gate. Which sessions it may then touch is
// decided per class by managedSessionClassAuthority.
func classScopedManagedSessions(g *IdentityGrant, want string) bool {
	if want != ScopeManagedSessions || g == nil {
		return false
	}
	for _, have := range g.Scope {
		if strings.HasPrefix(have, ScopeManagedSessionsClassPrefix) && len(have) > len(ScopeManagedSessionsClassPrefix) {
			return true
		}
	}
	return false
}

// managedSessionClassAuthority returns the predicate "may this caller use
// runtime class c" ("" is the default class). No grant in the context means
// the grant gate is disabled (no route that asks is exempt from it), which is
// unrestricted exactly as before runtime classes existed.
func managedSessionClassAuthority(r *http.Request) func(class string) bool {
	g, ok := grantFromContext(r.Context())
	if !ok {
		return nil
	}
	classes := map[string]bool{}
	for _, have := range g.Scope {
		switch {
		case have == nodeRootScope, have == ScopeManagedSessions, have == ScopeManagedSessionsClassPrefix+"*":
			return nil
		case have == ScopeWrite && g.Actor == "":
			// legacyWriteDrivesManagedSessions: the stage-studio surface grant.
			return nil
		case strings.HasPrefix(have, ScopeManagedSessionsClassPrefix):
			classes[strings.TrimPrefix(have, ScopeManagedSessionsClassPrefix)] = true
		}
	}
	return func(class string) bool { return class != "" && classes[class] }
}

// legacyWriteDrivesManagedSessions is the one compatibility rule for G0: a
// surface grant (no actor) carrying ScopeWrite may still drive managed
// sessions, because the stage's `stage-studio` grant is minted with
// scope ["write"] only and predates ScopeManagedSessions. Precedent says
// write does NOT imply other scopes (grantHasScope is exact-match), so this
// is an explicit, narrow exception rather than a widening of grantHasScope.
// Actor grants never get it: a person's grant must name managed-sessions.
//
// REMOVE FIRST: re-mint stage-studio with ["managed-sessions"] (plus
// whatever else it needs), then delete this function and its call site.
// Logged once per grant so the remaining users are visible.
func legacyWriteDrivesManagedSessions(g *IdentityGrant, want string) bool {
	if want != ScopeManagedSessions || g == nil || g.Actor != "" {
		return false
	}
	for _, have := range g.Scope {
		if have == ScopeWrite {
			if _, seen := legacyWriteGrantsLogged.LoadOrStore(g.GrantID, struct{}{}); !seen {
				slog.Warn("grant-auth: DEPRECATED: surface grant with 'write' scope driving managed sessions; re-mint it with 'managed-sessions'",
					"grant_id", g.GrantID, "surface", g.Surface)
			}
			return true
		}
	}
	return false
}

var legacyWriteGrantsLogged sync.Map

// defaultGrantMintRateLimit and defaultGrantMintRateWindow bound
// POST /v1/identity/grants throughput (see the file header's BOOTSTRAP
// EXEMPTION note). 20/minute comfortably covers every legitimate local
// bootstrap burst (a handful of surfaces each minting once at their own
// startup) while making a blind flood-the-ledger script land well below
// "fills the disk" territory long before an operator would notice the rate
// limit at all.
const (
	defaultGrantMintRateLimit  = 20
	defaultGrantMintRateWindow = time.Minute
)

// grantMintLimiter is a coarse fixed-window rate limiter guarding the
// bootstrap-exempt POST /v1/identity/grants route from being used to flood
// the identity-grants ledger by an unauthenticated (but loopback-bound)
// caller varying surface/scope on every request. Deliberately simple: this
// is a safety net for the loopback threat model, not a general-purpose rate
// limiter — see MintOrReuse's own maxLiveGrantSurfaces cap for the
// complementary "don't grow the live-surface count without bound" defense
// this limiter does not replace.
type grantMintLimiter struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	windowStart time.Time
	count       int
	now         func() time.Time
}

func newGrantMintLimiter(limit int, window time.Duration) *grantMintLimiter {
	return &grantMintLimiter{limit: limit, window: window, now: time.Now}
}

// Allow reports whether one more mint is permitted in the current window,
// consuming one slot if so. Resets the window lazily on first call after it
// elapses rather than running a background ticker.
func (l *grantMintLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= l.window {
		l.windowStart = now
		l.count = 0
	}
	if l.count >= l.limit {
		return false
	}
	l.count++
	return true
}

// grantAuthMiddleware wraps mux (or any handler further down the chain)
// with the X-Cogos-Grant gate described in the file header. It is installed
// INSIDE corsMiddleware — i.e. handler := corsMiddleware(s.grantAuthMiddleware(mux))
// in NewServer — so CORS still owns the OPTIONS preflight short-circuit and
// this middleware never has to special-case OPTIONS itself (corsMiddleware
// never calls next for that method).
// grantAuthDisabled reports whether the write-route grant-auth gate is
// turned off (Config.WriteRouteGrantAuthDisabled — see that field's doc
// comment for the default-ON / fail-safe rationale). This is the single
// source of truth grantAuthMiddleware and the surface-match checks in
// handleIdentityGrantMint/handleIdentityGrantRevoke (serve_identity_grants.go)
// both consult, rather than each re-deriving "is the gate on" from s.cfg
// independently — the two had drifted apart once already (cog-review
// finding, PR #551 round 3): the surface-match check required a
// context-attached grant unconditionally, but grantAuthMiddleware only ever
// populates that context when the gate is ENABLED, so with the knob flipped
// the mint/revoke handlers 403'd every request instead of the disable knob's
// documented "restores pre-grant-auth behavior on every write route"
// contract. A shared accessor makes that class of drift structurally harder:
// there is exactly one place that decides "is the gate on," and everything
// else calls it instead of reading s.cfg directly. s.cfg == nil (test paths
// that construct a bare *Server) counts as "not disabled" — same fail-safe
// default the field's own doc comment describes.
func (s *Server) grantAuthDisabled() bool {
	return s.cfg != nil && s.cfg.WriteRouteGrantAuthDisabled
}

func (s *Server) grantAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.grantAuthDisabled() {
			next.ServeHTTP(w, r)
			return
		}

		// Inference-only allowlist (serve_pure_inference.go): a live grant
		// whose every scope is "inference" is accepted on the model routes
		// and refused with 403 everywhere else, deny by default. Checked
		// before every exemption below, so no route without a scope
		// requirement, no exempt GET and no handler-authenticated route can
		// be reached with it; a route added later is refused until it is
		// listed in inferenceOnlyGrantRoute. An inference-only grant listed
		// in seat_grant_ids is held to the same allowlist: the listing
		// changes only how the model routes treat it (withVerifiedGrant).
		var plainGrant *IdentityGrant
		if tok := grantTokenFromRequest(r); tok != "" && s.identityGrants != nil {
			if g, ok := s.identityGrants.VerifyAny(tok); ok {
				if inferenceOnlyGrant(g) && !inferenceOnlyGrantRoute(r) {
					writeJSONError(w, http.StatusForbidden, "inference_only_grant",
						"an inference-only grant may call only the model routes (POST /v1/chat/completions, /v1/messages, /v1/responses; GET /v1/models)")
					return
				}
				if !kernelAuthorityGrant(g) {
					plainGrant = g
				}
			}
		}

		if isGrantExemptRequest(r) {
			// GET /v1/models is exempt, but answers a grant without kernel
			// authority (kernelAuthorityGrant: inference-only, or inference
			// mixed with other non-write scopes) with only the models the
			// chat route would serve it, so hand that grant down there. The
			// list follows the same predicate as the model routes
			// (isPureInferenceRequest), a listed seat grant included. No
			// other exempt route is handed a grant.
			if plainGrant != nil && isModelsListRequest(r) {
				r = r.WithContext(s.withVerifiedGrant(r.Context(), plainGrant))
			}
			next.ServeHTTP(w, r)
			return
		}

		// The kernel-native consent routes (oauth.native_consent, default off)
		// authenticate inside their handlers with a paired-device credential,
		// which this gate would refuse by name (a device link is a leaf, not a
		// grant). Exempt only while the switch is on; off, this is false and the
		// path is gated exactly as before.
		if s.isOAuthNativeConsentRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		// The typed approval surface (approval.native, default off) is the same
		// shape: a paired-device credential, checked inside the handlers.
		if s.isApprovalNativeRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		token := grantTokenFromRequest(r)
		if token == "" {
			// The room surface is member-only: a request with no credential
			// at all is refused 403 (not the write routes' 401), so a caller
			// cannot mistake "authenticate" for "you are not a member". The
			// two kernel-authored write routes (POST /v1/rooms and
			// POST /v1/rooms/{room}/ops) are the exception — see
			// isRoomKernelWriteRequest.
			if isRoomsRoutePath(r.URL.Path) && !isRoomKernelWriteRequest(r) {
				writeJSONError(w, http.StatusForbidden, "member_grant_required",
					"a member grant is required for the room API")
				return
			}
			writeJSONError(w, http.StatusUnauthorized, "missing_grant",
				GrantHeaderName+" header (or Authorization: Bearer <grant>, or x-api-key: <grant>) required for this route")
			return
		}
		if s.identityGrants == nil {
			// Nil registry should be structurally impossible (NewServer always
			// constructs one), but fail closed rather than panic if it ever
			// happens — a missing registry is not a green light to skip auth.
			writeJSONError(w, http.StatusUnauthorized, "invalid_grant", "no identity grant registry available")
			return
		}
		// A share link is a leaf credential (ID-L3): it resolves only in the
		// Stage listener and pairing routes, never here. Refuse it by name
		// rather than letting it fall through to "invalid grant", so the
		// caller learns what it presented and nothing can mistake it for one.
		if s.shareLinks != nil && s.shareLinks.IsShareToken(token) {
			writeJSONError(w, http.StatusForbidden, "share_link_not_grant",
				"a share link cannot act as a grant on this API")
			return
		}
		// An OAuth token (K1 store, identity-oauth bucket) is refused by name
		// for the same reason: it is the connector's credential, and it must
		// never satisfy VerifyAny on this API (narrower than the home key, N2/Q7).
		// The stage's /mcp verifies it by introspection (oauth:introspect), never
		// by presenting it here. Checked after the share-link refusal and before
		// VerifyAny, so a live OAuth token gets the named 403 rather than a
		// generic invalid_grant.
		if s.oauth != nil && s.oauth.IsToken(token) {
			writeJSONError(w, http.StatusForbidden, "oauth_token_not_grant",
				"an OAuth access token cannot act as a grant on this API")
			return
		}
		grant, ok := s.identityGrants.VerifyAny(token)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "invalid_grant",
				"grant token is missing, expired, or revoked")
			return
		}

		// The hook grant's own bus sends and attention signals, checked on
		// the body (serve_hook_scope.go). Anything else it sends falls
		// through to the scope rule below.
		switch s.hookGrantCall(grant, r) {
		case hookCallAllowed:
			next.ServeHTTP(w, r.WithContext(s.withVerifiedGrant(r.Context(), grant)))
			return
		case hookCallRateLimited:
			writeJSONError(w, http.StatusTooManyRequests, "rate_limited",
				"too many calls of this kind for this grant; try again in a minute")
			return
		}
		// The hook grant's two bus reads: the doc-activity canary's poll of
		// its probe bus and the session-awareness hook's peer-awareness
		// packet (serve_hook_bus_read.go). Any other bus read it sends falls
		// through to the scope rule (ScopeBusRead).
		if hookCanaryEventsRead(grant, r) || hookPeerAwarenessRead(grant, r) {
			next.ServeHTTP(w, r.WithContext(s.withVerifiedGrant(r.Context(), grant)))
			return
		}

		// Scope enforcement (ledger L02). VerifyAny above answers liveness
		// only; this is where IdentityGrant.Scope stops being documentary.
		// 403 rather than 401: the credential is genuine and the caller is
		// authenticated, it simply lacks authority for THIS route, so
		// re-presenting or refreshing the same grant will not help.
		if want := requiredScopeForRequest(r); !grantSatisfiesScope(grant, want) && !legacyWriteDrivesManagedSessions(grant, want) && !classScopedManagedSessions(grant, want) {
			writeJSONError(w, http.StatusForbidden, "insufficient_scope",
				"grant does not carry the '"+want+"' scope required for this route")
			return
		}

		// The mint route (see the file header's "NO bootstrap exemption"
		// section) is no longer reachable without a valid grant, so the rate
		// limiter here is defense-in-depth against an authenticated caller
		// minting excessively — not the primary guard it used to stand in
		// for.
		if r.Method == http.MethodPost && r.URL.Path == grantMintRequestPath {
			if s.grantMintLimiter != nil && !s.grantMintLimiter.Allow() {
				writeJSONError(w, http.StatusTooManyRequests, "rate_limited",
					"too many grant mint requests; see grantMintLimiter in serve_grant_auth.go")
				return
			}
		}

		// Hand the verified grant down to handlers that need to know WHO is
		// calling (the surface-match check in handleIdentityGrantMint /
		// handleIdentityGrantRevoke) — see grantFromContext's doc comment.
		// A listed seat grant (seat_grant_ids) is marked here; the mark
		// matters only on the model routes (isPureInferenceRequest), and the
		// allowlist above has already confined an inference-only one to them.
		next.ServeHTTP(w, r.WithContext(s.withVerifiedGrant(r.Context(), grant)))
	})
}

// inferenceOnlyGrantRoute is the whole allowlist for an inference-only grant
// (inferenceOnlyGrant): the model routes and the model list. Every other
// method and path is refused for such a grant in grantAuthMiddleware.
//
// The mux matches the escaped path, so a request whose path carries escapes
// (RawPath set, e.g. "/v1%2Fmodels", which decodes onto the list but routes
// elsewhere) is never on the list.
func inferenceOnlyGrantRoute(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/messages", "/v1/responses":
		return r.Method == http.MethodPost
	case "/v1/models":
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	return false
}

// isModelsListRequest reports whether r is the model list (GET or HEAD
// /v1/models, unescaped path), the one exempt route that is handed a grant
// without kernel authority (grantAuthMiddleware). An escaped spelling such as
// /v1/m%6Fdels is not matched here, so no grant is handed to whatever handler
// the mux routes it to; when that handler is handleModels, it verifies the
// token itself (modelsListGrantRequest).
func isModelsListRequest(r *http.Request) bool {
	return r.URL.RawPath == "" && r.URL.Path == "/v1/models" &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead)
}

// modelsListGrantRequest returns r carrying the verified grant its token
// names when that grant has no kernel authority, for handleModels. The
// middleware hands such a grant down only on the canonical path
// (isModelsListRequest); this covers any other spelling the mux still routes
// to the model list (GET /v1/m%6Fdels), so a mixed grant is never shown the
// full menu. A request that already carries a grant, a missing or invalid
// token, a kernel-authority grant, or a disabled gate leaves r unchanged.
func (s *Server) modelsListGrantRequest(r *http.Request) *http.Request {
	if s.grantAuthDisabled() || s.identityGrants == nil {
		return r
	}
	if _, ok := grantFromContext(r.Context()); ok {
		return r
	}
	tok := grantTokenFromRequest(r)
	if tok == "" {
		return r
	}
	g, ok := s.identityGrants.VerifyAny(tok)
	if !ok || kernelAuthorityGrant(g) {
		return r
	}
	return r.WithContext(s.withVerifiedGrant(r.Context(), g))
}

// isGrantExemptRequest reports whether r may bypass the grant gate
// unconditionally (i.e. before the bootstrap-exemption / rate-limit branch
// even runs). See the file header for the full rationale per case.
func isGrantExemptRequest(r *http.Request) bool {
	// /mcp is NEVER exempt, on any method — carved out of the GET exemption
	// below before it can apply.
	if r.URL.Path == mcpRequestPath {
		return false
	}
	if r.URL.Path == "/health" {
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == grantVerifyRequestPath {
		return true
	}
	// /v1/identity/* is NEVER exempt on any method (ledger L03) — same
	// reasoning as /mcp above, carved out before the GET rule can apply.
	// POST /v1/identity/verify already returned true above; that is the one
	// deliberate hole and it is method- and path-exact.
	if isIdentityRoutePath(r.URL.Path) {
		return false
	}
	// Network observation routes are gated on every method too: a GET
	// returns the LAN's device and client inventory.
	if isNetworkRoutePath(r.URL.Path) {
		return false
	}
	// The public OAuth AS paths (discovery doc, /oauth/*) authenticate inside
	// their own handlers (serve_oauth.go): the client has no grant to present.
	if isOAuthPublicPath(r.URL.Path) {
		return true
	}
	// Internal /v1/oauth/* is gated on every method, GET included (the grant
	// list must need a grant), like the share-link store below.
	if isOAuthInternalPath(r.URL.Path) {
		return false
	}
	// The share-link store is gated on every method too.
	if r.URL.Path == shareLinkRoutePrefix || strings.HasPrefix(r.URL.Path, shareLinkRoutePrefix+"/") {
		return false
	}
	// The Stage ownership record is gated on every method too: a read needs
	// a live grant, a flip needs ScopeAdmin.
	if isStageOwnershipRoutePath(r.URL.Path) {
		return false
	}
	// The Stage import operator routes (serve_stage_import_access.go) are
	// gated on every method: an attempt's status names kernel room ids.
	if isStageImportRoutePath(r.URL.Path) {
		return false
	}
	// The run board is gated on every method too (like /v1/identity): GET is
	// carved out of the blanket read exemption.
	if r.URL.Path == runsRoutePrefix || strings.HasPrefix(r.URL.Path, runsRoutePrefix+"/") {
		return false
	}
	// Managed sessions are gated on every method too: a session read returns
	// its prompts, agent text and pending permissions. The events WebSocket
	// is a GET, so its handshake is refused here, before the upgrade.
	if isManagedSessionsRoutePath(r.URL.Path) {
		return false
	}
	// The room board is gated on every method too, and a missing credential
	// on it is 403 rather than 401 (see grantAuthMiddleware): the room API is
	// member-only, not merely write-gated.
	if isRoomsRoutePath(r.URL.Path) {
		return false
	}
	// The pairing flow authenticates inside its handlers: creation and the
	// requester's poll are unauthenticated by design, approve/deny/list take a
	// grant OR a share link carrying pairing:approve (serve_pairing.go). A
	// share link must reach them, which this gate would refuse.
	if r.URL.Path == pairingRoutePrefix || strings.HasPrefix(r.URL.Path, pairingRoutePrefix+"/") {
		return true
	}
	// The ledger read-back is gated on every method too: a GET must not
	// bypass the grant gate, the same reasoning as /v1/runs above. Found
	// missing by cog-review (PR #730, 2026-11-19) -- requiredScopeForRequest
	// already mapped ScopeLedgerAppend onto this path, but without this
	// carve-out the blanket GET exemption below returned true first and the
	// scope check never ran, so any unauthenticated caller could read back
	// another grant's appended content (source_uri, room_id, content,
	// metadata) -- exactly what gating both methods was meant to prevent.
	if r.URL.Path == "/v1/ledger/entry" || r.URL.Path == "/v1/ledger/entries" {
		return false
	}
	// The ledger query and the content-addressed store reads are gated on GET
	// too (ScopeLedgerRead, ScopeBlocksRead): stored conversations are
	// readable through them, which is why they left the blanket exemption.
	if isLedgerContentRead(r.URL.Path) || isBlockStoreReadRequest(r) {
		return false
	}
	// Stored Responses API conversations are content read-back for the same
	// reason, and a stored response is scoped to the grant that created it
	// (serve_responses_store.go), so the gate must run to identify the
	// caller; an exempt GET would always look like the anonymous owner.
	if strings.HasPrefix(r.URL.Path, "/v1/responses/") {
		return false
	}
	// Workspace memory and the live pipeline state are gated on GET too:
	// a raw cogdoc read returns operator memory, the pipeline snapshot
	// returns the latest prompt and context previews, and the attentional
	// field names the documents in focus.
	if isMemoryContentRead(r.URL.Path) || isDebugSnapshotRead(r.URL.Path) || r.URL.Path == contextFieldPath {
		return false
	}
	// Conversation transcripts and the tool-call log (ScopeLedgerRead), and
	// the other views of the attentional field /v1/context serves (any live
	// grant): gating /v1/context alone hid nothing while these answered.
	if isLedgerClassRead(r.URL.Path) || isFieldViewRead(r.URL.Path) {
		return false
	}
	// The bus event reads, the raw kernel.yaml read and the kernel log are
	// gated on GET too (ScopeBusRead, ScopeAdmin).
	if isBusContentRead(r.URL.Path) || isRawConfigRead(r) || r.URL.Path == kernelLogPath {
		return false
	}
	// Every other GET (and HEAD, which ServeMux treats as GET for handler
	// dispatch) is a read — exempt. Everything else (POST/PUT/PATCH/DELETE
	// on any other path) falls through to the grant check.
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// isIdentityRoutePath reports whether path is one of the identity/grant
// routes. Matches the prefix exactly or as a path segment boundary so that a
// hypothetical future "/v1/identity-something" route does not get silently
// swept into the gate (or, worse, a "/v1/identityfoo" route silently escape
// a check someone believed was prefix-wide).
func isIdentityRoutePath(path string) bool {
	if path == identityRoutePrefix {
		return true
	}
	return strings.HasPrefix(path, identityRoutePrefix+"/")
}

// networkRoutePrefix is the read-only network-observation route family.
const networkRoutePrefix = "/v1/unifi"

func isNetworkRoutePath(path string) bool {
	return path == networkRoutePrefix || strings.HasPrefix(path, networkRoutePrefix+"/")
}

// RequestGrantHasScope reports whether grantAuthMiddleware verified a grant
// for r that carries scope (or node-root). It returns false when no grant was
// verified, including when the gate is disabled by
// disable_write_route_grant_auth, so a handler that calls it fails closed
// rather than trusting the gate to have run.
func RequestGrantHasScope(r *http.Request, scope string) bool {
	g, ok := grantFromContext(r.Context())
	if !ok {
		return false
	}
	return grantHasScope(g, scope)
}

// ledgerQueryPath is GET /v1/ledger, the kernel-wide event query (serve.go).
// Exact match: /v1/ledger/append, /entry and /entries have their own scope.
const ledgerQueryPath = "/v1/ledger"

// conversationReadPath is GET /v1/conversation: full untruncated chat turns,
// rebuilt from the same turn.completed ledger events, so it carries the same
// scope as the ledger query (otherwise it would be a way round it).
const conversationReadPath = "/v1/conversation"

// eventsQueryPath and eventsStreamPath are GET /v1/events (the ledger query
// by event type) and its live SSE stream. turn.completed events carry prompt
// and response previews, so both read the same content as the ledger query.
const (
	eventsQueryPath  = "/v1/events"
	eventsStreamPath = "/v1/events/stream"
)

// isLedgerContentRead reports whether path reads stored conversation content
// out of the ledger and so needs ScopeLedgerRead.
func isLedgerContentRead(path string) bool {
	switch path {
	case ledgerQueryPath, conversationReadPath, eventsQueryPath, eventsStreamPath:
		return true
	}
	return false
}

// cogdocReadPath (GET /v1/cogdoc/read, serve.go) and memoryReadPath
// (GET /memory/read, serve_compat.go) return raw workspace file bytes.
// contextFieldPath is GET /v1/context, the attentional field. Exact match:
// POST /v1/context/foveated (foveatedContextPath) has its own scope rule.
const (
	cogdocReadPath      = "/v1/cogdoc/read"
	memoryReadPath      = "/memory/read"
	memorySearchPath    = "/memory/search"
	contextFieldPath    = "/v1/context"
	foveatedContextPath = "/v1/context/foveated"
)

// uriResolvePath (GET /v1/uri/resolve, serve_conv_uri.go) returns transcript
// turns for a cog:conversations/... URI. toolCallsPath (GET /v1/tool-calls,
// serve.go) returns logged tool-call arguments and output previews.
const (
	uriResolvePath = "/v1/uri/resolve"
	toolCallsPath  = "/v1/tool-calls"
)

// isLedgerClassRead reports whether path returns conversation or tool-call
// content from the kernel's records outside the /v1/ledger family, and so
// needs ScopeLedgerRead. Exact matches.
func isLedgerClassRead(path string) bool {
	return path == uriResolvePath || path == toolCallsPath
}

// fieldViewPrefixes are the routes that serve the attentional field
// GET /v1/context serves: the fovea and its neighbours (/v1/constellation/*),
// the HUD snapshot (recent_uris, sessions) and the trajectory observer
// (predicted and high-momentum documents). Matched on a segment boundary.
var fieldViewPrefixes = []string{"/v1/constellation", "/v1/hud", "/v1/observer"}

// isFieldViewRead reports whether path is one of those views. They need a
// live grant and no scope, like /v1/context.
func isFieldViewRead(path string) bool {
	return matchesAnyRoutePrefix(path, fieldViewPrefixes...)
}

// isMemoryContentRead reports whether path returns raw workspace file
// content, operator memory included, and so needs ScopeWrite. The memory
// search (GET /memory/search) is here too: its results carry memory
// excerpts and transcript matches.
func isMemoryContentRead(path string) bool {
	return path == cogdocReadPath || path == memoryReadPath || path == memorySearchPath
}

// kernelLogPath is GET /v1/kernel-log (kernel_log_query.go): the kernel's own
// slog rows. It needs ScopeAdmin.
const kernelLogPath = "/v1/kernel-log"

// configReadPath is GET /v1/config (serve_config.go). With include_raw_yaml
// it returns the raw kernel.yaml bytes, which needs ScopeAdmin; without it
// the read keeps the GET exemption.
const configReadPath = "/v1/config"

// isRawConfigRead reports whether r is a GET or HEAD of /v1/config that asks
// for the raw kernel.yaml, read with the handler's own test (truthyQuery).
func isRawConfigRead(r *http.Request) bool {
	return isReadMethod(r.Method) && r.URL.Path == configReadPath &&
		truthyQuery(r.URL.Query().Get("include_raw_yaml"))
}

// isBusContentRead reports whether path is a bus read that needs
// ScopeBusRead: the cross-bus search GET /v1/bus/events, the peer-awareness
// packet GET /v1/peer-awareness, or /v1/bus/{id}/events[/{seq}],
// /v1/bus/{id}/stream and /v1/bus/{id}/stats, parsed the way handleBusRoute
// parses them (the action is the second segment), so a trailing slash or
// extra segment is matched too.
func isBusContentRead(path string) bool {
	if path == "/v1/bus/events" || path == peerAwarenessPath {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/v1/bus/")
	if !ok {
		return false
	}
	parts := strings.SplitN(rest, "/", 3)
	return len(parts) >= 2 && (parts[1] == "events" || parts[1] == "stream" || parts[1] == "stats")
}

// peerAwarenessPath is GET /v1/peer-awareness (serve_peer_awareness.go).
const peerAwarenessPath = "/v1/peer-awareness"

// isDebugSnapshotRead reports whether path is in the /v1/debug family
// (debug.go: the last chat request's pipeline snapshot and the context
// window), matched on a segment boundary so a later debug route is gated
// too. It needs ScopeLedgerRead.
func isDebugSnapshotRead(path string) bool {
	return matchesAnyRoutePrefix(path, "/v1/debug")
}

// isBlockStoreReadRequest reports whether r reads the content-addressed store:
// any GET or HEAD under /v1/blobs/ or /v1/blocks/ (a blob by digest, a block
// by hash, the manifest) or of /v1/assets[/{hash}] (the asset observatory's
// listing of every digest), and POST /v1/blocks/verify, which answers which of a
// list of hashes this node holds. PUT /v1/blocks/{hash} is a write; it takes
// any live grant, listed with its reason in anyLiveGrantWriteRoutes.
func isBlockStoreReadRequest(r *http.Request) bool {
	p := r.URL.Path
	// /v1/assets lists every digest in the store, like /v1/blocks/manifest.
	under := strings.HasPrefix(p, "/v1/blobs/") || strings.HasPrefix(p, "/v1/blocks/") ||
		p == "/v1/assets" || strings.HasPrefix(p, "/v1/assets/")
	if !under {
		return false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	return r.Method == http.MethodPost && p == "/v1/blocks/verify"
}
