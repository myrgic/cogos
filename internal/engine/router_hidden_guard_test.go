// router_hidden_guard_test.go — each guard that keeps an entry of
// providers.hidden.yaml out of general routing, out of operations health
// and off the boot path has a test here that fails when the guard is
// removed; each reviewed bypass is reproduced and must fail closed; and a
// config with no hidden entry, broken files included, behaves as before.
package engine

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

// countingServer answers 200 to every request with a model list and counts
// them.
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

// zeroPadded writes rawURL's port with a leading zero ("…:1234" → "…:01234").
func zeroPadded(rawURL string) string {
	i := strings.LastIndex(rawURL, ":")
	return rawURL[:i+1] + "0" + rawURL[i+1:]
}

// loadWorkspaceFiles writes the providers files given (empty = absent) and
// loads the workspace config.
func loadWorkspaceFiles(t *testing.T, providersYAML, localYAML, hiddenYAML string) *Config {
	t.Helper()
	root := makeWorkspace(t)
	if providersYAML != "" {
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), providersYAML)
	}
	if localYAML != "" {
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.local.yaml"), localYAML)
	}
	if hiddenYAML != "" {
		writeHiddenFile(t, root, hiddenYAML)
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

// pointProbesAt makes every default local address (auto-discovery, the
// no-config probe, COGOS_LLM_ENDPOINT) the given URL, for this test.
func pointProbesAt(t *testing.T, url string) {
	t.Helper()
	savedCand, savedWK := localBackendProbeCandidates, openaiCompatWellKnownEndpoints
	localBackendProbeCandidates = append(localBackendProbeCandidates[:0:0], localBackendProbeCandidates...)
	for i := range localBackendProbeCandidates {
		localBackendProbeCandidates[i].endpoint = url
	}
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: url}}
	t.Cleanup(func() { localBackendProbeCandidates, openaiCompatWellKnownEndpoints = savedCand, savedWK })
	t.Setenv(localLLMEndpointEnv, url)
}

func registeredNames(r Router) []string {
	var out []string
	r.(*SimpleRouter).RangeProviders(func(p Provider) { out = append(out, p.Name()) })
	sort.Strings(out)
	return out
}

const mappingYAML = "routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n"

// Attack A1 / blind A1 (round 1): a hidden entry with no endpoint resolves
// to COGOS_LLM_ENDPOINT (or :1234). It is dropped, auto-discovery does not
// register a provider there, and the harness legacy probe does not dial it.
func TestHiddenProvider_EmptyEndpointServerNotDiscovered(t *testing.T) {
	srv, hits := countingServer(t)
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
	ctl, err := BuildRouter(loadWorkspaceFiles(t, mainOnly, "", ""))
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	if _, ok := ctl.(*SimpleRouter).ProviderForName("lmstudio"); !ok {
		t.Fatal("control: lmstudio not discovered; the probe below would prove nothing")
	}

	cfg := loadWorkspaceFiles(t, mainOnly, "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "")+mappingYAML)
	before := hits.Load()
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	sr := r.(*SimpleRouter)
	if _, ok := sr.ProviderForName("lmstudio"); ok {
		t.Error("auto-discovery registered lmstudio on the server the hidden entry would dial")
	}
	if _, _, err := sr.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("review-shadow: %v; want 503 (entry dropped)", err)
	}
	var g legacyProbeGuard
	if _, err := g.detectLegacyTarget(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), errHiddenClaimed.Error()) {
		t.Errorf("harness legacy probe = %v; want the claimed target left alone", err)
	}
	if n := hits.Load() - before; n != 0 {
		t.Errorf("the server the hidden entry would dial got %d requests", n)
	}
}

// Attack A4 (round 1): COGOS_LLM_ENDPOINT pointing at the hidden server
// drops only the hidden entry; the router still builds and general
// routing works.
func TestHiddenProvider_EnvEndpointDropsOnlyHidden(t *testing.T) {
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	t.Setenv(localLLMEndpointEnv, shadowSrv.URL)
	cfg := loadWorkspaceFiles(t, `providers:
  main:
    type: openai-compat
    endpoint: `+mainSrv.URL+`
    model: main-model
routing:
  default: main
`, "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL)+mappingYAML)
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

// Round 2, attack A1 / blind A1: a zero-padded port dials the same server
// ("…:0P" is port P), so it never gets past the server comparison, in
// either direction, and the claim it makes covers port P.
func TestHiddenProvider_ZeroPaddedPortScenarios(t *testing.T) {
	// Scenario 1: routable main on P, hidden entry on 0P.
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	main := "providers:\n  main:\n    type: openai-compat\n    endpoint: %s\n    model: main-model\nrouting:\n  default: main\n"
	for _, c := range []struct{ name, mainEP, hiddenEP string }{
		{"hidden padded", mainSrv.URL, zeroPadded(mainSrv.URL)},
		{"routable padded", zeroPadded(mainSrv.URL), mainSrv.URL},
	} {
		cfg := loadWorkspaceFiles(t, strings.Replace(main, "%s", c.mainEP, 1), "",
			"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", c.hiddenEP)+mappingYAML)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
			t.Errorf("%s: the hidden entry was kept on the routable provider's server", c.name)
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", c.name, err)
		}
		if _, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: review-shadow = %v; want 503", c.name, err)
		}
	}
	if mainHits.Load() != 0 {
		t.Errorf("main's server served %d mapped requests", mainHits.Load())
	}

	// Scenario 2: COGOS_LLM_ENDPOINT and auto-discovery on P, hidden entry
	// on 0P: dropped, nothing discovered there, legacy probe left alone.
	srv, hits := countingServer(t)
	pointProbesAt(t, srv.URL)
	cfg := loadWorkspaceFiles(t, "providers: {}\n", "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", zeroPadded(srv.URL))+mappingYAML)
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("scenario 2: BuildRouter: %v", err)
	}
	if _, ok := r.(*SimpleRouter).ProviderForName("lmstudio"); ok {
		t.Error("scenario 2: lmstudio auto-discovered on the hidden server")
	}
	if pcfg, _ := loadProvidersConfig(cfg); pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
		t.Error("scenario 2: the hidden entry was kept")
	}
	var g legacyProbeGuard
	if _, err := g.detectLegacyTarget(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), errHiddenClaimed.Error()) {
		t.Errorf("scenario 2: legacy probe = %v; want the claimed target left alone", err)
	}
	if hits.Load() != 0 {
		t.Errorf("scenario 2: the hidden server got %d requests", hits.Load())
	}
}

// Round 2, attack A2 / blind B1: a providers.yaml that does not parse is
// handled exactly as main handles it (fall back to probing local backends,
// legacy probe on), whether or not a comment or a model name contains
// "routable".
func TestHiddenProvider_BrokenProvidersYAMLBehavesAsMain(t *testing.T) {
	srv, hits := countingServer(t)
	pointProbesAt(t, srv.URL)
	variants := map[string]string{
		"type error":                 "providers:\n  x:\n    timeout: \"soon\"\n",
		"type error, comment":        "providers:\n  x:\n    timeout: \"soon\"\n# note: every entry here is routable\n",
		"type error, model name":     "providers:\n  x:\n    model: acme/routable-7b\n    timeout: \"soon\"\n",
		"type error, non-routable":   "# nothing here is non-routable\nproviders:\n  x:\n    timeout: \"soon\"\n",
		"syntax error":               "providers:\n  x: {timeout: 5\n",
		"syntax error, comment":      "# routable entries live here\nproviders:\n  x: {timeout: 5\n",
		"syntax error, routable key": "providers:\n  x: {routable: false\n",
	}
	var control []string
	for _, name := range []string{"type error", "type error, comment", "type error, model name", "type error, non-routable", "syntax error", "syntax error, comment", "syntax error, routable key"} {
		cfg := loadWorkspaceFiles(t, variants[name], "", "")
		before := hits.Load()
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", name, err)
		}
		got := registeredNames(r)
		if control == nil {
			control = got
			if len(control) == 0 {
				t.Fatal("control: nothing registered from the probe; the comparison proves nothing")
			}
		}
		if !reflect.DeepEqual(got, control) {
			t.Errorf("%s: registered %v; want %v (as main)", name, got, control)
		}
		if hits.Load() == before {
			t.Errorf("%s: no local backend probed; main probes", name)
		}
		var g legacyProbeGuard
		if _, err := g.detectLegacyTarget(context.Background(), cfg); err != nil {
			t.Errorf("%s: legacy probe = %v; want it to run as on main", name, err)
		}
	}
}

// Round 2, attack A2 S2 / A3 / B1 and blind B1: providers.local.yaml loads
// exactly as main loads it. A broken overlay is ignored whatever its
// comments say, and an overlay that parses never loses an entry without a
// routable key.
func TestHiddenProvider_OverlayBehavesAsMain(t *testing.T) {
	t.Parallel()
	const base = `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
  cloud:
    type: anthropic
    endpoint: https://api.example.test
    model: cloud-model
routing:
  default: main
`
	want, err := loadProvidersConfig(loadWorkspaceFiles(t, base, "", ""))
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	ignored := map[string]string{
		"type error, comment":       "# nothing here is non-routable\nproviders: {main: {timeout: \"slow\"}}\n",
		"type error, model name":    "providers:\n  main: {timeout: \"slow\", model: acme/routable-7b}\n",
		"type error, hidden entry":  "providers:\n  main: {timeout: \"slow\"}\n  shadow-local: {type: openai-compat, endpoint: http://127.0.0.1:18081, routable: false}\n",
		"syntax error, comment":     "# routable\nproviders:\n  main: {timeout: 5\n",
		"syntax error, routable":    "providers:\n  shadow-local: {type: openai-compat, routable: false\n",
		"syntax error, surface map": "routing:\n  pure_inference_surface_providers: {review-shadow: main\n",
	}
	for name, overlay := range ignored {
		cfg := loadWorkspaceFiles(t, base, overlay, "")
		got, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !reflect.DeepEqual(got.Providers, want.Providers) || !reflect.DeepEqual(got.Routing, want.Routing) || len(got.dropped) != 0 {
			t.Errorf("%s: overlay not ignored as on main: providers %v routing %+v dropped %v", name, got.Providers, got.Routing, got.dropped)
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", name, err)
		}
		if _, ok := r.(*SimpleRouter).ProviderForName("main"); !ok {
			t.Errorf("%s: main not registered", name)
		}
	}

	// Attack round 2 A3: the overlay parses (routable is not a field of
	// providers.local.yaml, so routable: "false" is no type error). Only
	// the entry carrying the key is left out; main's tuning applies.
	cfg := loadWorkspaceFiles(t, base, "providers:\n  main: {timeout: 120}\n  shadow-local: {type: openai-compat, endpoint: http://127.0.0.1:18081, routable: \"false\"}\n", "")
	got, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("typo overlay: %v", err)
	}
	if pc, ok := got.Providers["main"]; !ok || pc.Timeout != 120 || !pc.IsRoutable() {
		t.Errorf("typo overlay: main = %+v, %v; want kept, routable, timeout 120", pc, ok)
	}
	if _, ok := got.Providers["shadow-local"]; ok || got.droppedReason("providers.local.yaml", "shadow-local") == "" {
		t.Error("typo overlay: the overlay entry carrying routable was merged")
	}
	if got.Routing.Default != "main" {
		t.Errorf("typo overlay: default = %q", got.Routing.Default)
	}
}

// An entry outside providers.hidden.yaml that carries a routable key (a
// real YAML key, not a comment or a model name) is dropped with a pointer
// to the hidden file; a pure_inference_surface_providers key there is
// ignored. In the overlay only the overlay entry goes; the base entry it
// would have changed stays as it is.
func TestHiddenProvider_RoutableKeyOutsideHiddenFileDropsEntry(t *testing.T) {
	t.Parallel()
	cfg := loadWorkspaceFiles(t, `# entries here are routable; routable: false belongs elsewhere
providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: acme/routable-7b
  moved:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
    routable: false
  moved-true:
    type: openai-compat
    endpoint: http://127.0.0.1:18082
    model: example-model
    routable: true
  tuned:
    type: openai-compat
    endpoint: http://127.0.0.1:18083
    model: example-model
routing:
  default: main
  pure_inference_surface_providers:
    review-shadow: moved
`, `providers:
  main: {timeout: 30}
  moved: {timeout: 5}
  tuned: {timeout: 99, routable: false}
`, "")
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	if pc := pcfg.Providers["main"]; pc.Timeout != 30 || pc.Model != "acme/routable-7b" || !pc.IsRoutable() {
		t.Errorf("main = %+v; want kept with the overlay applied", pc)
	}
	for _, n := range []string{"moved", "moved-true"} {
		if _, ok := pcfg.Providers[n]; ok || pcfg.droppedReason("providers.yaml", n) == "" {
			t.Errorf("%s kept; want dropped from providers.yaml", n)
		}
	}
	if pcfg.droppedReason("providers.local.yaml", "moved") == "" {
		t.Error("the overlay entry for a dropped base entry was not reported")
	}
	if pc, ok := pcfg.Providers["tuned"]; !ok || pc.Timeout == 99 || !pc.IsRoutable() {
		t.Errorf("tuned = %+v, %v; want the base entry as it is (overlay entry not merged)", pc, ok)
	}
	if pcfg.droppedReason("providers.local.yaml", "tuned") == "" {
		t.Error("the overlay entry carrying routable was not reported")
	}
	if len(pcfg.Routing.PureInferenceSurfaceProviders) != 0 {
		t.Errorf("mapping read from providers.yaml: %v", pcfg.Routing.PureInferenceSurfaceProviders)
	}
	for _, ep := range []string{"http://127.0.0.1:18081", "http://127.0.0.1:18083"} {
		if !claimedByHidden(pcfg, ep) {
			t.Errorf("%s not claimed", ep)
		}
	}
	var g DoctorGroup
	doctorProviderEndpoints(&g, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
	labels := map[string]bool{}
	for _, c := range g.Checks {
		labels[c.Name] = true
	}
	for _, want := range []string{"providers.yaml entry: moved", "providers.local.yaml entry: tuned", "providers.local.yaml entry: moved"} {
		if !labels[want] {
			t.Errorf("doctor has no %q line; checks: %v", want, labels)
		}
	}
	if labels["providers.yaml entry: tuned"] || labels["providers.yaml entry: main"] {
		t.Error("doctor labels an overlay drop as providers.yaml")
	}
}

// Brief rule 2: a providers.hidden.yaml that does not load gives no hidden
// provider and no mapping, and turns local auto-discovery off. Configured
// providers, general routing and the harness legacy probe keep working,
// and doctor says so.
func TestHiddenProvider_BrokenHiddenFileKeepsRoutingAndHarness(t *testing.T) {
	probe, probeHits := countingServer(t)
	pointProbesAt(t, probe.URL)
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	providers := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\nrouting:\n  default: main\n"
	for name, hidden := range map[string]string{
		"syntax error": "providers:\n  shadow-local: {type: openai-compat, routable: false\n",
		"type error":   "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    timeout: \"soon\"\n    routable: false\n",
		"unknown key":  "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    routabel: false\n" + mappingYAML,
	} {
		cfg := loadWorkspaceFiles(t, providers, "", hidden)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pcfg.hiddenBroken == "" || len(pcfg.Routing.PureInferenceSurfaceProviders) != 0 {
			t.Errorf("%s: broken=%q mapping=%v; want broken, no mapping", name, pcfg.hiddenBroken, pcfg.Routing.PureInferenceSurfaceProviders)
		}
		for n, pc := range pcfg.Providers {
			if !pc.IsRoutable() {
				t.Errorf("%s: hidden provider %q loaded from a broken file", name, n)
			}
		}
		before := probeHits.Load()
		r, err := BuildRouter(cfg)
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", name, err)
		}
		if _, ok := r.(*SimpleRouter).ProviderForName("lmstudio"); ok || probeHits.Load() != before {
			t.Errorf("%s: local auto-discovery ran (%d requests)", name, probeHits.Load()-before)
		}
		p, _, err := r.Route(context.Background(), &CompletionRequest{})
		if err != nil || p.Name() != "main" {
			t.Fatalf("%s: general route = %v, %v; want main", name, p, err)
		}
		if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil {
			t.Errorf("%s: main complete: %v", name, err)
		}
		var g legacyProbeGuard
		if _, err := g.detectLegacyTarget(context.Background(), cfg); err != nil {
			t.Errorf("%s: harness legacy probe = %v; want it working", name, err)
		}
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		saw := false
		for _, c := range dg.Checks {
			saw = saw || (c.Name == providersHiddenFileName && strings.Contains(c.Detail, "does not load"))
		}
		if !saw {
			t.Errorf("%s: doctor does not report the broken hidden file", name)
		}
	}
	if mainHits.Load() == 0 {
		t.Error("main never served")
	}
}

// With no providers.yaml, providers.hidden.yaml still loads (its mapping
// holds), and the no-config probe registers nothing on an address a hidden
// entry claims.
func TestHiddenProvider_HiddenFileWithoutProvidersYAML(t *testing.T) {
	probe, probeHits := countingServer(t)
	pointProbesAt(t, probe.URL)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	cfg := loadWorkspaceFiles(t, "", "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL)+
		hiddenEntryYAML("shadow-probe", "openai-compat", probe.URL)+mappingYAML)
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	if names := registeredNames(r); len(names) != 0 && !(len(names) == 1 && names[0] == "no-local-model") {
		t.Errorf("registered %v; want nothing on the claimed probe address", names)
	}
	if probeHits.Load() != 0 {
		t.Errorf("the claimed probe address got %d requests", probeHits.Load())
	}
	p, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true})
	if err != nil || p.Name() != "shadow-local" {
		t.Fatalf("review-shadow = %v, %v; want shadow-local", p, err)
	}
	if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil || shadowHits.Load() != 1 {
		t.Errorf("shadow complete: %v (hits %d)", err, shadowHits.Load())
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

// Attack B1 / blind B3 (round 1): a hung hidden endpoint does not delay
// BuildRouter's synchronous warm-up or a routing tick: probeAll never
// probes it.
func TestHiddenProvider_HungEndpointKeptOffRoutingProbes(t *testing.T) {
	t.Parallel()
	mainSrv, _ := fakeModelServer(t, "main-model", false)
	hung := hungListener(t)
	cfg := loadWorkspaceFiles(t, `providers:
  main:
    type: openai-compat
    endpoint: `+mainSrv.URL+`
    model: main-model
routing:
  default: main
`, "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", hung)+mappingYAML)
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
	if _, ok := sr.hidden["shadow-local"]; !ok {
		t.Fatal("hidden provider not registered; the case is not exercised")
	}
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

// Blind B3 (round 1): a request served by the hidden provider is not in
// Stats: not in RequestsByProvider, TotalRequests or the sovereignty ratio.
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

// The target is configured and registered but its server is down, so the
// mapped surface gets 503 and nothing else is tried.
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

// Blind round 2 C1: the on-device check in the mapped lookup. The target
// is registered, available and would answer, but is not on-device (a
// remote endpoint, or an agentic CLI): 503, and it is never called. A
// loopback model server in the same place is served (control).
func TestHiddenProvider_MappedLookupOnDeviceCheck(t *testing.T) {
	t.Parallel()
	mk := func(endpoint string, cli bool) *StubProvider {
		p := NewStubProvider("shadow-local", "answer")
		p.endpoint = endpoint
		p.available = true
		p.capabilities.IsLocal = true
		p.capabilities.AgenticHarness = cli
		return p
	}
	for _, c := range []struct {
		name  string
		p     *StubProvider
		serve bool
	}{
		{"loopback model server", mk("http://127.0.0.1:18081", false), true},
		{"remote endpoint", mk("http://192.0.2.1:18081", false), false},
		{"agentic cli", mk("http://127.0.0.1:18081", true), false},
	} {
		r := NewSimpleRouter(RoutingConfig{PureInferenceSurfaceProviders: map[string]string{"review-shadow": "shadow-local"}})
		r.RegisterHiddenProvider(c.p)
		p, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true})
		if c.serve {
			if err != nil || p == nil || p.Name() != "shadow-local" {
				t.Errorf("%s: %v, %v; want served (control)", c.name, p, err)
			}
			continue
		}
		if !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: Route = %v, %v; want ErrPureInferenceNoLocalProvider", c.name, p, err)
		}
	}
}

// isOwnInterfaceIP: an address on one of this machine's interfaces counts
// as this machine, so a routable provider written with it shares a server
// with a loopback hidden entry on the same port.
func TestHiddenProvider_IsOwnInterfaceIP(t *testing.T) {
	saved := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}, &net.IPNet{IP: net.ParseIP("192.0.2.77"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	t.Cleanup(func() { interfaceAddrs = saved })
	if !isOwnInterfaceIP(net.ParseIP("192.0.2.77")) || isOwnInterfaceIP(net.ParseIP("192.0.2.78")) {
		t.Fatal("isOwnInterfaceIP does not read the interface list")
	}
	if !mayShareServer("http://192.0.2.77:18080", "http://127.0.0.1:18080") {
		t.Error("an own-interface address and loopback on one port do not compare as one server")
	}
	if mayShareServer("http://192.0.2.78:18080", "http://127.0.0.1:18080") {
		t.Error("another machine's address compares as this machine")
	}
	cfg := loadWorkspaceFiles(t, "providers:\n  main:\n    type: openai-compat\n    endpoint: http://192.0.2.77:18080\n    model: main-model\nrouting:\n  default: main\n", "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18080")+mappingYAML)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
		t.Error("hidden entry kept on the server a routable provider reaches by this machine's own address")
	}
}

// Blind round 2 B3: the autonomic cycle never probes a claimed legacy
// target. It gets exactly the result of a target where nothing answers
// (action "error", "local llm unavailable at …"), and the claim is read
// once, not on every cycle.
func TestHiddenProvider_AutonomicCycleClaimedTarget(t *testing.T) {
	srv, hits := countingServer(t)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	// The hidden entry sits on the legacy target, so load drops it and
	// claims the address.
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", srv.URL))
	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	s := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, s.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	cycle := func(c *LocalHarnessController) localHarnessCycleRecord {
		c.running.Store(true)
		w := make(chan localHarnessCycleOutcome, 1)
		c.runCycle(context.Background(), "test", 0, w)
		return (<-w).record
	}
	rec := cycle(ctrl)
	if rec.Action != "error" || !strings.HasPrefix(rec.Reason, "local llm unavailable at ") || !strings.Contains(rec.Reason, errHiddenClaimed.Error()) {
		t.Errorf("cycle = %q %q; want the unreachable-target result", rec.Action, rec.Reason)
	}
	// The claim is cached: removing the file changes nothing for this
	// controller.
	if err := os.Remove(filepath.Join(root, ".cog", "config", providersHiddenFileName)); err != nil {
		t.Fatal(err)
	}
	if rec := cycle(ctrl); rec.Action != "error" || !strings.Contains(rec.Reason, errHiddenClaimed.Error()) {
		t.Errorf("second cycle = %q %q; want the cached claim", rec.Action, rec.Reason)
	}
	if hits.Load() != 0 {
		t.Errorf("the claimed target got %d requests", hits.Load())
	}

	// Control: a target where nothing answers gives the same action and
	// the same kind of reason.
	t.Setenv(localLLMEndpointEnv, closedLoopbackURL(t))
	ctl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, s.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	if rec := cycle(ctl); rec.Action != "error" || !strings.HasPrefix(rec.Reason, "local llm unavailable at ") {
		t.Errorf("control cycle = %q %q", rec.Action, rec.Reason)
	}
}

// Blind round 1 B3: resolveLocalProviderTimeout never takes a hidden
// provider's timeout.
func TestHiddenProvider_LocalTimeoutIgnoresHidden(t *testing.T) {
	t.Parallel()
	cfg := loadWorkspaceFiles(t, `providers:
  main:
    type: openai-compat
    endpoint: http://127.0.0.1:18080
    model: main-model
routing:
  default: main
`, "", `providers:
  shadow-local:
    type: openai-compat
    endpoint: http://127.0.0.1:18081
    model: example-model
    timeout: 777
    routable: false
`)
	if pcfg, _ := loadProvidersConfig(cfg); pcfg.Providers["shadow-local"].Timeout != 777 {
		t.Fatal("hidden entry not loaded; the case is not exercised")
	}
	if got := resolveLocalProviderTimeout(cfg); got != 0 {
		t.Errorf("resolveLocalProviderTimeout = %d; want 0 (the hidden provider's timeout is not used)", got)
	}
}

// Attack B4 (round 1): a hidden provider gets no model-state reconciler,
// even with options.model_state.manage: true.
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
		t.Error("a hidden provider registered a model-state reconciler")
	}
}

// Attack B4 (round 1) and doctor labels: doctor lists a hidden provider
// labelled hidden and never as a routing-health WARN or FAIL, lists a
// dropped hidden entry under providers.hidden.yaml, and says when the
// legacy probe and auto-discovery leave a claimed address alone.
func TestHiddenProvider_DoctorLabelsHidden(t *testing.T) {
	dead := closedLoopbackURL(t)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: "http://127.0.0.1:18089"}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })
	t.Setenv(localLLMEndpointEnv, "http://127.0.0.1:18089")
	cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", "providers:\n"+
		hiddenEntryYAML("shadow-local", "openai-compat", dead)+
		hiddenEntryYAML("shadow-bad", "openai-compat", "")+
		hiddenEntryYAML("shadow-probe", "openai-compat", "http://127.0.0.1:18089"))
	var g DoctorGroup
	doctorProviderEndpoints(&g, cfg.WorkspaceRoot, DoctorOptions{})
	var sawHidden, sawDropped, sawLegacy, sawDiscovery bool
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
		if c.Name == "providers.hidden.yaml entry: shadow-bad" && strings.Contains(c.Detail, "dropped") {
			sawDropped = true
		}
		if strings.HasPrefix(c.Name, "providers.yaml") && strings.Contains(c.Name, "shadow-bad") {
			t.Errorf("hidden drop labelled as providers.yaml: %q", c.Name)
		}
		sawLegacy = sawLegacy || c.Name == "harness legacy local probe"
		sawDiscovery = sawDiscovery || c.Name == "auto-discovery: lmstudio"
	}
	if !sawHidden || !sawDropped || !sawLegacy || !sawDiscovery {
		t.Errorf("hidden=%v dropped=%v legacy=%v discovery=%v; checks=%+v", sawHidden, sawDropped, sawLegacy, sawDiscovery, g.Checks)
	}
}

// Blind B3 (round 1): harness dispatch by model id never constructs a
// hidden provider whose name the static alias table resolves to (Path 1).
func TestHiddenProvider_HarnessModelRouteRefused(t *testing.T) {
	t.Setenv(localLLMEndpointEnv, closedLoopbackURL(t))
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), "providers: {}\nrouting: {}\n")
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("codex", "openai-compat", shadowSrv.URL))
	if pcfg, _ := loadProvidersConfig(cfg); pcfg.Providers["codex"].IsRoutable() {
		t.Fatal("codex not loaded as hidden; the case is not exercised")
	}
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

// Attack A4 (round 1) for harness dispatch: harness_provider naming a
// dropped entry (a hidden one, or one carrying a routable key in
// providers.yaml) falls through to the legacy path instead of failing every
// request with "not configured".
func TestHiddenProvider_HarnessProviderDroppedFallsThrough(t *testing.T) {
	t.Setenv(localLLMEndpointEnv, closedLoopbackURL(t))
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	for name, files := range map[string][2]string{
		"hidden entry":       {"providers: {}\nrouting: {}\n", "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL)},
		"routable key moved": {"providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: " + shadowSrv.URL + "\n    model: example-model\n    routable: false\nrouting: {}\n", ""},
	} {
		root := makeWorkspace(t)
		cfg := makeConfig(t, root)
		cfg.HarnessProvider = "shadow-local"
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), files[0])
		if files[1] != "" {
			writeHiddenFile(t, root, files[1])
		}
		proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
		srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
		ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
		if err != nil {
			t.Fatalf("%s: NewLocalHarnessController: %v", name, err)
		}
		_, dispErr := ctrl.DispatchToHarness(context.Background(), DispatchRequest{Task: "t", N: 1, TimeoutSeconds: 10})
		var ace *AgentControllerError
		if errors.As(dispErr, &ace) && strings.Contains(ace.Message, "harness_provider") {
			t.Fatalf("%s: dispatch failed on the dropped harness_provider: %v", name, dispErr)
		}
		if dispErr == nil || !strings.Contains(dispErr.Error(), "local llm") {
			t.Errorf("%s: dispatch err = %v; want the legacy path's local llm error", name, dispErr)
		}
	}
	if shadowHits.Load() != 0 {
		t.Fatal("hidden provider was called")
	}
}

// Brief rule 6 (attack B2/B3): a write, node-root or seat grant on a mapped
// surface routes generally, as without the mapping, and is logged at warn
// once per grant id. An inference-only grant, or a grant on a surface that
// is not mapped, is not logged.
func TestHiddenProvider_NonPureGrantOnMappedSurfaceWarnsOnce(t *testing.T) {
	t.Parallel()
	f := buildHiddenFixture(t, true, "shadow-local", "")
	write := &IdentityGrant{GrantID: "g-write", Surface: "review-shadow", Scope: []string{ScopeInference, ScopeWrite}}
	root := &IdentityGrant{GrantID: "g-root", Surface: "review-shadow", Scope: []string{nodeRootScope}}
	seat := &IdentityGrant{GrantID: "g-seat", Surface: "review-shadow", Scope: []string{ScopeInference}}
	pure := &IdentityGrant{GrantID: "g-pure", Surface: "review-shadow", Scope: []string{ScopeInference}}
	other := &IdentityGrant{GrantID: "g-other", Surface: "studio", Scope: []string{ScopeInference, ScopeWrite}}
	for i := 0; i < 2; i++ {
		for _, ctx := range []context.Context{
			contextWithGrant(context.Background(), write),
			contextWithGrant(context.Background(), root),
			contextWithSeatGrant(contextWithGrant(context.Background(), seat)),
			contextWithGrant(context.Background(), other),
		} {
			if p, _, err := f.router.Route(ctx, &CompletionRequest{}); err != nil || p.Name() != "main" {
				t.Errorf("general route = %v, %v; want main", p, err)
			}
		}
		if _, _, err := f.router.Route(contextWithGrant(context.Background(), pure), &CompletionRequest{PureInference: true}); err != nil {
			t.Errorf("pure route: %v", err)
		}
	}
	var got []string
	f.router.warnedGrants.Range(func(k, _ any) bool { got = append(got, k.(string)); return true })
	sort.Strings(got)
	if want := []string{"g-root", "g-seat", "g-write"}; !reflect.DeepEqual(got, want) {
		t.Errorf("warned grants = %v; want %v", got, want)
	}
}

// Harness dispatch Path 3 never probes a claimed legacy target: it fails
// exactly as with no local LLM there, and the server gets no request.
func TestHiddenProvider_HarnessPath3ClaimedTarget(t *testing.T) {
	srv, hits := countingServer(t)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), "providers: {}\nrouting: {}\n")
	writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", srv.URL))
	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	s := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, s.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	_, dispErr := ctrl.DispatchToHarness(context.Background(), DispatchRequest{Task: "t", N: 1, TimeoutSeconds: 10})
	if dispErr == nil || !strings.HasPrefix(dispErr.Error(), "local llm unavailable at ") || !strings.Contains(dispErr.Error(), errHiddenClaimed.Error()) {
		t.Errorf("dispatch err = %v; want the unreachable-target result", dispErr)
	}
	if hits.Load() != 0 {
		t.Errorf("the claimed target got %d requests", hits.Load())
	}
}

// An entry of providers.hidden.yaml refused for its routable value still
// claims its endpoint: auto-discovery registers nothing there.
func TestHiddenProvider_RejectedEntryStillClaims(t *testing.T) {
	srv, hits := countingServer(t)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })
	entry := strings.Replace(hiddenEntryYAML("shadow-local", "openai-compat", srv.URL), "routable: false", `routable: "false"`, 1)
	cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", "providers:\n"+entry)
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	if _, ok := r.(*SimpleRouter).ProviderForName("lmstudio"); ok || hits.Load() != 0 {
		t.Errorf("auto-discovery registered lmstudio on a rejected entry's server (%d requests)", hits.Load())
	}
}
