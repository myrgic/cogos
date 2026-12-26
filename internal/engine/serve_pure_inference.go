// serve_pure_inference.go — inference-only grants get plain inference.
//
// A grant whose only scope is ScopeInference exists so an outside caller (a
// review bot, an editor, any OpenAI/Anthropic SDK) can spend model tokens
// through the kernel. The text such a caller sends is often written by
// someone else entirely: a pull request diff, an issue body, a web page. On
// the default config that text used to reach the same machinery as an
// operator's own request: kernel MCP tools injected for the kernel-agent and
// ollama aliases, provider-emitted calls to kernel-owned tools executed
// in-process, CLI providers (claude-code, codex, pi) that run an agent with
// its permissions skipped, claude-oauth's fallback to such a CLI on a
// persistent 429, and context assembly that puts the nucleus and operator
// memory into the prompt beside the outside text.
//
// A request whose verified grant holds no write authority (neither
// ScopeWrite nor node-root; kernelAuthorityGrant) and is not a listed seat
// grant is marked CompletionRequest.PureInference by the model routes. That
// covers a grant scoped exactly ["inference"] and equally one that mixes
// inference with other non-write scopes (relay:send, pairing:approve,
// oauth:introspect, blocks:read, ...): none of those scopes lets a caller run
// kernel MCP tools, an agent, or read operator memory anywhere else (/mcp, the
// raw memory reads and the execution routes such as POST /v1/claude-code/spawn
// and /v1/agents/{id}/dispatch take ScopeWrite, and every mutating route no
// rule names fails closed to ScopeWrite; serve_grant_auth.go), so the model
// routes must not hand that out either. Such a request, then:
//
//  1. the kernel-agent / ollama aliases (kernel tool injection) are refused
//     with 403 on /v1/chat/completions, by the model-name check in item 3
//     (a provider that "local" resolves to is admitted under its own name
//     even when that name is "ollama", and is then served without kernel
//     tools: none are injected for a PureInference request);
//  2. every tool is dropped from the request sent to the provider, and a
//     provider-emitted call to a kernel-owned tool is never executed nor
//     rendered (splitToolCallsByOwnershipFor);
//  3. the model must name the node's local provider and nothing else
//     (pureInferenceModelOverride): "local", the empty string (default), that
//     provider's own name, or a model it lists (its configured model or an
//     exact ModelsAvailable entry, never a cloud-hosted one). Every other
//     model string (CLI and remote provider names such as claude-code,
//     codex, pi or claude-oauth, aliases such as claude or kernel-agent,
//     another provider's name or model, composites) is refused with 403
//     before any model resolution. That check alone decides: the
//     unknown-model guard (and its available_models menu) is skipped for a
//     PureInference request, so a model the provider lists only in
//     ModelsAvailable is served on every route. Whatever was named, the provider is the one "local" names
//     (SimpleRouter.pureLocalProvider): a provider registered under the
//     name "local", else routing.default_local, else the one on-device
//     provider; or, for a grant whose surface is listed in
//     routing.pure_inference_surface_providers, the provider listed for it
//     and no other (it must be an entry of providers.hidden.yaml, which
//     nothing else reaches; any other target answers 503, whatever model
//     string the request names: pureMappedSurfaceUnavailable is checked
//     before the model). The router takes no provider from the request
//     (SimpleRouter.routePureInference). On-device is decided from where
//     the provider runs, not from its type (pureInferenceOnDevice): a
//     model-serving provider (not an agentic CLI) whose configured endpoint
//     is a loopback address, a localhost name that resolves only to
//     loopback, or a unix socket. A CLI, a remote API, or a local-type
//     provider pointed at another host behind "local" is refused (403), and
//     so is an Ollama-style cloud model (pureInferenceModelAllowed). A
//     missing or unavailable on-device provider is 503. No fallback chain,
//     no default routing, no other provider tried. As a second line,
//     ClaudeOAuthProvider returns its 429 instead of falling back to its CLI;
//  4. context assembly and the nucleus card are skipped: the client's
//     messages, its own system prompt included, go to the provider as sent.
//     On /v1/responses, previous_response_id continues only a chain whose
//     every response was stored for an inference-only request
//     (responseLog.history), never a broader grant's history, even one with
//     the same surface and actor; GET and DELETE /v1/responses/{id} follow
//     the same rule (404 for a response stored for a request with kernel
//     authority, so a surface re-minted from a write grant to a non-write
//     one can neither read nor tombstone its write-era output);
//  5. all of the above on /v1/messages too (which never injects tools).
//
// Outside the model routes, a grant scoped only to inference
// (inferenceOnlyGrant) is refused with 403 by the grant gate itself
// (inferenceOnlyGrantRoute in serve_grant_auth.go): an allowlist of POST
// /v1/chat/completions, /v1/messages, /v1/responses and GET /v1/models, deny
// by default. A grant that mixes inference with other scopes reaches the
// routes those scopes name, plus what any live grant reaches (the gated reads
// that need no scope, and the few writes listed in anyLiveGrantWriteRoutes);
// no other mutating route, since an unmapped one needs ScopeWrite. Only its
// model-route treatment is the one above.
//
// The node-root credential, any grant carrying ScopeWrite, a listed seat
// grant, and a request with no verified grant (the grant gate disabled) are
// unchanged.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// ErrPureInferenceProviderRefused is returned by SimpleRouter.Route when a
// PureInference request resolves to a provider that is not on-device in the
// sense of pureInferenceOnDevice: a CLI (claude-code, codex, pi), a remote API
// (claude-oauth, anthropic), or a local-type provider (openai-compat, ollama,
// ...) whose endpoint is another host. The model routes answer it with 403.
var ErrPureInferenceProviderRefused = errors.New("only an on-device provider may serve an inference-only grant")

// ErrPureInferenceModelRefused is returned by SimpleRouter.Route when a
// PureInference request names a model the on-device provider does not list,
// or a cloud-hosted model (pureInferenceModelAllowed). Answered with 403.
var ErrPureInferenceModelRefused = errors.New("model not available to an inference-only grant")

// ErrPureInferenceNoLocalProvider is returned by SimpleRouter.Route when a
// PureInference request has no on-device provider to go to: none is
// registered, or the one it resolves to is unavailable. The routes answer
// it with 503; no other provider is tried.
var ErrPureInferenceNoLocalProvider = errors.New("no on-device provider is available for an inference-only grant")

// grantWideningScopes are the scopes, other than inference, that some kernel
// check grants authority for (requiredScopeForRequest, the handlers' own
// checks, the node-root carve-out). Only these widen a grant past
// inference-only; an empty, unknown, mis-cased or padded scope string does not.
// Inference-only decides which routes the grant gate lets a grant reach
// (inferenceOnlyGrantRoute). It does not decide what the model routes do for
// a grant, nor which listed grants are seat grants: both are
// kernelAuthorityGrant, and most of these scopes do not confer it.
var grantWideningScopes = map[string]bool{
	nodeRootScope:        true,
	ScopeWrite:           true,
	ScopeAdmin:           true,
	ScopeManagedSessions: true,
	ScopeRoomsWrite:      true,
	ScopeRunsWrite:       true,
	ScopeLedgerAppend:    true,
	ScopeLedgerRead:      true,
	ScopeBlocksRead:      true,
	ScopeBlocksWrite:     true,
	ScopeBusRead:         true,
	ScopeHook:            true,
	ScopeRelaySend:       true,
	ScopeStageLocal:      true,
	ScopeStageKeys:       true,
	ScopeOAuthConsent:    true,
	ScopeOAuthIntrospect: true,
	ScopePairingApprove:  true,
	ScopeApprovalAnswer:  true,
}

// wideningScope reports whether sc is a recognised scope other than
// inference, including the managed-sessions class scopes.
func wideningScope(sc string) bool {
	if grantWideningScopes[sc] {
		return true
	}
	return strings.HasPrefix(sc, ScopeManagedSessionsClassPrefix) && len(sc) > len(ScopeManagedSessionsClassPrefix)
}

// inferenceOnlyGrant reports whether g's authority stops at ScopeInference:
// it holds "inference" and no recognised widening scope (wideningScope).
// Node-root, or any other scope a kernel check knows, makes it false. Scope
// strings no check recognises ("", "Inference", " inference", "test") widen
// nothing, so they leave a grant inference-only.
func inferenceOnlyGrant(g *IdentityGrant) bool {
	if g == nil {
		return false
	}
	hasInference := false
	for _, sc := range g.Scope {
		if sc == ScopeInference {
			hasInference = true
			continue
		}
		if wideningScope(sc) {
			return false
		}
	}
	return hasInference
}

// validateGrantScopeNames refuses scope strings that can only be mistakes:
// empty, holding whitespace or a control character anywhere (a scope list
// travels space-joined in places, so "x ledger:read" must never be one
// name), or a known scope in the wrong case. Unknown
// scope names are still accepted (existing callers mint their own), they just
// grant nothing.
func validateGrantScopeNames(scope []string) error {
	for _, sc := range scope {
		switch {
		case sc == "":
			return fmt.Errorf("scope names must not be empty")
		case strings.IndexFunc(sc, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0:
			return fmt.Errorf("scope %q contains whitespace or a control character", sc)
		case sc != ScopeInference && !wideningScope(sc):
			if low := strings.ToLower(sc); low == ScopeInference || wideningScope(low) {
				return fmt.Errorf("scope %q must be spelled %q", sc, low)
			}
		}
	}
	return nil
}

// kernelAuthorityGrant reports whether g may have the kernel act for it on
// the model routes: execute kernel MCP and internal tools, and assemble
// operator memory, the nucleus and context into the prompt. That is the
// authority /mcp and the raw memory reads require, ScopeWrite, or node-root
// (grantHasScope treats node-root as every scope). No other scope confers
// it: inference, relay:send, pairing:approve, oauth:introspect, blocks:read,
// ledger:read and the rest each authorise their own routes and nothing on
// these.
func kernelAuthorityGrant(g *IdentityGrant) bool {
	return g != nil && grantHasScope(g, ScopeWrite)
}

// isPureInferenceRequest reports whether r reached a model route on a
// verified grant without kernel authority (kernelAuthorityGrant), as verified
// by grantAuthMiddleware: a grant scoped exactly ["inference"], or one mixing
// inference with other non-write scopes. A request with no verified grant in
// its context (gate disabled, or a test calling a handler directly) is not
// pure: it keeps today's behaviour. Nor is a request whose grant the
// middleware marked as a listed seat grant (seat_grant_ids, any grant
// without kernel authority): the kernel's own front seat gets what such a
// grant had before the rule, on the model routes only.
func isPureInferenceRequest(r *http.Request) bool {
	return isPureInferenceContext(r.Context())
}

// isPureInferenceContext is isPureInferenceRequest for a request context.
func isPureInferenceContext(ctx context.Context) bool {
	g, ok := grantFromContext(ctx)
	return ok && !kernelAuthorityGrant(g) && !seatGrantFromContext(ctx)
}

// pureInferenceModel is the model alias that names the node's on-device
// inference provider (pureLocalProvider) for an inference-only grant.
const pureInferenceModel = "local"

// pureInferenceModelOverride decides which model strings a PureInference
// request may send, and what reaches the router for each. Accepted: "" and
// "local" (no override), the local provider's own name (no override), and a
// model that provider lists and pureInferenceModelAllowed lets it serve (that
// model as the override). Everything else is refused (ok false): CLI and
// remote provider names, aliases, another provider's name or model, and any
// string at all when "local" resolves to no provider. Matches are exact.
func pureInferenceModelOverride(ctx context.Context, router Router, model string) (override string, ok bool) {
	if model == "" || model == pureInferenceModel {
		return "", true
	}
	sr, isSimple := router.(*SimpleRouter)
	if !isSimple || sr == nil {
		return "", false
	}
	p, err := sr.pureLocalProvider(ctx)
	if err != nil {
		return "", false
	}
	if model == p.Name() {
		return "", true
	}
	if pureInferenceModelAllowed(p, model) {
		return model, true
	}
	return "", false
}

// pureMappedSurfaceUnavailable reports whether ctx's grant makes the
// request PureInference on a surface listed in
// routing.pure_inference_surface_providers whose target does not resolve
// (empty, unknown, dropped, disabled, routable or off-device, or a surface
// held after a broken providers.hidden.yaml). The model routes answer such a
// request 503 before checking its model string, whatever it names: the
// surface is unavailable, not refused, and nothing else serves it.
func pureMappedSurfaceUnavailable(ctx context.Context, router Router) bool {
	sr, ok := router.(*SimpleRouter)
	if !ok || sr == nil {
		return false
	}
	_, mapped, err := sr.pureSurfaceProvider(ctx)
	return mapped && err != nil
}

// seatGrantContextKey marks a request whose verified grant has no kernel
// authority (kernelAuthorityGrant) and is listed in seat_grant_ids. Set only
// by grantAuthMiddleware (withVerifiedGrant), after VerifyAny; it is read
// only on the model routes (isPureInferenceRequest).
type seatGrantContextKey struct{}

func contextWithSeatGrant(ctx context.Context) context.Context {
	return context.WithValue(ctx, seatGrantContextKey{}, true)
}

func seatGrantFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(seatGrantContextKey{}).(bool)
	return v
}

// seatGrantListed reports whether grantID is listed in seat_grant_ids. An
// empty id is never listed. Only the id is compared: the caller has already
// verified the token that names it.
func (s *Server) seatGrantListed(grantID string) bool {
	if grantID == "" || s.cfg == nil {
		return false
	}
	for _, id := range s.cfg.SeatGrantIDs {
		if id == grantID {
			return true
		}
	}
	return false
}

// withVerifiedGrant hands a verified grant down to handlers, marking it as a
// seat grant when it is listed in seat_grant_ids and has no kernel authority
// (kernelAuthorityGrant): exactly the grants the model routes would otherwise
// treat as pure inference (isPureInferenceRequest), whether scoped
// ["inference"] or mixing inference with other non-write scopes. A listed
// write or node-root grant is not marked; it was never pure.
func (s *Server) withVerifiedGrant(ctx context.Context, g *IdentityGrant) context.Context {
	ctx = contextWithGrant(ctx, g)
	if g != nil && !kernelAuthorityGrant(g) && s.seatGrantListed(g.GrantID) {
		ctx = contextWithSeatGrant(ctx)
	}
	return ctx
}

// SeatGrantStatus counts seat_grant_ids for the boot log and /health: how
// many ids are listed, how many name a live, unexpired grant, how many of
// those have no kernel authority (Seats: the only ones a listing changes,
// kernelAuthorityGrant), and how many of those are scoped to inference alone
// (InferenceOnly, a subset of Seats). A live listed grant counted in neither
// holds write or node-root, and listing it changes nothing. Ids and tokens
// are never returned.
type SeatGrantStatus struct {
	Listed        int `json:"listed"`
	Live          int `json:"live"`
	Seats         int `json:"seats"`
	InferenceOnly int `json:"inference_only"`
}

// seatGrantStatus checks every listed id against the live registry. missing
// holds the listed ids that name no live grant (for the boot warning only:
// grant ids are not secrets, but /health reports counts alone).
func (s *Server) seatGrantStatus() (st SeatGrantStatus, missing []string) {
	if s.cfg == nil {
		return st, nil
	}
	now := time.Now().UTC()
	for _, id := range s.cfg.SeatGrantIDs {
		st.Listed++
		var g *IdentityGrant
		ok := false
		if s.identityGrants != nil {
			g, ok = s.identityGrants.GrantByID(id)
		}
		if !ok || g == nil || g.expired(now) {
			missing = append(missing, id)
			continue
		}
		st.Live++
		if !kernelAuthorityGrant(g) {
			st.Seats++
		}
		if inferenceOnlyGrant(g) {
			st.InferenceOnly++
		}
	}
	return st, missing
}

// warnSeatGrants logs, once at boot, every listed seat grant id that does not
// name a live grant, and counts the listed grants that hold write or
// node-root (kernelAuthorityGrant: the listing then changes nothing, they
// already get the full kernel). Silent when the list is empty.
func (s *Server) warnSeatGrants() { s.warnSeatGrantsTo(slog.Default()) }

func (s *Server) warnSeatGrantsTo(log *slog.Logger) {
	st, missing := s.seatGrantStatus()
	if st.Listed == 0 {
		return
	}
	for _, id := range missing {
		log.Warn("seat_grant_ids: listed grant is not live (unknown, revoked, expired, or re-minted under a new id); its seat will be refused off-device models",
			"grant_id", id)
	}
	if n := st.Live - st.Seats; n > 0 {
		log.Warn("seat_grant_ids: some listed grants hold write or node-root authority; listing them changes nothing", "count", n)
	}
	log.Info("seat_grant_ids", "listed", st.Listed, "live", st.Live, "seats", st.Seats, "inference_only", st.InferenceOnly)
}

// dropToolsForPureInference removes every tool from a PureInference request,
// so the provider is offered none and tool_choice cannot force one.
func dropToolsForPureInference(creq *CompletionRequest) {
	creq.Tools = nil
	creq.ExternalTools = nil
	creq.ToolChoice = ""
}

// pureInferenceProviderRefused reports whether provider must not serve creq:
// a PureInference request that reached a provider that is not on-device
// anyway (a Router other than SimpleRouter). Checked by both model routes
// after Route.
func pureInferenceProviderRefused(ctx context.Context, creq *CompletionRequest, provider Provider) bool {
	return creq != nil && creq.PureInference && provider != nil && !pureInferenceOnDevice(ctx, provider)
}

// endpointProvider is implemented by the model-serving providers that talk
// to an HTTP endpoint (OpenAI-compatible, Ollama, MLX, the stub).
type endpointProvider interface {
	Endpoint() string
}

// pureInferenceOnDevice decides where p runs for PureInference routing.
// ProviderCapabilities.IsLocal describes the provider TYPE (openai-compat and
// ollama always report it, whatever their endpoint), so it is necessary here
// but not sufficient: p must also not be an agentic CLI and must expose an
// endpoint on this machine (loopbackEndpoint). A provider with no endpoint to
// inspect is not on-device. IsLocal keeps its meaning everywhere else.
func pureInferenceOnDevice(ctx context.Context, p Provider) bool {
	if p == nil || !isOnDevice(p.Capabilities()) {
		return false
	}
	ep, ok := p.(endpointProvider)
	if !ok {
		return false
	}
	return loopbackEndpoint(ctx, ep.Endpoint())
}

// loopbackEndpoint reports whether raw names this machine: an http(s) URL
// whose host is a loopback IP (127.0.0.0/8, ::1) or a name that resolves only
// to loopback addresses (localhost), or a unix:// socket. Anything else,
// including an unparseable URL or a failed lookup, is not.
func loopbackEndpoint(ctx context.Context, raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "unix":
		return u.Host == "" && (u.Path != "" || u.Opaque != "")
	case "http", "https":
	default:
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	if !strings.EqualFold(host, "localhost") {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lctx, host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		if !a.IP.IsLoopback() {
			return false
		}
	}
	return true
}

// pureInferenceModelAllowed reports whether an on-device provider may serve
// override for a PureInference request. An empty override uses the provider's
// own configured model. A named model must be one the provider lists (its
// configured Model() or an exact entry of ModelsAvailable; no prefix match).
// A cloud-hosted model name is refused even when listed: Ollama serves
// ":cloud" / "-cloud" tags by forwarding them off the machine.
func pureInferenceModelAllowed(p Provider, override string) bool {
	effective := override
	if effective == "" {
		effective = p.Model()
	}
	if cloudHostedModelName(effective) {
		return false
	}
	if override == "" || override == p.Model() {
		return true
	}
	for _, m := range p.Capabilities().ModelsAvailable {
		if m == override {
			return true
		}
	}
	return false
}

// cloudHostedModelName reports whether model names a model its server runs
// elsewhere: an Ollama cloud tag (":cloud", "-cloud", e.g. "gpt-oss:120b-cloud").
func cloudHostedModelName(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.HasSuffix(m, "-cloud") {
		return true
	}
	if i := strings.LastIndex(m, ":"); i >= 0 && strings.Contains(m[i+1:], "cloud") {
		return true
	}
	return false
}

// Refusal messages, shared by both routes.
const (
	pureInferenceProviderMessage  = "an inference-only grant may use only an on-device model; the resolved provider is a CLI agent, a remote API, or not on this machine"
	pureInferenceNoLocalMessage   = "no on-device model is available for an inference-only grant"
	pureInferenceModelMessage     = "an inference-only grant may use only a model the on-device provider lists, and no cloud-hosted model"
	pureInferenceModelNameMessage = "an inference-only grant may name only the model \"local\" (the node's on-device inference provider), that provider, or a model it lists"
)

// writePureInferenceRefusal answers a refused PureInference request with
// status in the route's own error shape (anthropicShape for /v1/messages).
func writePureInferenceRefusal(w http.ResponseWriter, status int, anthropicShape bool, message string) {
	errBody := map[string]any{"type": "inference_only_grant", "message": message}
	body := map[string]any{"error": errBody}
	if anthropicShape {
		body["type"] = "error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// pureInferenceModelsList is GET /v1/models for an inference-only grant: only
// what such a grant can name (pureInferenceModelOverride), all served by the
// provider "local" resolves to (SimpleRouter.pureLocalProvider): "local",
// that provider by name, its configured model, and every ModelsAvailable
// entry pureInferenceModelAllowed accepts (none of them cloud-hosted; nothing
// at all when the configured model is). No other provider, CLI, remote or
// cloud model, and no other alias.
func pureInferenceModelsList(ctx context.Context, router Router) []compatModel {
	out := []compatModel{}
	sr, ok := router.(*SimpleRouter)
	if !ok || sr == nil {
		return out
	}
	p, err := sr.pureLocalProvider(ctx)
	if err != nil || !pureInferenceModelAllowed(p, "") {
		return out
	}
	now := time.Now().Unix()
	seen := map[string]bool{}
	ids := []string{pureInferenceModel, p.Name(), p.Model()}
	// Every ModelsAvailable entry the model routes would serve the grant
	// (pureInferenceModelAllowed: listed, not cloud-hosted), so the list
	// names exactly what chat accepts.
	for _, m := range p.Capabilities().ModelsAvailable {
		if pureInferenceModelAllowed(p, m) {
			ids = append(ids, m)
		}
	}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, mkCompatModel(id, p.Name(), "local", "on-device model", now))
	}
	return out
}
