// router_hidden_guard_test.go — each guard that keeps a routable: false
// provider out of general routing, out of operations health and off the
// boot path has a test here that fails when the guard is removed, and each
// reviewed bypass is reproduced and must fail closed.
package engine

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

// countingServer answers 200 to every request and counts them.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"example-model"}],"version":"0"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// closedLoopbackURL is a loopback URL nothing listens on.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr
}

func loadWorkspaceConfig(t *testing.T, providersYAML, localYAML string) *Config {
	t.Helper()
	root := makeWorkspace(t)
	if providersYAML != "" {
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), providersYAML)
	}
	if localYAML != "" {
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.local.yaml"), localYAML)
	}
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func shadowGrantCtx() context.Context {
	return contextWithGrant(context.Background(), &IdentityGrant{Surface: "review-shadow", Scope: []string{ScopeInference}})
}

// Attack A1 / blind A1: a hidden entry with no endpoint resolves to
// COGOS_LLM_ENDPOINT (or :1234). It is dropped, and neither auto-discovery
// nor the harness legacy probe dials that server.
func TestHiddenProvider_EmptyEndpointServerNotDiscovered(t *testing.T) {
	srv, _ := fakeModelServer(t, "example-model", false)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })

	const mainOnly = `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
routing:
  default: main
`
	// Control: with no hidden entry the server is discovered, so the
	// assertions below exercise a live discovery path.
	ctl, err := BuildRouter(loadWorkspaceConfig(t, mainOnly, ""))
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	if _, ok := ctl.(*SimpleRouter).ProviderForName("lmstudio"); !ok {
		t.Fatal("control: lmstudio not discovered; the probe below would prove nothing")
	}

	// The hidden entry declares no endpoint.
	cfg := loadWorkspaceConfig(t, strings.Replace(mainOnly, "routing:\n", `  shadow-local:
    type: openai-compat
    model: example-model
    routable: false
routing:
  pure_inference_surface_providers:
    review-shadow: shadow-local
`, 1), "")
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	sr := r.(*SimpleRouter)
	if _, ok := sr.ProviderForName("lmstudio"); ok {
		t.Error("auto-discovery registered lmstudio on the server the hidden entry would dial")
	}
	for _, model := range []string{"lmstudio/example-model", "example-model"} {
		if p, _, err := sr.Route(context.Background(), &CompletionRequest{ModelOverride: model}); err == nil && p.Name() == "lmstudio" {
			t.Errorf("general route for %q reached lmstudio", model)
		}
	}
	if _, _, err := sr.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("review-shadow: %v; want 503 (entry dropped)", err)
	}
	if err := legacyLocalProbeRefusal(cfg); err == nil {
		t.Error("harness legacy probe would dial the server the hidden entry would use")
	}
}

// Attack A4: COGOS_LLM_ENDPOINT pointing at the hidden server drops only the
// hidden entry; the router still builds and general routing works.
func TestHiddenProvider_EnvEndpointDropsOnlyHidden(t *testing.T) {
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	t.Setenv(localLLMEndpointEnv, shadowSrv.URL)
	cfg := loadWorkspaceConfig(t, `providers:
  main:
    type: openai-compat
    endpoint: `+mainSrv.URL+`
    model: main-model
  shadow-local:
    type: openai-compat
    endpoint: `+shadowSrv.URL+`
    model: example-model
    routable: false
routing:
  default: main
  pure_inference_surface_providers:
    review-shadow: shadow-local
`, "")
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil || r == nil {
		t.Fatalf("BuildRouter = %v, %v; want a router (inference must stay up)", r, err)
	}
	sr := r.(*SimpleRouter)
	p, _, err := sr.Route(context.Background(), &CompletionRequest{})
	if err != nil || p.Name() != "main" {
		t.Fatalf("general route = %v, %v; want main", p, err)
	}
	if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil || mainHits.Load() != 1 {
		t.Fatalf("main complete: %v (hits %d)", err, mainHits.Load())
	}
	if _, _, err := sr.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("review-shadow: %v; want 503", err)
	}
	if shadowHits.Load() != 0 {
		t.Error("hidden server was called")
	}
}

// Attack A3: a providers.yaml that mentions routable but does not parse
// must not fall back to probing local ports (the hidden server may be on
// one). A broken file that does not mention the new keys is handled as
// before (it probes), so an absent new config changes nothing.
func TestHiddenProvider_BrokenFileDoesNotProbeLocalPorts(t *testing.T) {
	srv, hits := countingServer(t)
	savedCand, savedWK := localBackendProbeCandidates, openaiCompatWellKnownEndpoints
	localBackendProbeCandidates = append(localBackendProbeCandidates[:0:0], localBackendProbeCandidates...)
	for i := range localBackendProbeCandidates {
		localBackendProbeCandidates[i].endpoint = srv.URL
	}
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { localBackendProbeCandidates, openaiCompatWellKnownEndpoints = savedCand, savedWK })
	t.Setenv(localLLMEndpointEnv, srv.URL)

	broken := `providers:
  shadow-local:
    type: ollama
    model: example-model
    routable: "false"
`
	cfg := loadWorkspaceConfig(t, broken, "")
	if _, err := loadProvidersConfig(cfg); !errors.Is(err, ErrProvidersConfigUnsafe) {
		t.Fatalf("loadProvidersConfig err = %v; want ErrProvidersConfigUnsafe", err)
	}
	r, err := BuildRouter(cfg)
	if err != nil || r == nil {
		t.Fatalf("BuildRouter = %v, %v; want a router", r, err)
	}
	r.(*SimpleRouter).RangeProviders(func(p Provider) {
		if p.Name() != claudeOAuthAutoProviderName {
			t.Errorf("registered %q from a broken file", p.Name())
		}
	})
	if hits.Load() != 0 {
		t.Errorf("a local port was probed %d times", hits.Load())
	}
	if err := legacyLocalProbeRefusal(cfg); err == nil {
		t.Error("harness legacy probe allowed with an unsafe broken file")
	}

	// Control: a broken file without the new keys probes as before.
	ctl := loadWorkspaceConfig(t, "providers:\n  x:\n    timeout: \"soon\"\n", "")
	if _, err := BuildRouter(ctl, WithoutAutoDiscovery()); err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	if hits.Load() == 0 {
		t.Error("control: a broken file without the new keys no longer probes")
	}
	if err := legacyLocalProbeRefusal(ctl); err != nil {
		t.Errorf("control: legacy probe refused: %v", err)
	}
}

// Blind B1: routable in providers.local.yaml overlays the base entry.
func TestHiddenProvider_OverlayRoutableMerges(t *testing.T) {
	t.Parallel()
	cfg := loadWorkspaceConfig(t, `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
  shadow-local:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
routing:
  default: main
`, `providers:
  shadow-local:
    routable: false
routing:
  pure_inference_surface_providers:
    review-shadow: shadow-local
`)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	if pcfg.Providers["shadow-local"].IsRoutable() {
		t.Fatal("overlay routable: false was not merged; the entry is routable")
	}
	if pcfg.Routing.PureInferenceSurfaceProviders["review-shadow"] != "shadow-local" {
		t.Errorf("mapping = %v", pcfg.Routing.PureInferenceSurfaceProviders)
	}
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	sr := r.(*SimpleRouter)
	if _, ok := sr.ProviderForName("shadow-local"); ok {
		t.Error("shadow-local is in the routing pool")
	}
	if _, ok := sr.hidden["shadow-local"]; !ok {
		t.Error("shadow-local is not registered as hidden")
	}
}

// Attack B2: an overlay that mentions routable but does not parse must not
// leave the base entry it may have hidden routable.
func TestHiddenProvider_BrokenOverlayFailsSafe(t *testing.T) {
	const base = `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
  shadow-local:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
  cloud:
    type: anthropic
    endpoint: https://api.example.test
    model: cloud-model
routing:
  default: main
`
	// A type error: the overlay is still YAML, so only what it names goes.
	cfg := loadWorkspaceConfig(t, base, "providers:\n  shadow-local:\n    routable: \"false\"\nrouting:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n")
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("type error: loadProvidersConfig: %v", err)
	}
	if _, ok := pcfg.Providers["shadow-local"]; ok {
		t.Error("type error: the entry the broken overlay names stayed routable")
	}
	if _, ok := pcfg.Providers["main"]; !ok {
		t.Error("type error: main dropped")
	}
	if target, ok := pcfg.Routing.PureInferenceSurfaceProviders["review-shadow"]; !ok || target != "" {
		t.Errorf("type error: review-shadow = %q, %v; want reserved with no target", target, ok)
	}
	if pcfg.localUntrusted {
		t.Error("type error: local probing turned off; only the named entry should go")
	}

	// A syntax error: nothing in the overlay is readable, so every base
	// entry on this machine goes, cloud entries stay, local probing is off.
	srv, hits := countingServer(t)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })
	cfg = loadWorkspaceConfig(t, base, "providers:\n  shadow-local: {routable: false\n")
	pcfg, err = loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("syntax error: loadProvidersConfig: %v", err)
	}
	for _, n := range []string{"main", "shadow-local"} {
		if _, ok := pcfg.Providers[n]; ok {
			t.Errorf("syntax error: local entry %q kept", n)
		}
	}
	if _, ok := pcfg.Providers["cloud"]; !ok {
		t.Error("syntax error: cloud entry dropped; general inference should stay up")
	}
	if !pcfg.localUntrusted {
		t.Error("syntax error: local probing still on")
	}
	r, err := BuildRouter(cfg)
	if err != nil || r == nil {
		t.Fatalf("syntax error: BuildRouter = %v, %v", r, err)
	}
	if _, ok := r.(*SimpleRouter).ProviderForName("cloud"); !ok {
		t.Error("syntax error: cloud not registered")
	}
	if hits.Load() != 0 {
		t.Errorf("syntax error: a local port was probed %d times", hits.Load())
	}
	if err := legacyLocalProbeRefusal(cfg); err == nil {
		t.Error("syntax error: harness legacy probe allowed")
	}

	// Control: a broken overlay without the new keys is ignored as before.
	cfg = loadWorkspaceConfig(t, base, "providers:\n  main: {timeout: 5\n")
	pcfg, err = loadProvidersConfig(cfg)
	if err != nil || len(pcfg.Providers) != 3 || pcfg.localUntrusted {
		t.Errorf("control: %v, %d providers, untrusted=%v; want the base unchanged", err, len(pcfg.Providers), pcfg.localUntrusted)
	}
}

// hungListener accepts connections and never answers.
func hungListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return "http://" + l.Addr().String()
}

// Attack B1 / blind B3: a hung hidden endpoint does not delay BuildRouter's
// synchronous warm-up or a routing tick: probeAll never probes it.
func TestHiddenProvider_HungEndpointKeptOffRoutingProbes(t *testing.T) {
	t.Parallel()
	mainSrv, _ := fakeModelServer(t, "main-model", false)
	hung := hungListener(t)
	cfg := loadWorkspaceConfig(t, `providers:
  main:
    type: openai-compat
    endpoint: `+mainSrv.URL+`
    model: main-model
  shadow-local:
    type: openai-compat
    endpoint: `+hung+`
    model: example-model
    routable: false
routing:
  default: main
  pure_inference_surface_providers:
    review-shadow: shadow-local
`, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	start := time.Now()
	r, err := BuildRouter(cfg, WithoutAutoDiscovery(), WithRouterContext(ctx))
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	if d := time.Since(start); d > probeTimeout/2 {
		t.Errorf("BuildRouter took %s with a hung hidden endpoint; want well under probeTimeout (%s)", d, probeTimeout)
	}
	sr := r.(*SimpleRouter)
	start = time.Now()
	sr.probeAll(ctx)
	if d := time.Since(start); d > probeTimeout/2 {
		t.Errorf("probeAll took %s; want well under probeTimeout", d)
	}
	snap := sr.avail.Load()
	if snap == nil {
		t.Fatal("no routing snapshot")
	}
	if _, ok := (*snap)["shadow-local"]; ok {
		t.Error("probeAll probed the hidden provider")
	}
	if st, ok := (*snap)["main"]; !ok || !st.ready {
		t.Errorf("main not ready in the routing snapshot: %+v", st)
	}
	// The hidden snapshot is filled off the routing path.
	deadline := time.Now().Add(3 * probeTimeout)
	for {
		if hs := sr.hiddenAvail.Load(); hs != nil {
			if st, ok := (*hs)["shadow-local"]; ok {
				if st.ready {
					t.Error("hung hidden provider reported ready")
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("hidden availability never probed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Blind B3: a request served by the hidden provider is not in Stats: not in
// RequestsByProvider, TotalRequests or the sovereignty ratio.
func TestHiddenProvider_NotInStats(t *testing.T) {
	t.Parallel()
	f := buildHiddenFixture(t, true, "shadow-local", "")
	if _, _, err := f.router.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); err != nil {
		t.Fatalf("mapped route: %v", err)
	}
	st := f.router.Stats()
	if _, ok := st.RequestsByProvider["shadow-local"]; ok || st.TotalRequests != 0 {
		t.Errorf("after a mapped request: total %d, by provider %v; want nothing counted", st.TotalRequests, st.RequestsByProvider)
	}
	if _, _, err := f.router.Route(context.Background(), &CompletionRequest{}); err != nil {
		t.Fatalf("general route: %v", err)
	}
	st = f.router.Stats()
	if st.TotalRequests != 1 || st.RequestsByProvider["main"] != 1 || len(st.RequestsByProvider) != 1 || st.SovereigntyRatio != 1 {
		t.Errorf("after a general request: %+v; want main only, ratio 1", st)
	}
}

// Blind A-OK3 made a test: the target is configured and registered but its
// server is down, so the mapped surface gets 503 and nothing else is tried.
func TestHiddenProvider_MappedSurfaceTargetServerDown(t *testing.T) {
	t.Parallel()
	f := buildHiddenFixtureShadow(t, true, false, "shadow-local", "")
	if _, ok := f.router.hidden["shadow-local"]; !ok {
		t.Fatal("hidden provider not registered; the case is not exercised")
	}
	srv := newGrantAuthTestServer(t)
	srv.SetRouter(f.router)
	tok := mintScopedTestGrant(t, srv, "review-shadow", ScopeInference)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		body := `{"model":"","messages":[{"role":"user","content":"hi"}],"stream":false}`
		if path == "/v1/messages" {
			body = `{"model":"local","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
		}
		if w := sendWithGrant(srv, http.MethodPost, path, tok, body); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d; want 503; body=%s", path, w.Code, w.Body.String())
		}
	}
	if _, _, err := f.router.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("Route err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
	if f.mainHits.Load() != 0 || f.shadowHits.Load() != 0 {
		t.Errorf("main hits %d, shadow hits %d; want none", f.mainHits.Load(), f.shadowHits.Load())
	}
}

// Blind B3: resolveLocalProviderTimeout never takes a hidden provider's
// timeout. (Its routing.default_local check is also guarded, but load drops
// a hidden entry that default_local names, so that guard is defence in
// depth and not reachable from a loaded config.)
func TestHiddenProvider_LocalTimeoutIgnoresHidden(t *testing.T) {
	t.Parallel()
	cfg := loadWorkspaceConfig(t, `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
  shadow-local:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
    timeout: 777
    routable: false
routing:
  default: main
`, "")
	if got := resolveLocalProviderTimeout(cfg); got != 0 {
		t.Errorf("resolveLocalProviderTimeout = %d; want 0 (the hidden provider's timeout is not used)", got)
	}
}

// Attack B4: a hidden provider gets no model-state reconciler, even with
// options.model_state.manage: true.
func TestHiddenProvider_NoModelStateReconciler(t *testing.T) {
	t.Parallel()
	pc := ProviderConfig{
		Type:     "lmstudio",
		Endpoint: "http://127.0.0.1:18081",
		Model:    "example-model",
		Options:  map[string]interface{}{"model_state": map[string]interface{}{"manage": true, "model": "example-model", "context_length": 4096}},
	}
	routable := pc
	if _, err := makeProvider("hidden-guard-routable", routable, nil); err != nil {
		t.Fatalf("makeProvider: %v", err)
	}
	if _, err := reconcile.GetProvider(lmsModelStateType + "/hidden-guard-routable"); err != nil {
		t.Fatalf("control: routable provider got no reconciler (%v); the check below proves nothing", err)
	}
	f := false
	pc.Routable = &f
	if _, err := makeProvider("hidden-guard-shadow", pc, nil); err != nil {
		t.Fatalf("makeProvider: %v", err)
	}
	if _, err := reconcile.GetProvider(lmsModelStateType + "/hidden-guard-shadow"); err == nil {
		t.Error("a routable: false provider registered a model-state reconciler")
	}
}

// Attack B4: doctor lists a hidden provider labelled hidden and never as a
// routing-health WARN or FAIL, and lists a dropped hidden entry.
func TestHiddenProvider_DoctorLabelsHidden(t *testing.T) {
	t.Parallel()
	dead := closedLoopbackURL(t)
	cfg := loadWorkspaceConfig(t, `providers:
  shadow-local:
    type: openai-compat
    endpoint: `+dead+`
    model: example-model
    routable: false
  shadow-bad:
    type: openai-compat
    model: example-model
    routable: false
routing: {}
`, "")
	var g DoctorGroup
	doctorProviderEndpoints(&g, cfg.WorkspaceRoot, DoctorOptions{})
	var sawHidden, sawDropped bool
	for _, c := range g.Checks {
		if strings.Contains(c.Name, "shadow-local") {
			sawHidden = true
			if !strings.Contains(c.Name, "hidden") {
				t.Errorf("check %q not labelled hidden", c.Name)
			}
			if c.Status == StatusWarn || c.Status == StatusFail {
				t.Errorf("hidden check %q counted as routing health: %s", c.Name, c.Status)
			}
		}
		if strings.Contains(c.Name, "shadow-bad") && strings.Contains(c.Detail, "dropped") {
			sawDropped = true
		}
	}
	if !sawHidden || !sawDropped {
		t.Errorf("hidden listed=%v dropped listed=%v; checks=%+v", sawHidden, sawDropped, g.Checks)
	}
}

// Blind B3: harness dispatch by model id never constructs a hidden
// provider whose name the static alias table resolves to (Path 1).
func TestHiddenProvider_HarnessModelRouteRefused(t *testing.T) {
	t.Setenv(localLLMEndpointEnv, closedLoopbackURL(t))
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  codex:
    type: openai-compat
    endpoint: `+shadowSrv.URL+`
    model: example-model
    routable: false
routing: {}
`)
	if res := ResolveModelRequest(nil, "codex", ""); res.PreferProvider != "codex" {
		t.Fatalf("static alias table no longer maps codex (%q); pick another name", res.PreferProvider)
	}
	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	_, _ = ctrl.DispatchToHarness(context.Background(), DispatchRequest{
		Task:           "hidden provider model route",
		Model:          "codex",
		N:              1,
		TimeoutSeconds: 10,
	})
	if shadowHits.Load() != 0 {
		t.Fatal("harness model-route dispatch reached the hidden provider")
	}
}

// A router built without load (NewSimpleRouter) whose mapping names a
// routable provider still answers 503: only a hidden provider is a target.
func TestHiddenProvider_MappingNeverReachesRoutablePool(t *testing.T) {
	t.Parallel()
	srv, hits := fakeModelServer(t, "main-model", false)
	r := NewSimpleRouter(RoutingConfig{PureInferenceSurfaceProviders: map[string]string{"review-shadow": "main"}})
	r.RegisterProvider(NewOpenAICompatProvider("main", ProviderConfig{Type: "openai-compat", Endpoint: srv.URL, Model: "main-model"}))
	if _, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("Route err = %v; want ErrPureInferenceNoLocalProvider", err)
	}
	if hits.Load() != 0 {
		t.Error("routable provider served the mapped surface")
	}
}

// Attack A4 for harness dispatch: harness_provider naming a hidden entry
// drops the entry, and dispatch falls through to the legacy path instead of
// failing every request with "not configured".
func TestHiddenProvider_HarnessProviderDroppedFallsThrough(t *testing.T) {
	t.Setenv(localLLMEndpointEnv, closedLoopbackURL(t))
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.HarnessProvider = "shadow-local"
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), `providers:
  shadow-local:
    type: openai-compat
    endpoint: `+shadowSrv.URL+`
    model: example-model
    routable: false
routing: {}
`)
	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	_, dispErr := ctrl.DispatchToHarness(context.Background(), DispatchRequest{Task: "t", N: 1, TimeoutSeconds: 10})
	var ace *AgentControllerError
	if errors.As(dispErr, &ace) && strings.Contains(ace.Message, "harness_provider") {
		t.Fatalf("dispatch failed on the dropped harness_provider: %v", dispErr)
	}
	if dispErr == nil || !strings.Contains(dispErr.Error(), "local llm") {
		t.Errorf("dispatch err = %v; want the legacy path's local llm error", dispErr)
	}
	if shadowHits.Load() != 0 {
		t.Fatal("hidden provider was called")
	}
}
