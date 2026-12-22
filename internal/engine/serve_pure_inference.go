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
// A request whose only authority is an inference-scoped grant is marked
// CompletionRequest.PureInference by the two model routes, and then:
//
//  1. the kernel-agent / ollama aliases (kernel tool injection) are refused
//     with 403 on /v1/chat/completions;
//  2. every tool is dropped from the request sent to the provider, and a
//     provider-emitted call to a kernel-owned tool is never executed nor
//     rendered (splitToolCallsByOwnershipFor);
//  3. routing goes to one on-device, non-CLI provider or nowhere
//     (SimpleRouter.routePureInference): the provider the request names, else
//     the node's local provider. A CLI or remote provider is refused (403); a
//     missing or unavailable on-device provider is 503. No fallback chain, no
//     default routing, no other provider tried. As a second line,
//     ClaudeOAuthProvider returns its 429 instead of falling back to its CLI;
//  4. context assembly and the nucleus card are skipped: the client's
//     messages, its own system prompt included, go to the provider as sent;
//  5. all of the above on /v1/messages too (which never injects tools).
//
// Outside the model routes, such a grant is refused with 403 by the grant
// gate itself (inferenceOnlyGrantRoute in serve_grant_auth.go): an allowlist
// of POST /v1/chat/completions, /v1/messages, /v1/responses and GET
// /v1/models, deny by default.
//
// The node-root credential, any grant carrying a scope beyond inference, and
// a request with no verified grant (the grant gate disabled) are unchanged.
package engine

import (
	"encoding/json"
	"errors"
	"net/http"
)

// ErrPureInferenceProviderRefused is returned by SimpleRouter.Route when a
// PureInference request names a provider that is not on-device: a CLI
// (claude-code, codex, pi) or a remote API (claude-oauth, anthropic, any
// cloud endpoint). The model routes answer it with 403.
var ErrPureInferenceProviderRefused = errors.New("only an on-device provider may serve an inference-only grant")

// ErrPureInferenceNoLocalProvider is returned by SimpleRouter.Route when a
// PureInference request has no on-device provider to go to: none is
// registered, or the one it resolves to is unavailable. The routes answer
// it with 503; no other provider is tried.
var ErrPureInferenceNoLocalProvider = errors.New("no on-device provider is available for an inference-only grant")

// inferenceOnlyGrant reports whether g's whole authority is ScopeInference:
// a non-empty scope list in which every entry is "inference". The node-root
// scope, or any other scope beside inference, makes it false.
func inferenceOnlyGrant(g *IdentityGrant) bool {
	if g == nil || len(g.Scope) == 0 {
		return false
	}
	for _, sc := range g.Scope {
		if sc != ScopeInference {
			return false
		}
	}
	return true
}

// isPureInferenceRequest reports whether r's only authority is an
// inference-only grant, as verified by grantAuthMiddleware. A request with no
// verified grant in its context (gate disabled, or a test calling a handler
// directly) is not pure: it keeps today's behaviour.
func isPureInferenceRequest(r *http.Request) bool {
	g, ok := grantFromContext(r.Context())
	return ok && inferenceOnlyGrant(g)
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
func pureInferenceProviderRefused(creq *CompletionRequest, provider Provider) bool {
	return creq != nil && creq.PureInference && provider != nil && !isOnDevice(provider.Capabilities())
}

// Refusal messages, shared by both routes.
const (
	pureInferenceKernelToolsMessage = "model %q injects kernel tools, which an inference-only grant may not use"
	pureInferenceProviderMessage    = "an inference-only grant may use only an on-device model; the resolved provider is a CLI agent or a remote API"
	pureInferenceNoLocalMessage     = "no on-device model is available for an inference-only grant"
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
