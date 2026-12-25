// serve_pure_inference_test.go — an inference-only grant gets plain
// inference: no kernel tools, no server-side tool execution, no CLI
// provider, no context assembly, on both model routes. Root-authorised and
// broader-scoped requests are unchanged.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Fake grants. Never minted, never verified: they are placed in the request
// context exactly as grantAuthMiddleware places a verified grant.
func fakeInferenceGrant() *IdentityGrant {
	return &IdentityGrant{GrantID: "FAKE-GRANT-xyz", Surface: "review-bot", Scope: []string{ScopeInference}}
}

func fakeRootGrant() *IdentityGrant {
	return &IdentityGrant{GrantID: "FAKE-GRANT-root", Surface: nodeRootSurface, Scope: []string{nodeRootScope}}
}

func fakeBroadGrant() *IdentityGrant {
	return &IdentityGrant{GrantID: "FAKE-GRANT-broad", Surface: "studio", Scope: []string{ScopeInference, ScopeWrite}}
}

// grantRequest builds a POST to path carrying g as the verified grant
// (nil: no grant in the context, the gate-disabled shape).
func grantRequest(path, body string, g *IdentityGrant) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if g != nil {
		req = req.WithContext(contextWithGrant(req.Context(), g))
	}
	return req
}

// newCLIStub is a StubProvider shaped like claude-code / codex / pi.
func newCLIStub(name, response string) *StubProvider {
	s := NewStubProvider(name, response)
	s.capabilities.AgenticHarness = true
	return s
}

func TestInferenceOnlyGrant(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		g    *IdentityGrant
		want bool
	}{
		{"nil", nil, false},
		{"empty scope", &IdentityGrant{}, false},
		{"inference only", fakeInferenceGrant(), true},
		{"inference twice", &IdentityGrant{Scope: []string{ScopeInference, ScopeInference}}, true},
		{"node root", fakeRootGrant(), false},
		{"inference and node root", &IdentityGrant{Scope: []string{ScopeInference, nodeRootScope}}, false},
		{"inference and write", fakeBroadGrant(), false},
		{"write only", &IdentityGrant{Scope: []string{ScopeWrite}}, false},
	}
	for _, c := range cases {
		if got := inferenceOnlyGrant(c.g); got != c.want {
			t.Errorf("%s: inferenceOnlyGrant = %v; want %v", c.name, got, c.want)
		}
	}
	if isPureInferenceRequest(grantRequest("/v1/chat/completions", "{}", nil)) {
		t.Error("a request with no verified grant must not be pure")
	}
}

// 1. kernel-agent / ollama (kernel tool injection) are refused; root keeps
// the injection. The one exception is "ollama" when that is the local
// provider's own name: it is then served as plain inference, with no tools
// (as /v1/models lists it).
func TestPureInference_KernelToolAliasesRefused(t *testing.T) {
	t.Parallel()
	// "ollama" as an alias for a local provider with another name.
	{
		srv := newTestServer(t)
		stub := NewStubProvider("lmstudio", "ack")
		router := NewSimpleRouter(RoutingConfig{Default: "lmstudio"})
		router.RegisterProvider(stub)
		srv.SetRouter(router)
		w := httptest.NewRecorder()
		srv.handleChat(w, grantRequest("/v1/chat/completions",
			`{"model":"ollama","messages":[{"role":"user","content":"hi"}],"stream":false}`, fakeInferenceGrant()))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "inference_only_grant") || stub.lastRequest != nil {
			t.Fatalf("ollama alias pure: status = %d called = %v; want 403 inference_only_grant, provider not called; body=%s",
				w.Code, stub.lastRequest != nil, w.Body.String())
		}
	}
	for _, model := range []string{"kernel-agent", "ollama"} {
		srv := newTestServer(t)
		stub := NewStubProvider("ollama", "ack")
		router := NewSimpleRouter(RoutingConfig{Default: "ollama"})
		router.RegisterProvider(stub)
		srv.SetRouter(router)

		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`
		w := httptest.NewRecorder()
		srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
		if model == "ollama" {
			// The local provider's own name: served, no kernel tools.
			if w.Code != http.StatusOK || stub.lastRequest == nil || len(stub.lastRequest.Tools) != 0 || !stub.lastRequest.PureInference {
				t.Fatalf("ollama (local provider's name) pure: status = %d; want 200, pure, no tools; body=%s", w.Code, w.Body.String())
			}
			stub.lastRequest = nil
		} else if w.Code != http.StatusForbidden {
			t.Fatalf("%s pure: status = %d; want 403; body=%s", model, w.Code, w.Body.String())
		}
		if model != "ollama" {
			if !strings.Contains(w.Body.String(), "inference_only_grant") {
				t.Errorf("%s pure: body = %s; want inference_only_grant error", model, w.Body.String())
			}
			if stub.lastRequest != nil {
				t.Errorf("%s pure: provider was called", model)
			}
		}

		for _, g := range []*IdentityGrant{fakeRootGrant(), fakeBroadGrant(), nil} {
			w = httptest.NewRecorder()
			srv.handleChat(w, grantRequest("/v1/chat/completions", body, g))
			if w.Code != http.StatusOK {
				t.Fatalf("%s %v: status = %d; want 200; body=%s", model, g, w.Code, w.Body.String())
			}
			if stub.lastRequest == nil || findToolDef(stub.lastRequest.Tools, "cog_read_cogdoc") == nil {
				t.Errorf("%s %v: kernel tools not injected (behaviour changed)", model, g)
			}
			stub.lastRequest = nil
		}
	}
}

// internalCallScript makes a provider whose first answer calls a kernel-owned
// tool and a client tool, and whose second answer is final.
func internalCallScript() *scriptedToolUseProvider {
	return newScriptedToolUseProvider("api",
		&CompletionResponse{
			StopReason: "tool_use",
			ToolCalls: []ToolCall{
				{ID: "call_k", Name: "cog_read_cogdoc", Arguments: `{"uri":"cog://mem/semantic/x.md"}`},
				{ID: "call_c", Name: "browser_click", Arguments: `{}`},
			},
		},
		&CompletionResponse{Content: "final after tool", StopReason: "end_turn"},
	)
}

// 2. tools are dropped from the provider request and a provider-emitted
// kernel tool call is never executed; root still executes it.
func TestPureInference_ToolsDroppedAndNeverExecuted(t *testing.T) {
	t.Parallel()
	body := `{"model":"api","messages":[{"role":"user","content":"hi"}],"stream":false,` +
		`"tools":[{"type":"function","function":{"name":"browser_click","parameters":{"type":"object"}}}],` +
		`"tool_choice":"required"}`

	srv := newTestServer(t)
	prov := internalCallScript()
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(prov)
	srv.SetRouter(router)

	w := httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("pure: status = %d; body=%s", w.Code, w.Body.String())
	}
	if n := len(prov.requests); n != 1 {
		t.Fatalf("pure: provider calls = %d; want 1 (no tool hop)", n)
	}
	first := prov.requests[0]
	if len(first.Tools) != 0 || len(first.ExternalTools) != 0 || first.ToolChoice != "" {
		t.Errorf("pure: provider saw tools=%d external=%d choice=%q; want none",
			len(first.Tools), len(first.ExternalTools), first.ToolChoice)
	}
	if !first.PureInference {
		t.Error("pure: request not marked PureInference")
	}
	if strings.Contains(w.Body.String(), "cog_read_cogdoc") {
		t.Errorf("pure: kernel tool call rendered to the client: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "browser_click") {
		t.Errorf("pure: client tool call should still be returned: %s", w.Body.String())
	}

	// Root: same request, the kernel-owned call runs (two provider calls).
	srv2 := newTestServer(t)
	prov2 := internalCallScript()
	router2 := NewSimpleRouter(RoutingConfig{Default: "api"})
	router2.RegisterProvider(prov2)
	srv2.SetRouter(router2)
	w = httptest.NewRecorder()
	srv2.handleChat(w, grantRequest("/v1/chat/completions", body, fakeRootGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("root: status = %d; body=%s", w.Code, w.Body.String())
	}
	if n := len(prov2.requests); n != 2 {
		t.Fatalf("root: provider calls = %d; want 2 (kernel tool executed)", n)
	}
	if len(prov2.requests[0].Tools) == 0 || prov2.requests[0].ToolChoice != "required" {
		t.Errorf("root: client tools or tool_choice lost (behaviour changed)")
	}
}

// countingStreamStub counts Stream calls: one per tool hop.
type countingStreamStub struct {
	*StubProvider
	streams atomic.Int32
}

func (c *countingStreamStub) Stream(ctx context.Context, req *CompletionRequest) (<-chan StreamChunk, error) {
	c.streams.Add(1)
	return c.StubProvider.Stream(ctx, req)
}

// 2 (stream). The streaming path drops kernel calls at the same split.
func TestPureInference_StreamNeverExecutesKernelTool(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	stub := &countingStreamStub{StubProvider: NewStubProvider("api", "streamed")}
	stub.toolCalls = []ToolCall{{ID: "call_k", Name: "cog_read_cogdoc", Arguments: `{}`}}
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)

	body := `{"model":"api","messages":[{"role":"user","content":"hi"}],"stream":true}`
	w := httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "cog_read_cogdoc") {
		t.Errorf("kernel tool call reached the stream: %s", w.Body.String())
	}
	if n := stub.streams.Load(); n != 1 {
		t.Errorf("provider streams = %d; want 1 (kernel tool not executed, no hop)", n)
	}
}

func TestSplitToolCallsByOwnershipFor_PureInference(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	calls := []ToolCall{{ID: "a", Name: "cog_read_cogdoc"}, {ID: "b", Name: "browser_click"}}
	internal, external := splitToolCallsByOwnershipFor(calls, srv.mcpServer, &CompletionRequest{PureInference: true})
	if len(internal) != 0 {
		t.Errorf("internal = %v; want none", internal)
	}
	if len(external) != 1 || external[0].Name != "browser_click" {
		t.Errorf("external = %v; want only browser_click", external)
	}
	internal, _ = splitToolCallsByOwnershipFor(calls, srv.mcpServer, &CompletionRequest{})
	if len(internal) != 1 {
		t.Errorf("non-pure internal = %v; want cog_read_cogdoc (unchanged)", internal)
	}
}

// 3. a CLI or remote provider is refused when the request resolves to one.
func TestPureInference_CLIProviderRefused(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	cli := newCLIStub("claude-code", "cli answer")
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code"})
	router.RegisterProvider(cli)
	srv.SetRouter(router)

	named := `{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"stream":false}`
	w := httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", named, fakeInferenceGrant()))
	if w.Code != http.StatusForbidden {
		t.Fatalf("pure named CLI: status = %d; want 403; body=%s", w.Code, w.Body.String())
	}
	// Default routing would land on the CLI; an inference-only grant gets
	// no default routing, and there is no on-device provider.
	dflt := `{"messages":[{"role":"user","content":"hi"}],"stream":false}`
	w = httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", dflt, fakeInferenceGrant()))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("pure default: status = %d; want 503; body=%s", w.Code, w.Body.String())
	}
	if cli.lastRequest != nil {
		t.Error("pure: CLI provider was called")
	}

	w = httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", dflt, fakeRootGrant()))
	if w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("root: status = %d, CLI called = %v; want 200 via CLI (unchanged)", w.Code, cli.lastRequest != nil)
	}
}

// healthyFrontier registers a healthy claude-code CLI and a healthy remote
// claude-oauth stand-in, the two providers a fallback would reach.
func healthyFrontier(router *SimpleRouter) (cli, oauth *StubProvider) {
	cli = newCLIStub("claude-code", "cli answer")
	oauth = newCloudStub("claude-oauth", "oauth answer")
	router.RegisterProvider(cli)
	router.RegisterProvider(oauth)
	return cli, oauth
}

// 3. no on-device provider registered: refused, never falls over to the CLI
// or the remote provider.
func TestPureInference_NoLocalProviderRegistered(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"local", ""} {
		srv := newTestServer(t)
		router := NewSimpleRouter(RoutingConfig{Default: "claude-oauth", FallbackChain: []string{"claude-code"}})
		cli, oauth := healthyFrontier(router)
		srv.SetRouter(router)

		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`
		w := httptest.NewRecorder()
		srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
		if w.Code != http.StatusServiceUnavailable && w.Code != http.StatusForbidden {
			t.Fatalf("model %q: status = %d; want a refusal; body=%s", model, w.Code, w.Body.String())
		}
		if cli.lastRequest != nil || oauth.lastRequest != nil {
			t.Fatalf("model %q: a frontier provider was called (cli=%v oauth=%v)", model, cli.lastRequest != nil, oauth.lastRequest != nil)
		}

		w = httptest.NewRecorder()
		srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
			`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
		if w.Code != http.StatusServiceUnavailable && w.Code != http.StatusForbidden {
			t.Fatalf("messages model %q: status = %d; want a refusal; body=%s", model, w.Code, w.Body.String())
		}
		if cli.lastRequest != nil || oauth.lastRequest != nil {
			t.Fatalf("messages model %q: a frontier provider was called", model)
		}
	}
}

// 3. the on-device provider is unavailable while claude-code and claude-oauth
// are healthy: refused, no fallback. Root still falls back (unchanged).
func TestPureInference_LocalProviderUnavailable(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	local := NewStubProvider("lmstudio", "local answer")
	local.available = false
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio", FallbackChain: []string{"claude-code", "claude-oauth"}})
	router.RegisterProvider(local)
	cli, oauth := healthyFrontier(router)
	srv.SetRouter(router)

	for _, model := range []string{"local", "", "lmstudio"} {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`
		w := httptest.NewRecorder()
		srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("model %q: status = %d; want 503; body=%s", model, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "inference_only_grant") {
			t.Errorf("model %q: body = %s; want the inference_only_grant error", model, w.Body.String())
		}
		if cli.lastRequest != nil || oauth.lastRequest != nil || local.lastRequest != nil {
			t.Fatalf("model %q: a provider was called", model)
		}
	}
	w := httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
		`{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
	if w.Code != http.StatusServiceUnavailable || cli.lastRequest != nil || oauth.lastRequest != nil {
		t.Fatalf("messages: status = %d; want 503 and no provider called", w.Code)
	}

	w = httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}],"stream":false}`, fakeRootGrant()))
	if w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("root: status = %d, CLI called = %v; want 200 via the fallback chain (unchanged)", w.Code, cli.lastRequest != nil)
	}
}

func TestRoute_PureInferenceNoFallback(t *testing.T) {
	t.Parallel()
	down := NewStubProvider("lmstudio", "down")
	down.available = false
	cli := newCLIStub("claude-code", "cli")
	cloud := newCloudStub("claude-oauth", "cloud")
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio", FallbackChain: []string{"claude-code", "claude-oauth"}})
	router.RegisterProvider(down)
	router.RegisterProvider(cli)
	router.RegisterProvider(cloud)

	if _, _, err := router.Route(context.Background(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Fatalf("pure, local down: err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
	for _, name := range []string{"claude-code", "claude-oauth"} {
		_, _, err := router.Route(context.Background(), &CompletionRequest{
			PureInference: true, Metadata: RequestMetadata{PreferProvider: name}})
		if !errors.Is(err, ErrPureInferenceProviderRefused) {
			t.Fatalf("pure preferring %s: err = %v; want ErrPureInferenceProviderRefused", name, err)
		}
	}
	p, _, err := router.Route(context.Background(), &CompletionRequest{})
	if err != nil || p.Name() != "claude-code" {
		t.Fatalf("non-pure: Route = %v, %v; want the claude-code fallback (unchanged)", p, err)
	}

	down.available = true
	p, _, err = router.Route(context.Background(), &CompletionRequest{PureInference: true})
	if err != nil || p.Name() != "lmstudio" {
		t.Fatalf("pure, local up: Route = %v, %v; want lmstudio", p, err)
	}

	empty := NewSimpleRouter(RoutingConfig{Default: "claude-code"})
	empty.RegisterProvider(newCLIStub("claude-code", "cli"))
	if _, _, err := empty.Route(context.Background(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Fatalf("pure, no on-device provider: err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
}

// 3 (second line). claude-oauth returns its 429 instead of falling back to
// the CLI, should a PureInference request ever reach it.
func TestClaudeOAuth_PureInferenceNoCLIFallback(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("retry-after", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))
	}))
	defer srv.Close()

	p := newTestOAuthProvider(t, srv.URL, freshCred())
	fallback := newCLIStub("cli-fallback", "fallback-served")
	p.fallback = fallback
	msgs := []ProviderMessage{{Role: "user", Content: "hi"}}

	if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: msgs, PureInference: true}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("pure Complete: err = %v; want the 429", err)
	}
	if _, err := p.Stream(context.Background(), &CompletionRequest{Messages: msgs, PureInference: true}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("pure Stream: err = %v; want the 429", err)
	}
	if fallback.lastRequest != nil {
		t.Fatal("pure: CLI fallback was called")
	}

	resp, err := p.Complete(context.Background(), &CompletionRequest{Messages: msgs})
	if err != nil || resp.Content != "fallback-served" {
		t.Fatalf("non-pure: Complete = %v, %v; want CLI fallback (unchanged)", resp, err)
	}
}

// 4. no context assembly or nucleus card: the client's own system prompt is
// all the provider sees.
func TestPureInference_NoContextAssembly(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	stub := NewStubProvider("api", "ok")
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)

	body := `{"model":"api","messages":[{"role":"system","content":"CLIENT-SYS-FAKE"},{"role":"user","content":"review this diff"}],"stream":false}`
	w := httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeInferenceGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("pure: status = %d; body=%s", w.Code, w.Body.String())
	}
	if got := stub.lastRequest.SystemPrompt; got != "CLIENT-SYS-FAKE" {
		t.Errorf("pure: SystemPrompt = %q; want only the client's", got)
	}

	w = httptest.NewRecorder()
	srv.handleChat(w, grantRequest("/v1/chat/completions", body, fakeRootGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("root: status = %d; body=%s", w.Code, w.Body.String())
	}
	if got := stub.lastRequest.SystemPrompt; !strings.Contains(got, "unit-tester") {
		t.Errorf("root: SystemPrompt = %q; want the assembled nucleus (unchanged)", got)
	}
}

// 5. /v1/messages: "claude" (claude-code) refused, tools dropped, no context.
func TestPureInference_AnthropicMessages(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	cli := newCLIStub("claude-code", "cli answer")
	prov := internalCallScript()
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(cli)
	router.RegisterProvider(prov)
	srv.SetRouter(router)

	claudeBody := `{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	w := httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages", claudeBody, fakeInferenceGrant()))
	if w.Code != http.StatusForbidden {
		t.Fatalf("pure claude: status = %d; want 403; body=%s", w.Code, w.Body.String())
	}
	var errBody struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &errBody)
	if errBody.Type != "error" || errBody.Error.Type != "inference_only_grant" {
		t.Errorf("pure claude: body = %s; want an Anthropic-shaped inference_only_grant error", w.Body.String())
	}
	if cli.lastRequest != nil {
		t.Error("pure claude: CLI provider was called")
	}

	apiBody := `{"model":"","max_tokens":64,"system":"CLIENT-SYS-FAKE","messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"name":"browser_click","input_schema":{"type":"object"}}]}`
	w = httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages", apiBody, fakeInferenceGrant()))
	if w.Code != http.StatusOK {
		t.Fatalf("pure api: status = %d; body=%s", w.Code, w.Body.String())
	}
	if n := len(prov.requests); n != 1 {
		t.Fatalf("pure api: provider calls = %d; want 1 (no tool hop)", n)
	}
	first := prov.requests[0]
	if len(first.Tools) != 0 || first.SystemPrompt != "CLIENT-SYS-FAKE" {
		t.Errorf("pure api: tools=%d system=%q; want no tools and only the client system prompt", len(first.Tools), first.SystemPrompt)
	}
	if strings.Contains(w.Body.String(), "cog_read_cogdoc") {
		t.Errorf("pure api: kernel tool call rendered: %s", w.Body.String())
	}

	// Root: "claude" still reaches claude-code.
	w = httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages", claudeBody, fakeRootGrant()))
	if w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("root claude: status = %d, CLI called = %v; want 200 via claude-code (unchanged)", w.Code, cli.lastRequest != nil)
	}
}

// End to end through the real grant gate: a minted inference-only grant
// presented as a Bearer token is treated as pure; a broader grant is not.
func TestPureInference_ThroughGrantMiddleware(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t) // gate enabled
	cli := newCLIStub("claude-code", "cli answer")
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code"})
	router.RegisterProvider(cli)
	srv.SetRouter(router)

	pureTok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)
	broadTok := mintScopedTestGrant(t, srv, "broad-studio", ScopeInference, ScopeWrite)
	body := `{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"stream":false}`

	send := func(tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	if w := send(pureTok); w.Code != http.StatusForbidden {
		t.Fatalf("inference-only grant: status = %d; want 403; body=%s", w.Code, w.Body.String())
	}
	if cli.lastRequest != nil {
		t.Fatal("inference-only grant reached the CLI provider")
	}
	if w := send(broadTok); w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("broader grant: status = %d; want 200 via CLI (unchanged); body=%s", w.Code, w.Body.String())
	}
}

// concreteRoutePath turns a mux pattern path into a request path: each
// "{name}" or "{name...}" segment becomes "x".
func concreteRoutePath(pattern string) string {
	segs := strings.Split(pattern, "/")
	for i, seg := range segs {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			segs[i] = "x"
		}
	}
	return strings.Join(segs, "/")
}

func sendWithGrant(srv *Server, method, path, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func isInferenceOnlyRefusal(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "inference_only_grant")
}

// The grant gate is an allowlist for an inference-only grant: every
// registered route and method outside the model routes is refused with 403,
// so a route added later is refused until it is listed. No handler runs.
func TestInferenceOnlyGrant_RefusedOutsideModelRoutes(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	tok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)

	if len(srv.httpRoutes) < 50 {
		t.Fatalf("only %d registered routes; route enumeration is broken", len(srv.httpRoutes))
	}
	allowed := map[string]bool{
		"POST /v1/chat/completions": true, "POST /v1/messages": true,
		"POST /v1/responses": true, "GET /v1/models": true,
	}
	checked := 0
	for _, rt := range srv.httpRoutes {
		methods := []string{rt.Method}
		if rt.Method == "" {
			methods = []string{http.MethodGet, http.MethodPost, http.MethodDelete}
		}
		for _, m := range methods {
			if allowed[m+" "+rt.Path] {
				continue
			}
			path := concreteRoutePath(rt.Path)
			if w := sendWithGrant(srv, m, path, tok, `{}`); !isInferenceOnlyRefusal(w) {
				t.Errorf("%s %s: status = %d body=%s; want 403 inference_only_grant", m, path, w.Code, w.Body.String())
			}
			checked++
		}
	}
	// Named cases, including wrong methods on the model paths and paths
	// that are not registered at all.
	for _, c := range [][2]string{
		{http.MethodPost, "/v1/claude-code/spawn"},
		{http.MethodGet, "/health"},
		{http.MethodGet, "/v1/chat/completions"},
		{http.MethodDelete, "/v1/messages"},
		{http.MethodPost, "/v1/models"},
		{http.MethodGet, "/v1/responses/x"},
		{http.MethodPost, "/v1/not-a-route-yet"},
	} {
		if w := sendWithGrant(srv, c[0], c[1], tok, `{}`); !isInferenceOnlyRefusal(w) {
			t.Errorf("%s %s: status = %d body=%s; want 403 inference_only_grant", c[0], c[1], w.Code, w.Body.String())
		}
	}
	t.Logf("refused %d registered route/method pairs", checked)
}

// The model routes still answer an inference-only grant; a root grant is
// unchanged on a sample of other routes.
func TestInferenceOnlyGrant_ModelRoutesAllowedRootUnchanged(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	stub := NewStubProvider("lmstudio", "local answer")
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],"stream":false}`},
		{http.MethodPost, "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/responses", `{"input":"hi"}`},
		{http.MethodGet, "/v1/models", ``},
	} {
		if w := sendWithGrant(srv, c.method, c.path, pureTok, c.body); w.Code != http.StatusOK {
			t.Errorf("pure %s %s: status = %d; want 200; body=%s", c.method, c.path, w.Code, w.Body.String())
		}
	}

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/health", http.StatusOK},
		{http.MethodGet, "/v1/models", http.StatusOK},
		{http.MethodGet, "/v1/identity/grants", http.StatusOK},
		{http.MethodGet, "/v1/claude-code/projects", 0},
		{http.MethodPost, "/v1/attention", 0},
	} {
		w := sendWithGrant(srv, c.method, c.path, rootTok, `{}`)
		if isInferenceOnlyRefusal(w) || (c.want != 0 && w.Code != c.want) {
			t.Errorf("root %s %s: status = %d body=%s; want unchanged (%d)", c.method, c.path, w.Code, w.Body.String(), c.want)
		}
	}
}
