// router_hidden_provider_test.go — an entry of providers.hidden.yaml is
// reached only by an inference-only grant whose surface is mapped to it in
// that file's routing.pure_inference_surface_providers. General routing, the model
// menus, the aliases, local_model and harness dispatch never see it, and an
// unmapped inference-only surface routes exactly as before.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeModelServer is a loopback OpenAI-compatible server that lists model
// and counts chat completions. down makes every request fail with 503.
func fakeModelServer(t *testing.T, model string, down bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"`+model+`"}]}`)
		case "/v1/chat/completions":
			hits.Add(1)
			_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer from `+model+`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// writeHiddenFile writes .cog/config/providers.hidden.yaml under root.
func writeHiddenFile(t *testing.T, root, body string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".cog", "config", providersHiddenFileName), body)
}

// hiddenEntryYAML is one providers.hidden.yaml entry under providers:.
func hiddenEntryYAML(name, typ, endpoint string) string {
	out := "  " + name + ":\n    type: " + typ + "\n"
	if endpoint != "" {
		out += "    endpoint: " + endpoint + "\n"
	}
	return out + "    model: example-model\n    routable: false\n"
}

// hiddenFixture is a router built by BuildRouter from a providers.yaml with
// one routable provider ("main") and a providers.hidden.yaml with one hidden
// one ("shadow-local").
type hiddenFixture struct {
	router     *SimpleRouter
	mainHits   *atomic.Int64
	shadowHits *atomic.Int64
}

// buildHiddenFixture writes providers.yaml and providers.hidden.yaml
// (mapping is the pure_inference_surface_providers value for review-shadow, shadowEndpoint
// overrides the hidden provider's endpoint when non-empty) and builds the
// router with no auto-discovery.
func buildHiddenFixture(t *testing.T, mainUp bool, mapping, shadowEndpoint string) hiddenFixture {
	t.Helper()
	return buildHiddenFixtureShadow(t, mainUp, true, mapping, shadowEndpoint)
}

// buildHiddenFixtureShadow is buildHiddenFixture with the hidden server's
// state chosen too: shadowUp false makes it answer 503 to everything.
func buildHiddenFixtureShadow(t *testing.T, mainUp, shadowUp bool, mapping, shadowEndpoint string) hiddenFixture {
	t.Helper()
	mainSrv, mainHits := fakeModelServer(t, "main-model", !mainUp)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", !shadowUp)
	if shadowEndpoint == "" {
		shadowEndpoint = shadowSrv.URL
	}
	root := makeWorkspace(t)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  main:
    type: openai-compat
    endpoint: `+mainSrv.URL+`
    model: main-model
routing:
  default: main
  fallback_chain:
    - main
`)
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", shadowEndpoint)+
		"routing:\n  pure_inference_surface_providers:\n    review-shadow: "+mapping+"\n")
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	sr, ok := r.(*SimpleRouter)
	if !ok {
		t.Fatalf("BuildRouter returned %T", r)
	}
	return hiddenFixture{router: sr, mainHits: mainHits, shadowHits: shadowHits}
}

// No general routing path selects the hidden provider: default, chain, the
// fallback tail with the chain down, the local aliases, its name, a
// provider/model id or its model id.
func TestHiddenProvider_NeverSelectedByGeneralRouting(t *testing.T) {
	isolateAgentConfig(t)
	f := buildHiddenFixture(t, true, "shadow-local", "")
	r := f.router
	ctx := context.Background()

	p, _, err := r.Route(ctx, &CompletionRequest{})
	if err != nil || p.Name() != "main" {
		t.Fatalf("default route = %v, %v; want main", p, err)
	}
	p, _, err = r.Route(ctx, &CompletionRequest{Metadata: RequestMetadata{PreferProvider: "shadow-local"}})
	if err != nil || p.Name() != "main" {
		t.Fatalf("PreferProvider shadow-local = %v, %v; want main (the hidden provider is not a candidate)", p, err)
	}
	if n, ok := r.ProviderForName("shadow-local"); ok {
		t.Errorf("ProviderForName(shadow-local) = %q; want not found", n)
	}
	if n, ok := r.ProviderForModel("example-model"); ok {
		t.Errorf("ProviderForModel(example-model) = %q; want not found", n)
	}
	if n, ok := r.LocalProvider(); !ok || n != "main" {
		t.Errorf("LocalProvider = %q, %v; want main", n, ok)
	}
	for _, alias := range []string{"local", "kernel-agent", "ollama"} {
		if res := ResolveModelRequest(r, alias, "t"); res.PreferProvider != "main" {
			t.Errorf("ResolveModelRequest(%q).PreferProvider = %q; want main", alias, res.PreferProvider)
		}
	}
	for _, model := range []string{"shadow-local", "shadow-local/example-model", "example-model"} {
		if IsKnownModel(r, model) {
			t.Errorf("IsKnownModel(%q) = true; want unknown", model)
		}
		if res := ResolveModelRequest(r, model, "t"); res.PreferProvider != "" {
			t.Errorf("ResolveModelRequest(%q).PreferProvider = %q; want none", model, res.PreferProvider)
		}
	}
	for _, id := range AvailableModelIDs(r) {
		if id == "shadow-local" || id == "example-model" {
			t.Errorf("AvailableModelIDs lists %q", id)
		}
	}
	seen := false
	r.RangeProviders(func(p Provider) { seen = seen || p.Name() == "shadow-local" })
	if seen {
		t.Error("RangeProviders visits the hidden provider")
	}

	// Chain down: the fallback tail would reach any other registered provider.
	down := buildHiddenFixture(t, false, "shadow-local", "")
	for _, req := range []*CompletionRequest{{}, {Metadata: RequestMetadata{PreferProvider: "shadow-local"}}, {ModelOverride: "example-model"}} {
		if p, _, err := down.router.Route(ctx, req); err == nil {
			t.Errorf("chain down, request %+v: routed to %q; want no available provider", req.Metadata, p.Name())
		}
	}
}

// Write and node-root callers naming the hidden provider get the unknown
// model answer, and /v1/models does not list it for them.
func TestHiddenProvider_WriteGrantCannotNameIt(t *testing.T) {
	isolateAgentConfig(t)
	f := buildHiddenFixture(t, true, "shadow-local", "")
	srv := newGrantAuthTestServer(t)
	srv.SetRouter(f.router)
	writeTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)

	errType := func(w *httptest.ResponseRecorder) string {
		var body struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return body.Error.Type
	}
	for _, tok := range []string{writeTok, rootTok} {
		unknown := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		for _, model := range []string{"shadow-local", "shadow-local/example-model", "example-model"} {
			w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
			if w.Code != unknown.Code || errType(w) != errType(unknown) {
				t.Errorf("model %q: status %d type %q; want the unknown-model answer %d %q", model, w.Code, errType(w), unknown.Code, errType(unknown))
			}
		}
		w := sendWithGrant(srv, http.MethodGet, "/v1/models", tok, ``)
		if strings.Contains(w.Body.String(), "shadow-local") || strings.Contains(w.Body.String(), "example-model") {
			t.Errorf("/v1/models lists the hidden provider: %s", w.Body.String())
		}
	}
	if f.shadowHits.Load() != 0 {
		t.Fatalf("hidden provider served %d requests", f.shadowHits.Load())
	}
}

// The mapped surface reaches the hidden provider; another inference-only
// surface is served exactly as before (the one routable on-device provider:
// the step-3 count does not include the hidden one).
func TestHiddenProvider_MappedSurfaceReachesItOthersUnchanged(t *testing.T) {
	isolateAgentConfig(t)
	f := buildHiddenFixture(t, true, "shadow-local", "")
	srv := newGrantAuthTestServer(t)
	srv.SetRouter(f.router)
	shadowTok := mintScopedTestGrant(t, srv, "review-shadow", ScopeInference)
	otherTok := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)

	for i, model := range []string{"", "local", "shadow-local", "example-model"} {
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", shadowTok, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if w.Code != http.StatusOK || f.shadowHits.Load() != int64(i+1) {
			t.Fatalf("review-shadow model %q: status %d, shadow hits %d; want 200 from the hidden provider; body=%s", model, w.Code, f.shadowHits.Load(), w.Body.String())
		}
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", shadowTok, `{"model":"main","messages":[{"role":"user","content":"hi"}],"stream":false}`); w.Code != http.StatusForbidden {
		t.Errorf("review-shadow naming main: status %d; want 403", w.Code)
	}
	w := sendWithGrant(srv, http.MethodGet, "/v1/models", shadowTok, ``)
	for _, want := range []string{`"local"`, `"shadow-local"`, `"example-model"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("review-shadow /v1/models missing %s: %s", want, w.Body.String())
		}
	}
	if strings.Contains(w.Body.String(), "main-model") {
		t.Errorf("review-shadow /v1/models lists main: %s", w.Body.String())
	}

	if f.mainHits.Load() != 0 {
		t.Fatalf("main served review-shadow requests")
	}
	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", otherTok, `{"messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if w.Code != http.StatusOK || f.mainHits.Load() != 1 {
		t.Fatalf("other surface: status %d, main hits %d; want 200 from main; body=%s", w.Code, f.mainHits.Load(), w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", otherTok, `{"model":"shadow-local","messages":[{"role":"user","content":"hi"}],"stream":false}`); w.Code != http.StatusForbidden {
		t.Errorf("other surface naming shadow-local: status %d; want 403", w.Code)
	}
	w = sendWithGrant(srv, http.MethodGet, "/v1/models", otherTok, ``)
	if strings.Contains(w.Body.String(), "shadow-local") || !strings.Contains(w.Body.String(), `"main"`) {
		t.Errorf("other surface /v1/models: %s; want main and not shadow-local", w.Body.String())
	}
	if f.shadowHits.Load() != 4 {
		t.Fatalf("shadow hits = %d; want 4", f.shadowHits.Load())
	}

	// The mapping applies only to a grant that makes the request
	// PureInference: a write grant on the mapped surface, even on the
	// PureInference path, is not mapped.
	write := &IdentityGrant{Surface: "review-shadow", Scope: []string{ScopeInference, ScopeWrite}}
	if p, err := f.router.pureLocalProvider(contextWithGrant(context.Background(), write)); err != nil || p.Name() != "main" {
		t.Errorf("write grant on review-shadow: %v, %v; want main", p, err)
	}
	seat := contextWithSeatGrant(contextWithGrant(context.Background(), &IdentityGrant{Surface: "review-shadow", Scope: []string{ScopeInference}}))
	if p, err := f.router.pureLocalProvider(seat); err != nil || p.Name() != "main" {
		t.Errorf("seat grant on review-shadow: %v, %v; want main", p, err)
	}
	if p, _, err := f.router.Route(contextWithGrant(context.Background(), write), &CompletionRequest{}); err != nil || p.Name() != "main" {
		t.Errorf("write grant on review-shadow, general route: %v, %v; want main", p, err)
	}
}

// A mapped surface whose provider is missing or off-device gets 503, and no
// other provider is tried.
func TestHiddenProvider_MappedSurfaceNoFallback(t *testing.T) {
	isolateAgentConfig(t)
	cases := map[string]hiddenFixture{
		"missing":    buildHiddenFixture(t, true, "absent-provider", ""),
		"off-device": buildHiddenFixture(t, true, "shadow-local", "http://192.0.2.1:9"),
	}
	for name, f := range cases {
		srv := newGrantAuthTestServer(t)
		srv.SetRouter(f.router)
		tok := mintScopedTestGrant(t, srv, "review-shadow", ScopeInference)
		for _, model := range []string{"", "local"} {
			w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s model %q: status %d; want 503; body=%s", name, model, w.Code, w.Body.String())
			}
		}
		g := &IdentityGrant{Surface: "review-shadow", Scope: []string{ScopeInference}}
		if _, _, err := f.router.Route(contextWithGrant(context.Background(), g), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: Route err = %v; want ErrPureInferenceNoLocalProvider", name, err)
		}
		if f.mainHits.Load() != 0 || f.shadowHits.Load() != 0 {
			t.Errorf("%s: main hits %d, shadow hits %d; want none", name, f.mainHits.Load(), f.shadowHits.Load())
		}
	}
}

// Config load drops a hidden entry that general routing could reach (named
// by routing, named like an auto-registered provider or like a provider in
// providers.yaml, of a type that cannot be hidden, with no explicit
// endpoint, off loopback, with a port not written plainly, without a plain
// routable: false, or on a server a default, a probe, config.yaml or a
// routable provider dials). Only that entry goes: the routable provider
// still loads and serves, routing is left as providers.yaml writes it (a
// reference to the dropped entry names nothing), and the mapped surface
// answers 503.
func TestHiddenProvider_ConfigDropsUnsafeEntryOnly(t *testing.T) {
	isolateAgentConfig(t)
	const base = `providers:
  main:
%MAINBODY%routing:
`
	const mainBody = "    type: openai-compat\n    endpoint: %MAIN%\n    model: main-model\n"
	cases := []struct {
		name, routing, kernel, endpoint, typ, main, mainBody, routable string
		noBuild                                                        bool
	}{
		{name: "default", routing: "  default: shadow-local\n"},
		{name: "default_local", routing: "  default: main\n  default_local: shadow-local\n"},
		{name: "fallback_chain", routing: "  default: main\n  fallback_chain: [main, shadow-local]\n"},
		{name: "process_state_routing", routing: "  default: main\n  process_state_routing:\n    receptive: shadow-local\n"},
		{name: "harness_provider", routing: "  default: main\n", kernel: "harness_provider: shadow-local\n"},
		{name: "auto-discovery port", routing: "  default: main\n", endpoint: "http://localhost:1234"},
		{name: "legacy probe port", routing: "  default: main\n", endpoint: "http://127.0.0.1:1234/v1"},
		{name: "ollama default port", routing: "  default: main\n", endpoint: "http://127.0.0.1:11434"},
		{name: "ipv6 loopback on a probe port", routing: "  default: main\n", endpoint: "http://[::1]:1234"},
		{name: "zero-padded probe port", routing: "  default: main\n", endpoint: "http://127.0.0.1:01234"},
		{name: "zero-padded port alone", routing: "  default: main\n", endpoint: "http://127.0.0.1:018081"},
		{name: "routable server written zero-padded", routing: "  default: main\n", endpoint: "http://127.0.0.1:18080", main: "http://127.0.0.1:018080"},
		{name: "ollama_embed_endpoint", routing: "  default: main\n", endpoint: "http://127.0.0.1:18085", kernel: "ollama_embed_endpoint: http://localhost:18085\n"},
		{name: "mod3_url", routing: "  default: main\n", endpoint: "http://127.0.0.1:18086", kernel: "mod3_url: http://localhost:18086\n"},
		{name: "mlx-supervised launch port (default 1235)", routing: "  default: main\n", endpoint: "http://127.0.0.1:1235",
			mainBody: "    type: mlx-supervised\n    model: main-model\n", noBuild: true},
		{name: "mlx-supervised launch port (from endpoint)", routing: "  default: main\n", endpoint: "http://127.0.0.1:18087",
			mainBody: "    type: mlx-supervised\n    endpoint: http://10.0.0.9:18087\n    model: main-model\n", noBuild: true},
		{name: "empty endpoint", routing: "  default: main\n", endpoint: "none"},
		{name: "empty endpoint ollama", routing: "  default: main\n", endpoint: "none", typ: "ollama"},
		{name: "off loopback", routing: "  default: main\n", endpoint: "http://192.0.2.1:18081"},
		{name: "type cannot be hidden", routing: "  default: main\n", typ: "mlx-supervised"},
		{name: "cli type", routing: "  default: main\n", typ: "claude-code"},
		{name: "shares the routable server (localhost vs 127.0.0.1)", routing: "  default: main\n", endpoint: "http://127.0.0.1:18080", main: "http://localhost:18080"},
		{name: "shares the routable server (0.0.0.0)", routing: "  default: main\n", endpoint: "http://localhost:18080", main: "http://0.0.0.0:18080/v1"},
		{name: "shares the routable server (ipv6)", routing: "  default: main\n", endpoint: "http://[::1]:18080", main: "http://127.0.0.1:18080"},
		{name: "shares a named routable host's port", routing: "  default: main\n", endpoint: "http://127.0.0.1:18080", main: "http://inference.example.test:18080"},
		{name: "auto-registered name lmstudio", routing: "  default: main\n", endpoint: "rename:lmstudio"},
		{name: "auto-registered name claude-oauth", routing: "  default: main\n", endpoint: "rename:claude-oauth"},
		{name: "auto-registered name ollama", routing: "  default: main\n", endpoint: "rename:ollama"},
		{name: "name used in providers.yaml", routing: "  default: main\n", endpoint: "rename:main"},
		{name: "routable missing", routing: "  default: main\n", routable: "none"},
		{name: "routable string", routing: "  default: main\n", routable: `"false"`},
		{name: "routable null", routing: "  default: main\n", routable: "~"},
		{name: "routable true", routing: "  default: main\n", routable: "true"},
	}
	for _, c := range cases {
		root := makeWorkspace(t)
		ep, hiddenName := c.endpoint, "shadow-local"
		if name, ok := strings.CutPrefix(ep, "rename:"); ok {
			hiddenName, ep = name, ""
		}
		switch ep {
		case "":
			ep = "http://127.0.0.1:18081"
		case "none":
			ep = ""
		}
		typ, mainEP, mb := c.typ, c.main, c.mainBody
		if typ == "" {
			typ = "openai-compat"
		}
		if mainEP == "" {
			mainEP = "http://127.0.0.1:18080"
		}
		if mb == "" {
			mb = mainBody
		}
		yml := strings.NewReplacer("%MAINBODY%", mb, "%MAIN%", mainEP).Replace(base)
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), strings.Replace(yml, "%MAIN%", mainEP, 1)+c.routing)
		entry := hiddenEntryYAML(hiddenName, typ, ep)
		switch c.routable {
		case "":
		case "none":
			entry = strings.Replace(entry, "    routable: false\n", "", 1)
		default:
			entry = strings.Replace(entry, "routable: false", "routable: "+c.routable, 1)
		}
		if c.kernel != "" {
			writeTestFile(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), c.kernel)
		}
		cfg, err := LoadConfig(root, 0)
		if err != nil {
			t.Fatalf("%s: LoadConfig: %v", c.name, err)
		}
		// Control: the same providers.yaml with no hidden file.
		ctl, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: control loadProvidersConfig: %v", c.name, err)
		}
		writeHiddenFile(t, root, "providers:\n"+entry+"routing:\n  pure_inference_surface_providers:\n    review-shadow: "+hiddenName+"\n")
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Errorf("%s: loadProvidersConfig err = %v; want the rest of the config loaded", c.name, err)
			continue
		}
		hpc, present := pcfg.Providers[hiddenName]
		kept := present && !hpc.IsRoutable()
		if why := pcfg.droppedReason(providersHiddenFileName, hiddenName); kept || why == "" {
			t.Errorf("%s: hidden entry kept=%v dropped=%q; want it dropped", c.name, kept, why)
		}
		if pc, ok := pcfg.Providers["main"]; !ok || !pc.IsRoutable() {
			t.Errorf("%s: main was dropped or hidden too", c.name)
		}
		// A routing reference to the dropped entry is left as written, so it
		// resolves to nothing, as a reference to an entry in no file does.
		rc := pcfg.Routing
		if rc.Default != ctl.Routing.Default || rc.DefaultLocal != ctl.Routing.DefaultLocal ||
			!reflect.DeepEqual(rc.FallbackChain, ctl.Routing.FallbackChain) || !reflect.DeepEqual(rc.ProcessStateRouting, ctl.Routing.ProcessStateRouting) {
			t.Errorf("%s: routing %+v; want it as providers.yaml writes it, %+v", c.name, rc, ctl.Routing)
		}
		if target, mapped := rc.PureInferenceSurfaceProviders["review-shadow"]; !mapped || target != "" {
			t.Errorf("%s: review-shadow mapping = %q, %v; want kept with no target (503)", c.name, target, mapped)
		}
		if c.noBuild {
			continue
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil || r == nil {
			t.Errorf("%s: BuildRouter = %v, %v; want a router with the rest", c.name, r, err)
			continue
		}
		sr := r.(*SimpleRouter)
		if _, ok := sr.ProviderForName("main"); !ok {
			t.Errorf("%s: main not registered", c.name)
		}
		g := &IdentityGrant{Surface: "review-shadow", Scope: []string{ScopeInference}}
		if _, _, err := sr.Route(contextWithGrant(context.Background(), g), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: review-shadow Route err = %v; want ErrPureInferenceNoLocalProvider", c.name, err)
		}
	}
}

// A refused mapping is reported at load: an empty surface key is removed,
// and a target that is empty, unknown, disabled or routable is cleared so
// the surface answers 503 and never reaches anything else.
func TestHiddenProvider_MappingTargetsCheckedAtLoad(t *testing.T) {
	isolateAgentConfig(t)
	root := makeWorkspace(t)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
routing:
  default: main
`)
	writeHiddenFile(t, root, `providers:
  shadow-local:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
    routable: false
  shadow-off:
    type: openai-compat
    endpoint: http://127.0.0.1:18082
    model: example-model
    routable: false
    enabled: false
routing:
  pure_inference_surface_providers:
    "": shadow-local
    "  ": shadow-local
    s-empty: ""
    s-unknown: no-such-provider
    s-disabled: shadow-off
    s-routable: main
    s-ok: shadow-local
    " s-trim ": " shadow-local "
    s-dup: shadow-local
    " s-dup": shadow-local
`)
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	m := pcfg.Routing.PureInferenceSurfaceProviders
	for k := range m {
		if strings.TrimSpace(k) != k || k == "" {
			t.Errorf("surface key %q kept untrimmed or empty", k)
		}
	}
	for _, s := range []string{"s-empty", "s-unknown", "s-disabled", "s-routable", "s-dup"} {
		if target, ok := m[s]; !ok || target != "" {
			t.Errorf("%s = %q, %v; want kept with no target", s, target, ok)
		}
	}
	if m["s-ok"] != "shadow-local" || m["s-trim"] != "shadow-local" {
		t.Errorf("s-ok = %q, s-trim = %q; want shadow-local", m["s-ok"], m["s-trim"])
	}
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	for _, s := range []string{"", "s-empty", "s-unknown", "s-disabled", "s-routable", "s-dup"} {
		g := &IdentityGrant{Surface: s, Scope: []string{ScopeInference}}
		_, mapped, err := r.(*SimpleRouter).pureSurfaceProvider(contextWithGrant(context.Background(), g))
		if s == "" {
			if mapped {
				t.Error("an empty surface is mapped")
			}
			continue
		}
		if !mapped || !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: mapped=%v err=%v; want mapped and ErrPureInferenceNoLocalProvider", s, mapped, err)
		}
	}
	g := &IdentityGrant{Surface: "s-trim", Scope: []string{ScopeInference}}
	if p, mapped, err := r.(*SimpleRouter).pureSurfaceProvider(contextWithGrant(context.Background(), g)); !mapped || err != nil || p.Name() != "shadow-local" {
		t.Errorf("s-trim: %v, %v, %v; want shadow-local", p, mapped, err)
	}
}

// local_model configures what general routing serves; it does not overwrite
// the hidden provider's model.
func TestHiddenProvider_LocalModelLeavesItsModel(t *testing.T) {
	isolateAgentConfig(t)
	root := makeWorkspace(t)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), "local_model: other-model\n")
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
routing:
  default: main
`)
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081"))
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	if got := pcfg.Providers["main"].Model; got != "other-model" {
		t.Errorf("main model = %q; want other-model (local_model applies as before)", got)
	}
	if got := pcfg.Providers["shadow-local"].Model; got != "example-model" {
		t.Errorf("shadow-local model = %q; want example-model", got)
	}
}

// Harness dispatch naming the hidden provider is told it is not configured,
// and the hidden server is never called.
func TestHiddenProvider_HarnessExplicitProviderRefused(t *testing.T) {
	isolateAgentConfig(t)
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
routing:
  default: main
`)
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL))
	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	_, dispErr := ctrl.DispatchToHarness(context.Background(), DispatchRequest{
		Task:           "hidden provider test",
		Provider:       "shadow-local",
		N:              1,
		TimeoutSeconds: 10,
	})
	var ace *AgentControllerError
	if !errors.As(dispErr, &ace) || ace.Code != "invalid_input" || !strings.Contains(ace.Message, "is not configured") {
		t.Fatalf("DispatchToHarness = %v; want invalid_input: not configured", dispErr)
	}
	if known := ace.Message[strings.Index(ace.Message, "(known:"):]; strings.Contains(known, "shadow-local") {
		t.Errorf("known list names the hidden provider: %s", ace.Message)
	}
	if shadowHits.Load() != 0 {
		t.Fatal("hidden provider was called by harness dispatch")
	}
}

// A routing reference to a dropped hidden entry stays as written and names
// nothing, exactly as a reference to an entry in no file. With
// routing.default_local naming it, an unmapped inference-only surface gets
// what it gets with no hidden file (503: default_local names nothing usable,
// so the one on-device provider is not picked), and so does the mapped one.
// With process_state_routing naming it, a request in that state takes the
// provider it takes with no hidden file (the fallback chain, not
// routing.default).
func TestHiddenProvider_DroppedEntryReferencesAsMain(t *testing.T) {
	isolateAgentConfig(t)
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	hidden := "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL) + mappingYAML
	build := func(providers, hiddenYAML string) *SimpleRouter {
		t.Helper()
		cfg := loadWorkspaceFiles(t, providers, "", hiddenYAML)
		if hiddenYAML != "" {
			pcfg, err := loadProvidersConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
				t.Fatal("the hidden entry was kept; the case is not exercised")
			}
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("BuildRouter: %v", err)
		}
		return r.(*SimpleRouter)
	}

	// default_local.
	oneLocal := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\n" +
		"routing:\n  default: main\n  default_local: shadow-local\n"
	ctl, got := build(oneLocal, ""), build(oneLocal, hidden)
	other := &IdentityGrant{Surface: "other-surface", Scope: []string{ScopeInference}}
	_, _, ctlErr := ctl.Route(contextWithGrant(context.Background(), other), &CompletionRequest{PureInference: true})
	if !errors.Is(ctlErr, ErrPureInferenceNoLocalProvider) {
		t.Fatalf("control: unmapped surface err = %v; want ErrPureInferenceNoLocalProvider (main's fail-closed default_local)", ctlErr)
	}
	for _, g := range []*IdentityGrant{other, {Surface: "review-shadow", Scope: []string{ScopeInference}}} {
		p, _, err := got.Route(contextWithGrant(context.Background(), g), &CompletionRequest{PureInference: true})
		if !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: Route = %v, %v; want ErrPureInferenceNoLocalProvider, as with no hidden file", g.Surface, p, err)
		}
	}
	for name, r := range map[string]*SimpleRouter{"control": ctl, "hidden file": got} {
		srv := newGrantAuthTestServer(t)
		srv.SetRouter(r)
		tok := mintScopedTestGrant(t, srv, "other-surface", ScopeInference)
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, `{"model":"","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: unmapped surface status %d; want 503; body=%s", name, w.Code, w.Body.String())
		}
	}
	if mainHits.Load() != 0 || shadowHits.Load() != 0 {
		t.Errorf("main hits %d, shadow hits %d; want none", mainHits.Load(), shadowHits.Load())
	}

	// process_state_routing.
	betaSrv, _ := fakeModelServer(t, "beta-model", false)
	twoRoutable := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\n" +
		"  beta:\n    type: openai-compat\n    endpoint: " + betaSrv.URL + "\n    model: beta-model\n" +
		"routing:\n  default: beta\n  fallback_chain: [main]\n  process_state_routing:\n    receptive: shadow-local\n"
	req := func() *CompletionRequest {
		return &CompletionRequest{Metadata: RequestMetadata{ProcessState: "receptive"}}
	}
	ctlP, _, err := build(twoRoutable, "").Route(context.Background(), req())
	if err != nil || ctlP.Name() != "main" {
		t.Fatalf("control: receptive route = %v, %v; want main (the missing name skips routing.default)", ctlP, err)
	}
	if p, _, err := build(twoRoutable, hidden).Route(context.Background(), req()); err != nil || p.Name() != ctlP.Name() {
		t.Errorf("receptive route = %v, %v; want %s, as with no hidden file", p, err, ctlP.Name())
	}
}
