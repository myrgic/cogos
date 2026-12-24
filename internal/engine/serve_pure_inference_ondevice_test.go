// serve_pure_inference_ondevice_test.go — "on-device" for an inference-only
// grant is decided from where a provider runs (its endpoint), not from its
// type; plus the grant-shape, escaped-path, model-name, model-list and
// Responses-shell rules from the review of the inference-only grant.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// scriptedToolUseProvider (serve_internal_tools_test.go) has no endpoint, so
// it would fail closed as not on-device; give it a loopback one.
func (p *scriptedToolUseProvider) Endpoint() string { return "http://127.0.0.1:1" }

// remoteSpy is a model-serving provider of a local TYPE (IsLocal, like
// openai-compat and ollama) whose endpoint is another host. It records
// whether it was ever called.
type remoteSpy struct {
	*StubProvider
	endpoint string
}

func (r *remoteSpy) Endpoint() string { return r.endpoint }

func newRemoteSpy(name, endpoint string) *remoteSpy {
	return &remoteSpy{StubProvider: NewStubProvider(name, "remote answer"), endpoint: endpoint}
}

func TestLoopbackEndpoint(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"http://127.0.0.1:1234":           true,
		"http://127.9.8.7":                true,
		"http://[::1]:8080/v1":            true,
		"http://localhost:11434":          true,
		"https://LOCALHOST:8443":          true,
		"unix:///run/llama.sock":          true,
		"https://openrouter.ai/api":       false,
		"https://api.deepseek.com":        false,
		"http://10.0.0.5:11434":           false,
		"http://192.168.1.20:1234":        false,
		"http://0.0.0.0:1234":             false,
		"http://localhost.example.com":    false,
		"http://127.0.0.1.nip.io":         false,
		"ftp://127.0.0.1":                 false,
		"":                                false,
		"not a url at all":                false,
		"http://user@127.0.0.1@evil.test": false,
	}
	for ep, want := range cases {
		if got := loopbackEndpoint(context.Background(), ep); got != want {
			t.Errorf("loopbackEndpoint(%q) = %v; want %v", ep, got, want)
		}
	}
}

func TestPureInferenceOnDevice_ProviderTypes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name string
		p    Provider
		want bool
	}{
		{"openai-compat cloud", NewOpenAICompatProvider("openrouter", ProviderConfig{Type: "openai-compat", Endpoint: "https://openrouter.ai/api", Model: "m"}), false},
		{"openai cloud", NewOpenAICompatProvider("deepseek", ProviderConfig{Type: "openai", Endpoint: "https://api.deepseek.com", Model: "m"}), false},
		{"ollama remote host", NewOllamaProvider("ollama-remote", ProviderConfig{Endpoint: "http://10.20.30.40:11434", Model: "m"}), false},
		{"llama.cpp loopback", NewOpenAICompatProvider("llamacpp", ProviderConfig{Type: "llamacpp", Endpoint: "http://127.0.0.1:8080", Model: "m"}), true},
		{"ollama loopback", NewOllamaProvider("ollama", ProviderConfig{Endpoint: "http://127.0.0.1:11434", Model: "m"}), true},
		{"cli", newCLIStub("claude-code", "x"), false},
		{"remote api type", newCloudStub("claude-oauth", "x"), false},
		{"no endpoint to inspect", &noEndpointProvider{NewStubProvider("bare", "x")}, false},
	}
	for _, c := range cases {
		if got := pureInferenceOnDevice(ctx, c.p); got != c.want {
			t.Errorf("%s: pureInferenceOnDevice = %v; want %v", c.name, got, c.want)
		}
	}
}

// noEndpointProvider hides StubProvider's Endpoint method: only the Provider
// interface is promoted.
type noEndpointProvider struct{ Provider }

// A local-type provider at a remote endpoint (openai-compat at a cloud host,
// Ollama on another machine) is refused for an inference-only grant and never
// called, on both routes, whether it is named or would be the default. A root
// grant still reaches it.
func TestPureInference_RemoteEndpointProvidersRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, endpoint string }{
		{"openrouter", "https://openrouter.ai/api"},
		{"ollama-remote", "http://10.20.30.40:11434"},
	} {
		srv := newGrantAuthTestServer(t)
		spy := newRemoteSpy(c.name, c.endpoint)
		router := NewSimpleRouter(RoutingConfig{Default: c.name})
		router.RegisterProvider(spy)
		srv.SetRouter(router)
		tok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)

		for _, model := range []string{c.name, "", "local"} {
			m := ""
			if model != "" {
				m = `"model":"` + model + `",`
			}
			w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok,
				`{`+m+`"messages":[{"role":"user","content":"untrusted diff"}],"stream":false}`)
			if w.Code != http.StatusForbidden && w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s chat model %q: status = %d; want a refusal; body=%s", c.name, model, w.Code, w.Body.String())
			}
			w = sendWithGrant(srv, http.MethodPost, "/v1/messages", tok,
				`{`+m+`"max_tokens":16,"messages":[{"role":"user","content":"untrusted diff"}]}`)
			if w.Code != http.StatusForbidden && w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s messages model %q: status = %d; want a refusal; body=%s", c.name, model, w.Code, w.Body.String())
			}
		}
		// Named explicitly, the refusal is 403.
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok,
			`{"model":"`+c.name+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "inference_only_grant") {
			t.Errorf("%s named: status = %d body=%s; want 403 inference_only_grant", c.name, w.Code, w.Body.String())
		}
		if spy.lastRequest != nil {
			t.Fatalf("%s: the remote-endpoint provider was called for an inference-only grant", c.name)
		}

		rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)
		w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", rootTok,
			`{"model":"`+c.name+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if w.Code != http.StatusOK || spy.lastRequest == nil {
			t.Errorf("%s root: status = %d, called = %v; want 200 (unchanged)", c.name, w.Code, spy.lastRequest != nil)
		}
	}
}

// The real provider types at remote endpoints are refused before any I/O.
func TestPureInference_RealRemoteProviderTypesRefused(t *testing.T) {
	t.Parallel()
	for _, p := range []Provider{
		NewOpenAICompatProvider("openrouter", ProviderConfig{Type: "openai-compat", Endpoint: "https://openrouter.example.invalid/api", Model: "meta-llama/llama-3-70b"}),
		NewOllamaProvider("ollama-remote", ProviderConfig{Endpoint: "https://ollama.example.invalid", Model: "llama3"}),
	} {
		router := NewSimpleRouter(RoutingConfig{Default: p.Name()})
		router.RegisterProvider(p)
		_, _, err := router.Route(context.Background(), &CompletionRequest{PureInference: true, Metadata: RequestMetadata{PreferProvider: p.Name()}})
		if !errors.Is(err, ErrPureInferenceModelRefused) {
			t.Errorf("%s named: err = %v; want ErrPureInferenceModelRefused (a pure request names no provider)", p.Name(), err)
		}
		_, _, err = router.Route(context.Background(), &CompletionRequest{PureInference: true})
		if !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s default: err = %v; want ErrPureInferenceNoLocalProvider", p.Name(), err)
		}
	}
}

// A loopback llama.cpp-style server still serves an inference-only grant.
func TestPureInference_LoopbackLlamaCppServes(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"local-gguf"}]}`)
		case "/v1/chat/completions":
			hits.Add(1)
			reqBody, _ := io.ReadAll(r.Body)
			if strings.Contains(string(reqBody), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"LOCAL ANSWER\"},\"finish_reason\":null}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"LOCAL ANSWER"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(llama.Close)

	srv := newGrantAuthTestServer(t)
	router := NewSimpleRouter(RoutingConfig{Default: "llamacpp"})
	router.RegisterProvider(NewOpenAICompatProvider("llamacpp", ProviderConfig{Type: "llamacpp", Endpoint: llama.URL, Model: "local-gguf"}))
	srv.SetRouter(router)
	tok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)

	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "LOCAL ANSWER") || hits.Load() != 1 {
		t.Fatalf("chat: status = %d hits = %d body=%s; want 200 from the loopback server", w.Code, hits.Load(), w.Body.String())
	}
	w = sendWithGrant(srv, http.MethodPost, "/v1/messages", tok, `{"model":"local","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("messages: status = %d hits = %d body=%s; want 200 from the loopback server", w.Code, hits.Load(), w.Body.String())
	}
}

// With no routing.default_local, a remote "deepseek" (sorted before
// "lmstudio") is never picked for an inference-only grant.
func TestPureInference_DefaultSkipsRemoteFirstByName(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	remote := newRemoteSpy("deepseek", "https://api.deepseek.com")
	local := NewStubProvider("lmstudio", "local answer")
	router := NewSimpleRouter(RoutingConfig{Default: "deepseek"})
	router.RegisterProvider(remote)
	router.RegisterProvider(local)
	srv.SetRouter(router)

	for _, model := range []string{"local"} {
		local.lastRequest = nil
		w := httptest.NewRecorder()
		srv.handleChat(w, grantRequest("/v1/chat/completions",
			`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`, fakeInferenceGrant()))
		if w.Code != http.StatusOK || local.lastRequest == nil {
			t.Errorf("chat model %q: status = %d, lmstudio called = %v; want lmstudio; body=%s", model, w.Code, local.lastRequest != nil, w.Body.String())
		}
		w = httptest.NewRecorder()
		srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
			`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
		if w.Code != http.StatusOK {
			t.Errorf("messages model %q: status = %d; want lmstudio; body=%s", model, w.Code, w.Body.String())
		}
	}
	if remote.lastRequest != nil {
		t.Fatal("the remote provider was picked for an inference-only grant")
	}

	// Two on-device providers and no default_local: refuse rather than guess.
	router.RegisterProvider(NewStubProvider("mlx", "other local"))
	if _, _, err := router.Route(context.Background(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("two on-device providers, no default_local: err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
	// default_local naming the remote provider: refused, not reinterpreted.
	remoteDefault := NewSimpleRouter(RoutingConfig{DefaultLocal: "deepseek"})
	remoteDefault.RegisterProvider(remote)
	remoteDefault.RegisterProvider(NewStubProvider("lmstudio", "x"))
	if _, _, err := remoteDefault.Route(context.Background(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("default_local remote: err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
	if remote.lastRequest != nil {
		t.Fatal("the remote provider was called")
	}
}

func TestPureInferenceModelAllowed(t *testing.T) {
	t.Parallel()
	p := NewStubProvider("ollama", "x")
	p.model = "llama3:8b"
	for model, want := range map[string]bool{
		"":                   true,
		"llama3:8b":          true,
		"llama3":             false, // no prefix match
		"llama3:8b-instruct": false,
		"gpt-oss:120b-cloud": false,
		"qwen3-coder:cloud":  false,
		"other-model":        false,
	} {
		if got := pureInferenceModelAllowed(p, model); got != want {
			t.Errorf("pureInferenceModelAllowed(%q) = %v; want %v", model, got, want)
		}
	}
	cloudDefault := NewStubProvider("ollama", "x")
	cloudDefault.model = "gpt-oss:120b-cloud"
	if pureInferenceModelAllowed(cloudDefault, "") {
		t.Error("a provider whose configured model is cloud-hosted must not serve the default")
	}
}

// An inference-only caller cannot pass an arbitrary or cloud model to the
// local provider; root can.
func TestPureInference_UnlistedAndCloudModelsRefused(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	local := NewStubProvider("ollama-local", "x")
	local.model = "llama3:8b"
	router := NewSimpleRouter(RoutingConfig{Default: "ollama-local"})
	router.RegisterProvider(local)
	srv.SetRouter(router)

	for _, model := range []string{"gpt-oss:120b-cloud", "some-unlisted-model"} {
		w := httptest.NewRecorder()
		srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
			`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "inference_only_grant") {
			t.Errorf("messages model %q: status = %d body=%s; want 403", model, w.Code, w.Body.String())
		}
	}
	if local.lastRequest != nil {
		t.Fatal("the provider was called with a refused model")
	}
	// Even the provider's own configured model is refused by name: an
	// inference-only grant names "local" and nothing else.
	w := httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
		`{"model":"llama3:8b","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
	if w.Code != http.StatusForbidden || local.lastRequest != nil {
		t.Errorf("messages listed model by name: status = %d body=%s; want 403, not called", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
		`{"model":"local","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeInferenceGrant()))
	if w.Code != http.StatusOK {
		t.Errorf("messages local: status = %d body=%s; want 200", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleAnthropicMessages(w, grantRequest("/v1/messages",
		`{"model":"some-unlisted-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, fakeRootGrant()))
	if w.Code != http.StatusOK {
		t.Errorf("root unlisted model: status = %d; want 200 (unchanged)", w.Code)
	}

	// The chat route: a cloud model as the provider's configured default.
	cloudSrv := newTestServer(t)
	cloud := NewStubProvider("ollama-local", "x")
	cloud.model = "gpt-oss:120b-cloud"
	cr := NewSimpleRouter(RoutingConfig{Default: "ollama-local"})
	cr.RegisterProvider(cloud)
	cloudSrv.SetRouter(cr)
	w = httptest.NewRecorder()
	cloudSrv.handleChat(w, grantRequest("/v1/chat/completions",
		`{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":false}`, fakeInferenceGrant()))
	if w.Code != http.StatusForbidden || cloud.lastRequest != nil {
		t.Errorf("chat cloud default model: status = %d called = %v; want 403, not called", w.Code, cloud.lastRequest != nil)
	}
}

// Odd scope strings never widen a grant past inference-only.
func TestInferenceOnlyGrant_ScopeShapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		scope []string
		want  bool
	}{
		{[]string{"inference", ""}, true},
		{[]string{"inference", "Inference"}, true},
		{[]string{"inference", "inference "}, true},
		{[]string{"inference", " inference"}, true},
		{[]string{"inference", "test"}, true},
		{[]string{"inference", "managed-sessions:class:"}, true},
		{[]string{"inference", "write"}, false},
		{[]string{"inference", "node-root"}, false},
		{[]string{"inference", "managed-sessions:class:chat"}, false},
		{[]string{"inference", "oauth:introspect"}, false},
		{[]string{"Inference"}, false}, // holds no inference at all
		{[]string{"inference "}, false},
		{[]string{}, false},
	}
	for _, c := range cases {
		if got := inferenceOnlyGrant(&IdentityGrant{Scope: c.scope}); got != c.want {
			t.Errorf("inferenceOnlyGrant(%q) = %v; want %v", c.scope, got, c.want)
		}
	}
}

// Mint refuses scope strings that can only be mistakes; unknown names still
// mint (existing callers use their own).
func TestMint_RejectsMalformedScopeNames(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	for _, bad := range [][]string{{"inference", ""}, {"inference "}, {" inference"}, {"Inference"}, {"inference", "WRITE"}} {
		if _, err := srv.identityGrants.MintOrReuse("bad-scope", bad, 0); err == nil {
			t.Errorf("MintOrReuse(%q) succeeded; want an error", bad)
		}
	}
	if _, err := srv.identityGrants.MintOrReuse("custom-scope", []string{"inference", "test"}, 0); err != nil {
		t.Errorf("MintOrReuse with an unknown scope name: %v; want it accepted", err)
	}
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)
	w := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", rootTok, `{"surface":"odd","scope":["inference",""]}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("HTTP mint with an empty scope: status = %d body=%s; want 400", w.Code, w.Body.String())
	}
}

// Escaped paths are never on the allowlist: the mux matches the escaped form.
func TestInferenceOnlyGrant_EscapedPathsRefused(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio"})
	router.RegisterProvider(NewStubProvider("lmstudio", "local answer"))
	srv.SetRouter(router)
	tok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)
	for _, c := range [][2]string{
		{http.MethodGet, "/v1%2Fmodels"},
		{http.MethodGet, "/v1/model%73"},
		{http.MethodPost, "/v1/chat%2Fcompletions"},
		{http.MethodPost, "/v1%2Fchat%2Fcompletions"},
		{http.MethodPost, "/v1/%63hat/completions"},
		{http.MethodPost, "/v1%2Fmessages"},
		{http.MethodPost, "/v1/messages%2F"},
		{http.MethodPost, "/v1%2Fresponses"},
	} {
		w := sendWithGrant(srv, c[0], c[1], tok, `{"messages":[{"role":"user","content":"hi"}]}`)
		if !isInferenceOnlyRefusal(w) {
			t.Errorf("%s %s: status = %d body=%.120s; want 403 inference_only_grant", c[0], c[1], w.Code, w.Body.String())
		}
	}
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"local","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if w.Code != http.StatusOK {
		t.Errorf("plain path: status = %d; want 200", w.Code)
	}
}

// GET /v1/models for an inference-only grant lists only what it can name:
// "local", owned by the on-device provider it resolves to.
func TestInferenceOnlyGrant_ModelsListOnDeviceOnly(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("lmstudio", "x")
	local.model = "qwen-local"
	cloudModel := NewStubProvider("ollama-cloudy", "x")
	cloudModel.model = "gpt-oss:120b-cloud"
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "lmstudio"})
	router.RegisterProvider(newCLIStub("claude-code", "x"))
	router.RegisterProvider(newCloudStub("claude-oauth", "x"))
	router.RegisterProvider(newRemoteSpy("deepseek", "https://api.deepseek.com"))
	router.RegisterProvider(local)
	router.RegisterProvider(cloudModel)
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)

	ids := func(tok string) map[string]bool {
		w := sendWithGrant(srv, http.MethodGet, "/v1/models", tok, ``)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /v1/models: status = %d body=%s", w.Code, w.Body.String())
		}
		var body compatModelsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out := map[string]bool{}
		for _, m := range body.Data {
			out[m.ID] = true
		}
		return out
	}
	got := ids(pureTok)
	if len(got) != 1 || !got["local"] {
		t.Errorf("pure model list = %v; want only \"local\"", got)
	}
	for _, never := range []string{"lmstudio", "qwen-local", "ollama-cloudy", "claude-code", "claude-oauth", "deepseek", "gpt-oss:120b-cloud", "kernel-agent"} {
		if got[never] {
			t.Errorf("pure model list offers %q, which it cannot use: %v", never, got)
		}
	}
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)
	if root := ids(rootTok); len(root) <= len(got) {
		t.Errorf("root model list = %v; want the full menu (unchanged)", root)
	}
}

// The Responses shell does not echo the client's tools to an inference-only
// grant (they were dropped); root still sees them.
func TestInferenceOnlyGrant_ResponsesShellHasNoTools(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio"})
	router.RegisterProvider(NewStubProvider("lmstudio", "local answer"))
	srv.SetRouter(router)
	body := `{"model":"local","input":"hi","tools":[{"type":"function","name":"browser_click","parameters":{"type":"object"}}]}`
	shell := func(tok string) (tools []json.RawMessage, choice string) {
		w := sendWithGrant(srv, http.MethodPost, "/v1/responses", tok, body)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /v1/responses: status = %d body=%s", w.Code, w.Body.String())
		}
		var obj struct {
			Tools      []json.RawMessage `json:"tools"`
			ToolChoice json.RawMessage   `json:"tool_choice"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return obj.Tools, string(obj.ToolChoice)
	}
	if tools, choice := shell(mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)); len(tools) != 0 || choice != `"none"` {
		t.Errorf("pure: tools = %s, tool_choice = %s; want [] and \"none\"", tools, choice)
	}
	if tools, _ := shell(mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)); len(tools) != 1 {
		t.Errorf("root: tools = %s; want the client's tool echoed (unchanged)", tools)
	}
}
