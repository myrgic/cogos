// gateway_provider.go — how kernel providers take part in the lossless inference
// gateway (RFC-0010, docs/rfcs/0010-lossless-inference-gateway.md).
//
// A provider that speaks a public wire format over HTTP describes itself as a
// gateway.Route; the gateway then calls it in that format, with no detour through
// CompletionRequest. Providers that do not implement GatewayRouter (CLI
// subprocesses, Ollama's native API, the Claude OAuth subscription path, stubs)
// keep serving through the existing path.

package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/myrgic/cogos/internal/gateway"
)

// GatewayProviderConfig is the optional `gateway:` block of a provider in
// providers.yaml.
//
//	providers:
//	  openai:
//	    type: openai
//	    endpoint: https://api.openai.com
//	    api_key_env: OPENAI_API_KEY
//	    model: gpt-5.5
//	    gateway:
//	      wire: openai-responses     # call it over /v1/responses instead of chat
//	      pinned: false              # true: only its own format, degrades become rejects
//	      features: {stop: reject}   # per-feature overrides of the defaults
type GatewayProviderConfig struct {
	Wire     string            `yaml:"wire,omitempty" json:"wire,omitempty"`
	Pinned   bool              `yaml:"pinned,omitempty" json:"pinned,omitempty"`
	Features map[string]string `yaml:"features,omitempty" json:"features,omitempty"`
}

// GatewayRouter is implemented by providers the gateway can call directly.
type GatewayRouter interface {
	// GatewayRoute returns the route for one call. model is the upstream model
	// id the router resolved ("" means the provider's configured model).
	GatewayRoute(ctx context.Context, model string) (gateway.Route, error)
}

func applyGatewayConfig(r gateway.Route, c *GatewayProviderConfig) (gateway.Route, error) {
	if c == nil {
		return r, nil
	}
	r.Pinned = c.Pinned
	if len(c.Features) > 0 {
		r.Features = map[string]gateway.Action{}
		for k, v := range c.Features {
			a := gateway.Action(strings.ToLower(v))
			switch a {
			case gateway.Pass, gateway.Emulate, gateway.Degrade, gateway.Reject:
				r.Features[k] = a
			default:
				return r, fmt.Errorf("gateway: provider %s: feature %q has unknown action %q", r.Name, k, v)
			}
		}
	}
	return r, nil
}

// GatewayRoute: an API-key Anthropic provider speaks Messages.
func (p *AnthropicProvider) GatewayRoute(ctx context.Context, model string) (gateway.Route, error) {
	if model == "" {
		model = p.model
	}
	r := gateway.Route{
		Name:     p.name,
		Provider: gateway.FormatAnthropic,
		BaseURL:  p.endpoint,
		Model:    model,
		Headers: map[string]string{
			"x-api-key": p.apiKey,
			// The kernel's pinned API version, as every other Anthropic call it makes.
			"anthropic-version": anthropicAPIVersion,
		},
	}
	return applyGatewayConfig(r, p.gw)
}

// GatewayRoute: an OpenAI-compatible provider speaks Chat Completions, or Responses
// when its gateway block says wire: openai-responses.
func (p *OpenAICompatProvider) GatewayRoute(ctx context.Context, model string) (gateway.Route, error) {
	if model == "" {
		model = p.model
	}
	format := gateway.FormatChat
	if p.gw != nil && p.gw.Wire != "" {
		switch gateway.Format(p.gw.Wire) {
		case gateway.FormatChat, gateway.FormatResponses:
			format = gateway.Format(p.gw.Wire)
		default:
			return gateway.Route{}, fmt.Errorf("gateway: provider %s: wire %q is not openai-chat or openai-responses", p.name, p.gw.Wire)
		}
	}
	r := gateway.Route{
		Name:     p.name,
		Provider: format,
		BaseURL:  strings.TrimRight(p.endpoint, "/") + "/v1",
		Model:    model,
		Headers:  map[string]string{},
	}
	if p.apiKey != "" {
		r.Headers["authorization"] = "Bearer " + p.apiKey
	}
	r, err := applyGatewayConfig(r, p.gw)
	// Local servers (LM Studio, MLX, vLLM) ignore prompt_cache_key or reject unknown
	// fields; send it only to hosted endpoints unless the config says otherwise.
	if err == nil && noCacheKey(p.endpoint) {
		if r.Features == nil {
			r.Features = map[string]gateway.Action{}
		}
		if _, set := r.Features["cache_key"]; !set {
			r.Features["cache_key"] = gateway.Degrade
		}
	}
	return r, err
}

// noCacheKey reports whether an endpoint is a local or plain-HTTP server, which
// may reject prompt_cache_key.
func noCacheKey(endpoint string) bool {
	return isLocalEndpoint(endpoint) || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(endpoint)), "https://")
}
