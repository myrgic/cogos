// serve_pure_inference_local_only_test.go — an inference-only grant may name
// only the node's local provider ("local", "", that provider or its model;
// never a CLI, remote or alias name) and gets plain inference on it: no kernel tool execution and no tool definitions, no
// memory or context in the prompt, no fallback to any other provider. A
// grant with a wider scope behaves as before. Every grant here is minted in
// the test's own temporary registry or placed in the request context; no real
// credential is used and no network is reached.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const localToolsBody = `{"model":"local","messages":[{"role":"user","content":"untrusted diff"}],"stream":false,` +
	`"tools":[{"type":"function","function":{"name":"browser_click","parameters":{"type":"object"}}}],` +
	`"tool_choice":"required"}`

// Property 1: a provider-emitted call to a kernel-owned tool is never run
// and no tool definition reaches the provider, through the real grant gate,
// on the complete and the stream path. A wider grant still runs the tool.
func TestGrantInferenceOnly_NoKernelToolExecution(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	pureTok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
	wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)

	prov := internalCallScript()
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(prov)
	srv.SetRouter(router)

	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", pureTok, localToolsBody)
	if w.Code != http.StatusOK {
		t.Fatalf("pure: status = %d; body=%s", w.Code, w.Body.String())
	}
	if n := len(prov.requests); n != 1 {
		t.Fatalf("pure: provider calls = %d; want 1 (the kernel tool was not run, no tool hop)", n)
	}
	first := prov.requests[0]
	if !first.PureInference {
		t.Error("pure: request not marked PureInference")
	}
	if len(first.Tools) != 0 || len(first.ExternalTools) != 0 || first.ToolChoice != "" {
		t.Errorf("pure: provider was offered tools=%d external=%d choice=%q; want none",
			len(first.Tools), len(first.ExternalTools), first.ToolChoice)
	}
	if strings.Contains(w.Body.String(), "cog_read_cogdoc") {
		t.Errorf("pure: kernel tool call reached the client: %s", w.Body.String())
	}

	// Stream path: the kernel-owned call is dropped at the same split.
	stub := &countingStreamStub{StubProvider: NewStubProvider("api", "streamed")}
	stub.toolCalls = []ToolCall{{ID: "call_k", Name: "cog_read_cogdoc", Arguments: `{}`}}
	streamRouter := NewSimpleRouter(RoutingConfig{Default: "api"})
	streamRouter.RegisterProvider(stub)
	srv.SetRouter(streamRouter)
	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", pureTok,
		`{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if w.Code != http.StatusOK || stub.streams.Load() != 1 || strings.Contains(w.Body.String(), "cog_read_cogdoc") {
		t.Fatalf("pure stream: status = %d streams = %d body=%s; want 200, one stream, no kernel call",
			w.Code, stub.streams.Load(), w.Body.String())
	}
	if len(stub.lastRequest.Tools) != 0 {
		t.Errorf("pure stream: provider was offered %d tools; want none", len(stub.lastRequest.Tools))
	}

	// Wider grant, same request: the kernel-owned call runs (two calls).
	wide := internalCallScript()
	wideRouter := NewSimpleRouter(RoutingConfig{Default: "api"})
	wideRouter.RegisterProvider(wide)
	srv.SetRouter(wideRouter)
	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok, localToolsBody)
	if w.Code != http.StatusOK {
		t.Fatalf("wide: status = %d; body=%s", w.Code, w.Body.String())
	}
	if n := len(wide.requests); n != 2 {
		t.Fatalf("wide: provider calls = %d; want 2 (kernel tool executed, unchanged)", n)
	}
	if wide.requests[0].PureInference || len(wide.requests[0].Tools) == 0 || wide.requests[0].ToolChoice != "required" {
		t.Error("wide: request marked pure or its tools dropped (behaviour changed)")
	}
}

// Property 2: no memory, nucleus or context block is put into the prompt;
// the provider sees the client's messages as sent. A wider grant still gets
// the assembled context.
func TestGrantInferenceOnly_NoContextInjection(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	pureTok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
	wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)
	stub := NewStubProvider("api", "ok")
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)

	chat := `{"model":"local","messages":[{"role":"system","content":"CLIENT-SYS-FAKE"},{"role":"user","content":"review this diff"}],"stream":false}`
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", pureTok, chat)
	if w.Code != http.StatusOK {
		t.Fatalf("pure chat: status = %d; body=%s", w.Code, w.Body.String())
	}
	if got := stub.lastRequest.SystemPrompt; got != "CLIENT-SYS-FAKE" {
		t.Errorf("pure chat: SystemPrompt = %q; want only the client's", got)
	}
	if msgs := stub.lastRequest.Messages; len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Content != "review this diff" {
		t.Errorf("pure chat: Messages = %+v; want exactly the client's one user message", msgs)
	}

	stub.lastRequest = nil
	w = sendWithGrant(srv, http.MethodPost, "/v1/messages", pureTok,
		`{"model":"local","max_tokens":16,"system":"CLIENT-SYS-FAKE","messages":[{"role":"user","content":"review this diff"}]}`)
	if w.Code != http.StatusOK || stub.lastRequest == nil {
		t.Fatalf("pure messages: status = %d; body=%s", w.Code, w.Body.String())
	}
	if got := stub.lastRequest.SystemPrompt; got != "CLIENT-SYS-FAKE" {
		t.Errorf("pure messages: SystemPrompt = %q; want only the client's", got)
	}

	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok, chat)
	if w.Code != http.StatusOK {
		t.Fatalf("wide: status = %d; body=%s", w.Code, w.Body.String())
	}
	if got := stub.lastRequest.SystemPrompt; !strings.Contains(got, "unit-tester") {
		t.Errorf("wide: SystemPrompt = %q; want the assembled nucleus (unchanged)", got)
	}
}

// responseID decodes the id of a Responses API object.
func responseID(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil || obj.ID == "" {
		t.Fatalf("decode response id: %v; body=%s", err, w.Body.String())
	}
	return obj.ID
}

// Property 2 on /v1/responses: previous_response_id never puts a wider
// grant's stored history into an inference-only request, even when both
// grants share a surface and actor. An inference-only grant can still
// continue its own chain, and a wider grant its own (unchanged).
func TestGrantInferenceOnly_ResponsesHistoryStaysApart(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	stub := NewStubProvider("api", "ok")
	router := NewSimpleRouter(RoutingConfig{Default: "api"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)

	// Same surface and actor, so the same responses owner.
	wide := &IdentityGrant{GrantID: "FAKE-GRANT-wide", Surface: "shared", Scope: []string{ScopeInference, ScopeWrite}}
	pure := &IdentityGrant{GrantID: "FAKE-GRANT-pure", Surface: "shared", Scope: []string{ScopeInference}}
	post := func(g *IdentityGrant, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handleResponses(w, grantRequest("/v1/responses", body, g))
		return w
	}
	sawText := func(text string) bool {
		if stub.lastRequest == nil {
			return false
		}
		for _, m := range stub.lastRequest.Messages {
			if strings.Contains(m.Content, text) {
				return true
			}
		}
		return false
	}

	w := post(wide, `{"model":"local","input":"WIDE-HISTORY-FAKE"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("wide first turn: status = %d; body=%s", w.Code, w.Body.String())
	}
	wideID := responseID(t, w)

	stub.lastRequest = nil
	w = post(pure, `{"model":"local","input":"next","previous_response_id":"`+wideID+`"}`)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "previous_response_not_found") {
		t.Fatalf("pure continuing the wide chain: status = %d body=%s; want 404 previous_response_not_found", w.Code, w.Body.String())
	}
	if stub.lastRequest != nil {
		t.Fatal("pure continuing the wide chain: the provider was called")
	}

	w = post(pure, `{"model":"local","input":"PURE-HISTORY-FAKE"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("pure first turn: status = %d; body=%s", w.Code, w.Body.String())
	}
	pureID := responseID(t, w)
	w = post(pure, `{"model":"local","input":"next","previous_response_id":"`+pureID+`"}`)
	if w.Code != http.StatusOK || !sawText("PURE-HISTORY-FAKE") {
		t.Fatalf("pure continuing its own chain: status = %d, history sent = %v; body=%s", w.Code, sawText("PURE-HISTORY-FAKE"), w.Body.String())
	}
	if sawText("WIDE-HISTORY-FAKE") {
		t.Fatal("pure request saw the wide grant's history")
	}

	w = post(wide, `{"model":"local","input":"next","previous_response_id":"`+wideID+`"}`)
	if w.Code != http.StatusOK || !sawText("WIDE-HISTORY-FAKE") {
		t.Fatalf("wide continuing its own chain: status = %d; want 200 with its history (unchanged); body=%s", w.Code, w.Body.String())
	}
}

// Property 3: "local" resolves only to the node's on-device provider. When
// none is registered, it is unavailable, or what stands behind "local" is a
// CLI-type or remote provider, the request fails with an inference_only_grant
// error and no provider is called; it never falls back.
func TestGrantInferenceOnly_LocalResolvesOnlyOnDevice(t *testing.T) {
	t.Parallel()
	type setup struct {
		router  *SimpleRouter
		serving *StubProvider   // the provider that must serve, or nil
		never   []*StubProvider // providers that must never be called
	}
	cases := []struct {
		name   string
		want   int
		build  func() setup
		wideOK bool // a wider grant naming "local" is still served (unchanged)
	}{
		{"none registered, frontier healthy", http.StatusServiceUnavailable, func() setup {
			r := NewSimpleRouter(RoutingConfig{Default: "claude-oauth", FallbackChain: []string{"claude-code"}})
			cli, oauth := healthyFrontier(r)
			return setup{router: r, never: []*StubProvider{cli, oauth}}
		}, true},
		{"on-device provider unavailable", http.StatusServiceUnavailable, func() setup {
			local := NewStubProvider("lmstudio", "local answer")
			local.available = false
			r := NewSimpleRouter(RoutingConfig{Default: "lmstudio", FallbackChain: []string{"claude-code", "claude-oauth"}})
			r.RegisterProvider(local)
			cli, oauth := healthyFrontier(r)
			return setup{router: r, never: []*StubProvider{local, cli, oauth}}
		}, true},
		{"a CLI registered as local", http.StatusForbidden, func() setup {
			cliLocal := newCLIStub("local", "cli answer")
			other := NewStubProvider("lmstudio", "local answer")
			r := NewSimpleRouter(RoutingConfig{Default: "local"})
			r.RegisterProvider(cliLocal)
			r.RegisterProvider(other)
			return setup{router: r, never: []*StubProvider{cliLocal, other}}
		}, true},
		{"default_local names claude-code", http.StatusServiceUnavailable, func() setup {
			cli := newCLIStub("claude-code", "cli answer")
			other := NewStubProvider("lmstudio", "local answer")
			r := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "claude-code"})
			r.RegisterProvider(cli)
			r.RegisterProvider(other)
			return setup{router: r, never: []*StubProvider{cli, other}}
		}, true},
		{"default_local names claude-oauth", http.StatusServiceUnavailable, func() setup {
			oauth := newCloudStub("claude-oauth", "oauth answer")
			other := NewStubProvider("lmstudio", "local answer")
			r := NewSimpleRouter(RoutingConfig{Default: "claude-oauth", DefaultLocal: "claude-oauth"})
			r.RegisterProvider(oauth)
			r.RegisterProvider(other)
			return setup{router: r, never: []*StubProvider{oauth, other}}
		}, true},
		{"only codex and pi", http.StatusServiceUnavailable, func() setup {
			codex, pi := newCLIStub("codex", "x"), newCLIStub("pi", "x")
			r := NewSimpleRouter(RoutingConfig{Default: "codex", FallbackChain: []string{"pi"}})
			r.RegisterProvider(codex)
			r.RegisterProvider(pi)
			return setup{router: r, never: []*StubProvider{codex, pi}}
		}, true},
		{"the on-device provider serves", http.StatusOK, func() setup {
			local := NewStubProvider("lmstudio", "local answer")
			r := NewSimpleRouter(RoutingConfig{Default: "claude-code"})
			r.RegisterProvider(local)
			cli, oauth := healthyFrontier(r)
			return setup{router: r, serving: local, never: []*StubProvider{cli, oauth}}
		}, true},
		{"an on-device provider registered as local wins", http.StatusOK, func() setup {
			named := NewStubProvider("local", "named local")
			other := NewStubProvider("lmstudio", "other local")
			r := NewSimpleRouter(RoutingConfig{DefaultLocal: "lmstudio"})
			r.RegisterProvider(named)
			r.RegisterProvider(other)
			return setup{router: r, serving: named, never: []*StubProvider{other}}
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, route := range []struct{ path, body string }{
				{"/v1/chat/completions", `{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":false}`},
				{"/v1/messages", `{"model":"local","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
			} {
				srv := newGrantAuthTestServer(t)
				st := c.build()
				srv.SetRouter(st.router)
				tok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
				w := sendWithGrant(srv, http.MethodPost, route.path, tok, route.body)
				if w.Code != c.want {
					t.Fatalf("%s: status = %d; want %d; body=%s", route.path, w.Code, c.want, w.Body.String())
				}
				if c.want != http.StatusOK && !isInferenceOnlyRefusal(w) && !strings.Contains(w.Body.String(), "inference_only_grant") {
					t.Errorf("%s: body = %s; want an inference_only_grant error", route.path, w.Body.String())
				}
				for _, p := range st.never {
					if p.lastRequest != nil {
						t.Errorf("%s: provider %q was called for an inference-only grant", route.path, p.Name())
					}
				}
				if st.serving != nil && (st.serving.lastRequest == nil || !st.serving.lastRequest.PureInference) {
					t.Errorf("%s: %q did not serve the pure request", route.path, st.serving.Name())
				}
			}

			if !c.wideOK {
				return
			}
			// A wider grant naming "local" keeps today's routing.
			srv := newGrantAuthTestServer(t)
			st := c.build()
			srv.SetRouter(st.router)
			wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)
			w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok,
				`{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":false}`)
			if isInferenceOnlyRefusal(w) || strings.Contains(w.Body.String(), "inference_only_grant") {
				t.Errorf("wide: refused as an inference-only grant (behaviour changed): %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// An inference-only grant may name only the provider "local" resolves to:
// "local", "", that provider's own name or its model, as #883 allowed, all
// served by that provider with no other one called. Every other model string
// is refused with 403 before resolution, on every model route: CLI and
// remote provider names, aliases, another on-device provider's name or
// model, composites and near-misses. No provider is called and the kernel's
// model menu is not disclosed. A wider grant still reaches the same names
// (unchanged).
func TestGrantInferenceOnly_OtherModelNamesRefused(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("lmstudio", "local answer")
	local.model = "local-model-fake"
	cli := newCLIStub("claude-code", "cli answer")
	codex := newCLIStub("codex", "codex answer")
	pi := newCLIStub("pi", "pi answer")
	oauth := newCloudStub("claude-oauth", "oauth answer")
	other := NewStubProvider("mlx", "other local answer") // on-device, but not what "local" names
	other.model = "other-model-fake"
	remote := newRemoteSpy("remote-fake", "https://remote.example.invalid/v1") // local type, remote endpoint
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "lmstudio"})
	for _, p := range []Provider{local, cli, codex, pi, oauth, other, remote} {
		router.RegisterProvider(p)
	}
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
	all := []*StubProvider{local, cli, codex, pi, oauth, other, remote.StubProvider}

	names := []string{
		"LOCAL", "Local", "local ", " local", "local/local-model-fake", "localhost",
		"lmstudio/local-model-fake", "LMSTUDIO", "mlx", "other-model-fake",
		"claude", "claude-code", "codex", "pi", "claude-oauth", "remote-fake",
		"kernel-agent", "ollama", "foreground", "deliberation",
		"frontier-model-fake", "remote/vendor/model-fake", "fake-model:120b-cloud",
	}
	for _, name := range names {
		quoted, _ := json.Marshal(name)
		for _, route := range []struct{ path, body string }{
			{"/v1/chat/completions", `{"model":` + string(quoted) + `,"messages":[{"role":"user","content":"hi"}],"stream":false}`},
			{"/v1/messages", `{"model":` + string(quoted) + `,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		} {
			w := sendWithGrant(srv, http.MethodPost, route.path, pureTok, route.body)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "inference_only_grant") {
				t.Errorf("%s model %q: status = %d body=%s; want 403 inference_only_grant", route.path, name, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "available_models") || strings.Contains(w.Body.String(), "claude-code") && name != "claude-code" {
				t.Errorf("%s model %q: refusal discloses the model menu: %s", route.path, name, w.Body.String())
			}
		}
	}
	for _, name := range []string{"mlx", "claude-code", "kernel-agent"} {
		w := sendWithGrant(srv, http.MethodPost, "/v1/responses", pureTok, `{"model":"`+name+`","input":"hi"}`)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "inference_only_grant") {
			t.Errorf("/v1/responses model %q: status = %d body=%s; want 403 inference_only_grant", name, w.Code, w.Body.String())
		}
	}
	for _, p := range all {
		if p.lastRequest != nil {
			t.Fatalf("provider %q was called for a refused model name", p.Name())
		}
	}

	// The names #883 accepted are still served, by the provider "local"
	// resolves to and nothing else; only a listed model reaches it as an
	// override.
	for _, c := range []struct{ model, override string }{
		{"local", ""}, {"", ""}, {"lmstudio", ""}, {"local-model-fake", "local-model-fake"},
	} {
		quoted, _ := json.Marshal(c.model)
		for _, route := range []struct{ path, body string }{
			{"/v1/chat/completions", `{"model":` + string(quoted) + `,"messages":[{"role":"user","content":"hi"}],"stream":false}`},
			{"/v1/messages", `{"model":` + string(quoted) + `,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		} {
			local.lastRequest = nil
			w := sendWithGrant(srv, http.MethodPost, route.path, pureTok, route.body)
			if w.Code != http.StatusOK || local.lastRequest == nil {
				t.Fatalf("%s model %q: status = %d, served by lmstudio = %v; body=%s", route.path, c.model, w.Code, local.lastRequest != nil, w.Body.String())
			}
			if got := local.lastRequest; !got.PureInference || got.ModelOverride != c.override || got.Metadata.PreferProvider != "" {
				t.Errorf("%s model %q: pure=%v override=%q provider=%q; want pure, override %q, no provider",
					route.path, c.model, got.PureInference, got.ModelOverride, got.Metadata.PreferProvider, c.override)
			}
		}
	}
	for _, p := range all[1:] {
		if p.lastRequest != nil {
			t.Fatalf("provider %q was called for an inference-only grant", p.Name())
		}
	}

	// A wider grant reaches the names an inference-only grant may not.
	wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)
	for _, c := range []struct {
		model string
		p     *StubProvider
	}{{"claude-code", cli}, {"codex", codex}, {"lmstudio", local}, {"mlx", other}} {
		c.p.lastRequest = nil
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok,
			`{"model":"`+c.model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if w.Code != http.StatusOK || c.p.lastRequest == nil {
			t.Errorf("wide model %q: status = %d, served by %q = %v; want 200 (unchanged); body=%s",
				c.model, w.Code, c.p.Name(), c.p.lastRequest != nil, w.Body.String())
		}
	}
}

// The router itself takes no provider from a PureInference request: one that
// carries one is refused, even when it names the on-device provider. Without
// one, it gets the local provider, with a model override only if that
// provider lists it.
func TestRoute_PureInferenceTakesNoProvider(t *testing.T) {
	t.Parallel()
	local := NewStubProvider("lmstudio", "x")
	local.model = "local-model-fake"
	router := NewSimpleRouter(RoutingConfig{DefaultLocal: "lmstudio"})
	router.RegisterProvider(local)
	ctx := context.Background()
	// A carried provider is refused, even the on-device one "local" names.
	for _, name := range []string{"lmstudio", "claude-code"} {
		req := &CompletionRequest{PureInference: true, Metadata: RequestMetadata{PreferProvider: name}}
		if _, _, err := router.Route(ctx, req); !errors.Is(err, ErrPureInferenceProviderRefused) {
			t.Errorf("Route(provider %q) err = %v; want ErrPureInferenceProviderRefused", name, err)
		}
	}
	// A model the local provider does not list is refused.
	if _, _, err := router.Route(ctx, &CompletionRequest{PureInference: true, ModelOverride: "other"}); !errors.Is(err, ErrPureInferenceModelRefused) {
		t.Errorf("Route(model other) err = %v; want ErrPureInferenceModelRefused", err)
	}
	for _, override := range []string{"", "local-model-fake"} {
		p, _, err := router.Route(ctx, &CompletionRequest{PureInference: true, ModelOverride: override})
		if err != nil || p.Name() != "lmstudio" {
			t.Fatalf("Route(pure, model %q) = %v, %v; want lmstudio", override, p, err)
		}
	}
	// Not pure: a named provider is honoured as before.
	p, _, err := router.Route(ctx, &CompletionRequest{Metadata: RequestMetadata{PreferProvider: "lmstudio"}})
	if err != nil || p.Name() != "lmstudio" {
		t.Fatalf("Route(non-pure, lmstudio) = %v, %v; want lmstudio (unchanged)", p, err)
	}
}
