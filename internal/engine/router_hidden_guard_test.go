// router_hidden_guard_test.go — each guard that keeps an entry of
// providers.hidden.yaml out of general routing, out of operations health
// and off the boot path has a test here that fails when the guard is
// removed; each reviewed bypass is reproduced and must fail closed; a
// config with no hidden entry, broken files included, behaves as before;
// and nothing a hidden entry or a broken hidden file does switches a general
// path (auto-discovery, the no-config probe, the harness legacy probe, the
// autonomic cycle) off.
package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
	"gopkg.in/yaml.v3"
)

// linearLimit is the time budget for loading or recovering body: ten times
// what it takes to parse every YAML document of body into yaml.Node (a
// linear pass), and at least a quarter second. A bounded load takes a few
// such passes; a walk that is quadratic in the input takes tens of them. A
// slow or busy machine stretches both alike, so the check holds on a loaded
// CI runner too. The parse is timed after a GC (so garbage left by an
// earlier case is not collected inside it) and the fastest of three is
// taken, so one slow parse cannot inflate the limit. It is a backstop: the
// recovery cases also check the work done in steps (yamlMergeBudget.steps),
// which no machine's speed changes. A body with a %TAG directive is never
// parsed here: yaml.v3 expands the prefix while it parses, so timing that
// parse is the cost the load refuses to pay; such a case takes a fixed limit.
func linearLimit(t *testing.T, body string) time.Duration {
	t.Helper()
	if hiddenTagDirectiveLine([]byte(body)) != 0 {
		t.Fatalf("linearLimit: the body has a %%TAG directive, which expands in the parse; give the case a fixed limit")
	}
	runtime.GC()
	parse := time.Duration(-1)
	for i := 0; i < 3; i++ {
		start := time.Now()
		dec := yaml.NewDecoder(strings.NewReader(body))
		for {
			var n yaml.Node
			if dec.Decode(&n) != nil {
				break
			}
		}
		if d := time.Since(start); parse < 0 || d < parse {
			parse = d
		}
	}
	if limit := 10 * parse; limit > 250*time.Millisecond {
		return limit
	}
	return 250 * time.Millisecond
}

// maxRecoverySteps is the most work recoverHiddenSurfacesWith may do with
// budget b once it returns: every step either spends a unit of the budget
// or is paired with one that does, apart from a few steps per call of
// yamlMergedPairs (one per frame of a walk the budget stops, merges nest at
// most maxYAMLMergeDepth deep).
func maxRecoverySteps(b *yamlMergeBudget) int {
	return 2*(maxYAMLMergePairs+maxYAMLMergeNodes) + b.calls*(2*maxYAMLMergeDepth+8)
}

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

// isolateAgentConfig points every place the hidden-entry checks read
// agent-side config from at empty temporary directories (HOME, and with it
// ~/.hermes, ~/.codex, ~/.claude and ~/.pi; CODEX_HOME, CLAUDE_CONFIG_DIR,
// HERMES_HOME, STAGE_STATE, PI_HOME), and unsets COGOS_LLM_ENDPOINT, so a
// developer's own config cannot change which entries a test keeps or drops.
// It returns the temporary home. Tests that call it do not run in parallel.
func isolateAgentConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for k, sub := range map[string]string{
		"CODEX_HOME":        ".codex",
		"CLAUDE_CONFIG_DIR": ".claude",
		"HERMES_HOME":       ".hermes",
		"STAGE_STATE":       "stage-state",
		"PI_HOME":           ".pi",
	} {
		t.Setenv(k, filepath.Join(home, sub))
	}
	t.Setenv(localLLMEndpointEnv, "")
	// The scan's process cache is keyed by every file it reads, so another
	// test's HOME never matches; it is emptied anyway, so each test starts
	// from a fresh scan.
	agentScanCache.reset()
	t.Cleanup(agentScanCache.reset)
	return home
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

// A hidden entry with no endpoint resolves to COGOS_LLM_ENDPOINT (or :1234).
// It is dropped, and nothing else changes: auto-discovery registers its
// provider there and the harness legacy probe dials it, exactly as with no
// hidden file.
func TestHiddenProvider_EmptyEndpointDroppedDiscoveryAsMain(t *testing.T) {
	isolateAgentConfig(t)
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
	ctl, err := BuildRouter(loadWorkspaceFiles(t, mainOnly, "", ""))
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	want := registeredNames(ctl)

	cfg := loadWorkspaceFiles(t, mainOnly, "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "")+mappingYAML)
	if pcfg, _ := loadProvidersConfig(cfg); pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
		t.Fatal("the hidden entry with no endpoint was kept")
	}
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	sr := r.(*SimpleRouter)
	if got := registeredNames(r); !reflect.DeepEqual(got, want) {
		t.Errorf("registered %v; want %v (as with no hidden file)", got, want)
	}
	if _, ok := sr.ProviderForName("lmstudio"); !ok {
		t.Error("auto-discovery did not register lmstudio; a dropped hidden entry switched it off")
	}
	if _, _, err := sr.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("review-shadow: %v; want 503 (entry dropped)", err)
	}
	before := hits.Load()
	if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil {
		t.Errorf("harness legacy probe = %v; want it to run as on main", err)
	}
	if hits.Load() == before {
		t.Error("the harness legacy probe did not dial its target")
	}
}

// COGOS_LLM_ENDPOINT pointing at the hidden server drops only the hidden
// entry; the router still builds and general routing works.
func TestHiddenProvider_EnvEndpointDropsOnlyHidden(t *testing.T) {
	isolateAgentConfig(t)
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

// A zero-padded port dials the same server ("…:0P" is port P), so it never
// gets past the server comparison, in either direction. Dropping it switches
// nothing else off.
func TestHiddenProvider_ZeroPaddedPortScenarios(t *testing.T) {
	isolateAgentConfig(t)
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
	// on 0P: dropped, and discovery and the legacy probe run as on main.
	srv, hits := countingServer(t)
	pointProbesAt(t, srv.URL)
	cfg := loadWorkspaceFiles(t, "providers: {}\n", "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", zeroPadded(srv.URL))+mappingYAML)
	r, err := BuildRouter(cfg)
	if err != nil {
		t.Fatalf("scenario 2: BuildRouter: %v", err)
	}
	if _, ok := r.(*SimpleRouter).ProviderForName("lmstudio"); !ok {
		t.Error("scenario 2: lmstudio not auto-discovered; the dropped entry switched discovery off")
	}
	if pcfg, _ := loadProvidersConfig(cfg); pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
		t.Error("scenario 2: the hidden entry was kept")
	}
	if _, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("scenario 2: review-shadow = %v; want 503", err)
	}
	before := hits.Load()
	if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil || hits.Load() == before {
		t.Errorf("scenario 2: legacy probe = %v (%d requests); want it to run as on main", err, hits.Load()-before)
	}
}

// A providers.yaml that does not parse is handled exactly as main handles it
// (fall back to probing local backends), whether or not a comment or a model
// name contains "routable".
func TestHiddenProvider_BrokenProvidersYAMLBehavesAsMain(t *testing.T) {
	isolateAgentConfig(t)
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
	}
}

// providers.local.yaml loads exactly as main loads it. A broken overlay is
// ignored whatever its comments say, and an overlay that parses never loses
// an entry without a routable key.
func TestHiddenProvider_OverlayBehavesAsMain(t *testing.T) {
	isolateAgentConfig(t)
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

	// The overlay parses (routable is not a field of providers.local.yaml, so
	// routable: "false" is no type error). Only the entry carrying the key is
	// left out; main's tuning applies.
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

// An entry outside providers.hidden.yaml whose routable key (a real YAML key,
// not a comment or a model name) has any value but the YAML boolean true is
// dropped with a pointer to the hidden file; routable: true is ignored and
// the entry loads as on main; a pure_inference_surface_providers key there is
// ignored. In the overlay only the overlay entry goes; the base entry it
// would have changed stays as it is. No drop switches a general path off.
func TestHiddenProvider_RoutableKeyOutsideHiddenFileDropsEntry(t *testing.T) {
	isolateAgentConfig(t)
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
  moved-quoted:
    type: openai-compat
    endpoint: http://127.0.0.1:18084
    model: example-model
    routable: "true"
  tuned:
    type: openai-compat
    endpoint: http://127.0.0.1:18083
    model: example-model
routing:
  default: main
  pure_inference_surface_providers:
    review-shadow: moved
`, `providers:
  main: {timeout: 30, routable: true}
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
	for _, n := range []string{"moved", "moved-quoted"} {
		if _, ok := pcfg.Providers[n]; ok || !strings.Contains(pcfg.droppedReason("providers.yaml", n), providersHiddenFileName) {
			t.Errorf("%s kept, or dropped without a pointer to %s; want dropped from providers.yaml", n, providersHiddenFileName)
		}
	}
	if pc, ok := pcfg.Providers["moved-true"]; !ok || !pc.IsRoutable() || pcfg.droppedReason("providers.yaml", "moved-true") != "" {
		t.Errorf("moved-true = %+v, %v; want kept and routable (routable: true is ignored, as on main)", pc, ok)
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

// brokenHiddenVariants are providers.hidden.yaml states that do not load.
// reserved is true when the file still parses as YAML and review-shadow is
// recovered from it and held at 503 (also lists any other surface
// recovered); lost is true when the mapping could not be read in full.
var brokenHiddenVariants = []struct {
	name     string
	body     string // file content; "" for the dir and symlink cases
	kind     string // "file", "dir" or "symlink"
	reserved bool
	lost     bool
	also     []string
}{
	{"syntax error", "providers:\n  shadow-local: {type: openai-compat, routable: false\n" + mappingYAML, "file", false, true, nil},
	{"type error", "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    timeout: \"soon\"\n    routable: false\n" + mappingYAML, "file", true, false, nil},
	{"unknown key", brokenTypo + mappingYAML, "file", true, false, nil},
	{"second document", "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081") + mappingYAML + "---\nproviders: {}\n", "file", true, false, nil},
	{"merge key in the surface map", brokenTypo + "routing:\n  pure_inference_surface_providers:\n    <<: {review-shadow: shadow-local}\n", "file", true, false, nil},
	{"merge key into routing", brokenTypo + "routing:\n  <<: {pure_inference_surface_providers: {review-shadow: shadow-local}}\n", "file", true, false, nil},
	{"merge of an anchored list", "x-maps: &m {review-shadow: shadow-local}\n" + brokenTypo + "routing:\n  pure_inference_surface_providers:\n    <<: [*m]\n", "file", true, false, nil},
	{"merge key at the root", "x-base: &b {routing: {pure_inference_surface_providers: {review-shadow: shadow-local}}}\n<<: *b\n" + brokenTypo, "file", true, false, nil},
	{"duplicate routing key", brokenTypo + "routing:\n  pure_inference_surface_providers:\n    other-surface: shadow-local\nrouting:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n", "file", true, false, []string{"other-surface"}},
	{"duplicate surface map key", "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081") + "routing:\n  pure_inference_surface_providers:\n    a: shadow-local\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n", "file", true, false, []string{"a"}},
	{"merge of a scalar", brokenTypo + "routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n    <<: 5\n", "file", true, true, nil},
	{"surface map not a mapping", brokenTypo + "routing:\n  pure_inference_surface_providers: [review-shadow]\n", "file", false, true, nil},
	{"self-merging surface map", selfMergeYAML, "file", true, true, nil},
	{"merge fan-out", fanOutMergeYAML(10, 6), "file", true, false, nil},
	{"aliased list merged many times", aliasedListMergesYAML(10000, 60000), "file", true, true, nil},
	{"nested merges of an aliased list", nestedListMergesYAML(9000, 75000), "file", true, true, nil},
	{"repeated keys", repeatedKeysYAML(5000), "file", true, false, []string{"x"}},
	{"oversized", "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081") + mappingYAML + strings.Repeat("# padding\n", maxHiddenFileBytes/10+1), "file", false, true, nil},
	{"directory", "", "dir", false, true, nil},
	{"dangling symlink", "", "symlink", false, true, nil},
}

// brokenTypo is a hidden entry with an unknown key, so the file fails the
// strict decode and only the node-tree recovery reads its mapping.
const brokenTypo = "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    timout: 30\n    routable: false\n"

// selfMergeYAML is a hidden file whose surface map merges itself four times:
// the strict decode fails, and a walk that re-expanded the map at every
// merge would cost 4^depth.
const selfMergeYAML = "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    routable: false\n" +
	"routing:\n  pure_inference_surface_providers: &m\n    review-shadow: shadow-local\n    <<: [*m, *m, *m, *m]\n"

// fanOutMergeYAML is a broken hidden file (brokenTypo, and unknown top-level
// keys) whose surface map merges a chain of levels anchors, each merging
// the one before width times: no cycle, but a walk that re-expanded each
// merge would cost width^(levels-1).
func fanOutMergeYAML(levels, width int) string {
	var b strings.Builder
	b.WriteString("x0: &a0 {review-shadow: shadow-local}\n")
	for i := 1; i < levels; i++ {
		refs := make([]string, width)
		for j := range refs {
			refs[j] = fmt.Sprintf("*a%d", i-1)
		}
		fmt.Fprintf(&b, "x%d: &a%d {<<: [%s]}\n", i, i, strings.Join(refs, ", "))
	}
	b.WriteString(brokenTypo)
	fmt.Fprintf(&b, "routing:\n  pure_inference_surface_providers:\n    <<: *a%d\n", levels-1)
	return b.String()
}

// aliasedListMergesYAML is a broken hidden file (brokenTypo, and an unknown
// top-level key) whose surface map merges an anchored list of length
// scalars k times (<<: *S, written k times): a walk that spent nothing on a
// merged value that is not a mapping would cost k*length.
func aliasedListMergesYAML(k, length int) string {
	return "s: &S [" + strings.Repeat("0,", length-1) + "0]\n" + brokenTypo +
		"routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n" + strings.Repeat("    <<: *S\n", k)
}

// nestedListMergesYAML is a broken hidden file whose surface map merges a
// list of n mappings, each merging the same anchored list of length
// scalars (<<: [{<<: *S}, ...]): a walk that spent nothing on a merged list
// item that is not a mapping would cost n*length.
func nestedListMergesYAML(n, length int) string {
	return "s: &S [" + strings.Repeat("0,", length-1) + "0]\n" + brokenTypo +
		"routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-local\n    <<: [" +
		strings.TrimSuffix(strings.Repeat("{<<: *S}, ", n), ", ") + "]\n"
}

// repeatedKeysYAML is a hidden file, valid but for the key x written n
// times in its surface map (yaml.v3's duplicate check is pairwise: n*n/2
// comparisons and an error string for each pair).
func repeatedKeysYAML(n int) string {
	return "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081") + mappingYAML + strings.Repeat("    x: y\n", n)
}

// Merge-key recovery is bounded in total work: a self-merging map is a
// cycle (lost, its surface held), a fan-out of repeated merges is walked
// once per mapping (read in full), a long anchored list merged many times
// (directly or from many merged mappings) is charged per item, so it costs
// one budget and not merges*length, and past maxYAMLMergePairs pairs or
// maxYAMLMergeNodes merge targets the rest is lost. Each case returns within
// linearLimit, and the cases of the first table load through
// loadProvidersConfig as a broken file whose surface is held.
func TestHiddenProvider_MergeRecoveryBounded(t *testing.T) {
	isolateAgentConfig(t)
	timed := func(name, body string, f func()) {
		t.Helper()
		limit := linearLimit(t, body)
		start := time.Now()
		f()
		if d := time.Since(start); d > limit {
			t.Errorf("%s took %v; want within %v (linear in the input)", name, d, limit)
		}
	}
	// stepped checks the work of one recovery of body in steps, which no
	// machine's speed changes: it stays within maxRecoverySteps of the
	// budget however the file aliases or merges.
	stepped := func(name, body string) {
		t.Helper()
		b := newYAMLMergeBudget()
		_, _ = recoverHiddenSurfacesWith([]byte(body), b)
		if limit := maxRecoverySteps(b); b.steps > limit {
			t.Errorf("%s: the recovery took %d steps (%d calls); want at most %d (bounded by the budget)", name, b.steps, b.calls, limit)
		}
	}
	for _, c := range []struct {
		name string
		body string
		lost bool
	}{
		{"self-merge", selfMergeYAML, true},
		{"fan-out 10 levels x 6", fanOutMergeYAML(10, 6), false},
		{"k merges of an aliased list", aliasedListMergesYAML(10000, 60000), true},
		{"nested merges of an aliased list", nestedListMergesYAML(9000, 75000), true},
	} {
		if len(c.body) >= maxHiddenFileBytes {
			t.Fatalf("%s: %d bytes, past maxHiddenFileBytes; the case must reach the recovery", c.name, len(c.body))
		}
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", "")
		writeHiddenFile(t, cfg.WorkspaceRoot, c.body)
		var pcfg ProvidersConfig
		var err error
		timed(c.name, c.body, func() { pcfg, err = loadProvidersConfig(cfg) })
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if pcfg.hiddenBroken == "" {
			t.Errorf("%s: the file loaded; want it reported broken", c.name)
		}
		if got := pcfg.Routing.PureInferenceSurfaceProviders; !reflect.DeepEqual(got, map[string]string{"review-shadow": ""}) || pcfg.hiddenMappingLost != c.lost {
			t.Errorf("%s: mapping %v (lost %v); want review-shadow held (lost %v)", c.name, got, pcfg.hiddenMappingLost, c.lost)
		}
		stepped(c.name, c.body)
	}
	surfaceMap := func(lines []string) string {
		return "routing:\n  pure_inference_surface_providers:\n" + strings.Join(lines, "")
	}
	pairsYAML := func(n int) string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf("    s%d: shadow-local\n", i)
		}
		return surfaceMap(lines)
	}
	nodesYAML := func(n int) string {
		return surfaceMap([]string{"    review-shadow: shadow-local\n    <<: [" + strings.TrimSuffix(strings.Repeat("{}, ", n), ", ") + "]\n"})
	}
	for _, c := range []struct {
		name string
		body string
		lost bool
	}{
		{"pairs under the cap", pairsYAML(maxYAMLMergePairs - 100), false},
		{"pairs past the cap", pairsYAML(maxYAMLMergePairs + 100), true},
		{"merged mappings under the cap", nodesYAML(maxYAMLMergeNodes - 100), false},
		{"merged mappings past the cap", nodesYAML(maxYAMLMergeNodes + 100), true},
		{"self-merge", selfMergeYAML, true},
		{"fan-out 10 levels x 6", fanOutMergeYAML(10, 6), false},
		{"k merges of an aliased list", aliasedListMergesYAML(30000, 30000), true},
		{"nested merges of an aliased list", nestedListMergesYAML(9000, 100000), true},
		// Each routing key walks the aliased mapping again (one walk per
		// value): its empty merges are charged, and a walk the pair budget
		// stops at its first pair costs one step, not the mapping's size.
		{"many walks of empty merges", mappingYAML + "x: &X {<<: []" + strings.Repeat(", <<: []", 30000) + "}\n" + strings.Repeat("routing: *X\n", 9000), true},
		{"many walks of scalar merges", mappingYAML + "x: &X {<<: 0" + strings.Repeat(", <<: 0", 30000) + "}\n" + strings.Repeat("routing: *X\n", 9000), true},
		{"many walks past the pair budget", mappingYAML + "x: &X {k: 0" + strings.Repeat(", k: 0", 50000) + "}\n" + strings.Repeat("routing: *X\n", 5000), true},
	} {
		var surfaces []string
		var lost bool
		timed(c.name, c.body, func() { surfaces, lost = recoverHiddenSurfaces([]byte(c.body)) })
		if lost != c.lost || len(surfaces) == 0 {
			t.Errorf("%s: recovered %d surfaces (lost %v); want some (lost %v)", c.name, len(surfaces), lost, c.lost)
		}
		stepped(c.name, c.body)
	}
}

// writeBrokenHidden puts one brokenHiddenVariants state at root's
// providers.hidden.yaml.
func writeBrokenHidden(t *testing.T, root, kind, body string) {
	t.Helper()
	path := filepath.Join(root, ".cog", "config", providersHiddenFileName)
	switch kind {
	case "dir":
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	case "symlink":
		if err := os.Symlink(filepath.Join(root, "no-such-file.yaml"), path); err != nil {
			t.Fatal(err)
		}
	default:
		writeHiddenFile(t, root, body)
	}
}

// A providers.hidden.yaml that does not load gives no hidden provider, an
// error log and a doctor line, and nothing else: auto-discovery, the
// no-config probe, the harness legacy probe and general routing behave
// exactly as with no hidden file. When the file still parses as YAML its
// mapped surfaces are held at 503; otherwise the mapping is lost, and doctor
// says so.
func TestHiddenProvider_BrokenHiddenFileBehavesAsMain(t *testing.T) {
	isolateAgentConfig(t)
	probe, probeHits := countingServer(t)
	pointProbesAt(t, probe.URL)
	mainSrv, mainHits := fakeModelServer(t, "main-model", false)
	providers := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\nrouting:\n  default: main\n"
	ctl, err := BuildRouter(loadWorkspaceFiles(t, providers, "", ""))
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	want := registeredNames(ctl)
	if !reflect.DeepEqual(want, []string{"lmstudio", "main"}) {
		t.Fatalf("control registered %v; want lmstudio discovered beside main", want)
	}
	for _, v := range brokenHiddenVariants {
		cfg := loadWorkspaceFiles(t, providers, "", "")
		writeBrokenHidden(t, cfg.WorkspaceRoot, v.kind, v.body)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", v.name, err)
		}
		if pcfg.hiddenBroken == "" {
			t.Errorf("%s: the file loaded; want it reported broken", v.name)
		}
		for n, pc := range pcfg.Providers {
			if !pc.IsRoutable() {
				t.Errorf("%s: hidden provider %q loaded from a broken file", v.name, n)
			}
		}
		wantMap := map[string]string(nil)
		if v.reserved {
			wantMap = map[string]string{"review-shadow": ""}
			for _, s := range v.also {
				wantMap[s] = ""
			}
		}
		if got := pcfg.Routing.PureInferenceSurfaceProviders; !reflect.DeepEqual(got, wantMap) || pcfg.hiddenMappingLost != v.lost {
			t.Errorf("%s: mapping %v (lost %v); want %v (lost %v)", v.name, got, pcfg.hiddenMappingLost, wantMap, v.lost)
		}
		before := probeHits.Load()
		r, err := BuildRouter(cfg)
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", v.name, err)
		}
		if got := registeredNames(r); !reflect.DeepEqual(got, want) || probeHits.Load() == before {
			t.Errorf("%s: registered %v (%d discovery requests); want %v, discovered as on main", v.name, got, probeHits.Load()-before, want)
		}
		p, _, err := r.Route(context.Background(), &CompletionRequest{})
		if err != nil || p.Name() != "main" {
			t.Fatalf("%s: general route = %v, %v; want main", v.name, p, err)
		}
		if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil {
			t.Errorf("%s: main complete: %v", v.name, err)
		}
		before = probeHits.Load()
		if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil || probeHits.Load() == before {
			t.Errorf("%s: harness legacy probe = %v; want it to run as on main", v.name, err)
		}
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		saw := false
		for _, c := range dg.Checks {
			if c.Name != providersHiddenFileName || c.Status != StatusWarn || !strings.Contains(c.Detail, "does not load") {
				continue
			}
			saw = true
			if v.reserved && !strings.Contains(c.Detail, "answer 503") {
				t.Errorf("%s: doctor does not say the recovered surfaces answer 503: %s", v.name, c.Detail)
			}
			if v.lost != strings.Contains(c.Detail, "could not be read") {
				t.Errorf("%s: doctor says the mapping is lost = %v; want %v: %s", v.name, !v.lost, v.lost, c.Detail)
			}
		}
		if !saw {
			t.Errorf("%s: doctor does not report the broken hidden file", v.name)
		}
	}
	if mainHits.Load() == 0 {
		t.Error("main never served")
	}
}

// With no providers.yaml, a broken providers.hidden.yaml leaves the no-config
// probe and auto-discovery as on main, so the node keeps its local inference.
func TestHiddenProvider_BrokenHiddenFileNoProvidersYAML(t *testing.T) {
	isolateAgentConfig(t)
	probe, _ := countingServer(t)
	pointProbesAt(t, probe.URL)
	ctl, err := BuildRouter(loadWorkspaceFiles(t, "", "", ""))
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	want := registeredNames(ctl)
	if len(want) == 0 || want[0] != "lmstudio" {
		t.Fatalf("control registered %v; want the probed lmstudio", want)
	}
	ctlP, _, ctlErr := ctl.Route(context.Background(), &CompletionRequest{})
	for _, v := range brokenHiddenVariants {
		cfg := loadWorkspaceFiles(t, "", "", "")
		writeBrokenHidden(t, cfg.WorkspaceRoot, v.kind, v.body)
		r, err := BuildRouter(cfg)
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", v.name, err)
		}
		if got := registeredNames(r); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: registered %v; want %v (as with no hidden file)", v.name, got, want)
		}
		p, _, err := r.Route(context.Background(), &CompletionRequest{})
		if (err == nil) != (ctlErr == nil) || (err == nil && p.Name() != ctlP.Name()) {
			t.Errorf("%s: general route = %v, %v; want %v, %v (as with no hidden file)", v.name, p, err, ctlP, ctlErr)
		}
	}
}

// A broken providers.hidden.yaml that still parses as YAML keeps its mapped
// surface reserved, so an inference-only request there gets 503 instead of
// the general local model. A syntax error loses the mapping, and the surface
// routes as an unmapped one (documented).
func TestHiddenProvider_BrokenHiddenFileHoldsSurfaceAt503(t *testing.T) {
	isolateAgentConfig(t)
	mainSrv, _ := fakeModelServer(t, "main-model", false)
	providers := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\nrouting:\n  default: main\n  default_local: main\n"
	route := func(cfg *Config) (Provider, error) {
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("BuildRouter: %v", err)
		}
		p, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true})
		return p, err
	}
	// Control: with no hidden file the surface is unmapped and main serves it,
	// so a 503 below is the hold, not a missing provider.
	if p, err := route(loadWorkspaceFiles(t, providers, "", "")); err != nil || p.Name() != "main" {
		t.Fatalf("control: %v, %v; want main", p, err)
	}
	for _, v := range brokenHiddenVariants {
		cfg := loadWorkspaceFiles(t, providers, "", "")
		writeBrokenHidden(t, cfg.WorkspaceRoot, v.kind, v.body)
		p, err := route(cfg)
		if v.reserved {
			if !errors.Is(err, ErrPureInferenceNoLocalProvider) {
				t.Errorf("%s: review-shadow = %v, %v; want 503 (surface held)", v.name, p, err)
			}
			continue
		}
		if err != nil || p.Name() != "main" {
			t.Errorf("%s: review-shadow = %v, %v; want the unmapped route (mapping lost)", v.name, p, err)
		}
	}
}

// With no providers.yaml, providers.hidden.yaml still loads (its mapping
// holds), and the no-config probe runs exactly as main: a hidden entry on
// the probe address is dropped, and the probed backend is registered there.
func TestHiddenProvider_HiddenFileWithoutProvidersYAML(t *testing.T) {
	isolateAgentConfig(t)
	probe, probeHits := countingServer(t)
	pointProbesAt(t, probe.URL)
	shadowSrv, shadowHits := fakeModelServer(t, "example-model", false)
	ctl, err := BuildRouter(loadWorkspaceFiles(t, "", "", ""), WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	want := registeredNames(ctl)
	cfg := loadWorkspaceFiles(t, "", "", "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", shadowSrv.URL)+
		hiddenEntryYAML("shadow-probe", "openai-compat", probe.URL)+mappingYAML)
	before := probeHits.Load()
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	if names := registeredNames(r); !reflect.DeepEqual(names, want) || len(names) == 0 || names[0] != "lmstudio" {
		t.Errorf("registered %v; want %v (the probed backend, as on main)", names, want)
	}
	if probeHits.Load() == before {
		t.Error("the no-config probe did not run")
	}
	if _, ok := r.(*SimpleRouter).hidden["shadow-probe"]; ok {
		t.Error("the hidden entry on the probe address was kept")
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

// A hung hidden endpoint does not delay BuildRouter's synchronous warm-up or
// a routing tick: probeAll never probes it.
func TestHiddenProvider_HungEndpointKeptOffRoutingProbes(t *testing.T) {
	isolateAgentConfig(t)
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

// A request served by the hidden provider is not in Stats: not in
// RequestsByProvider, TotalRequests or the sovereignty ratio.
func TestHiddenProvider_NotInStats(t *testing.T) {
	isolateAgentConfig(t)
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
	isolateAgentConfig(t)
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

// The on-device check in the mapped lookup. The target is registered,
// available and would answer, but is not on-device (a remote endpoint, or an
// agentic CLI): 503, and it is never called. A loopback model server in the
// same place is served (control).
func TestHiddenProvider_MappedLookupOnDeviceCheck(t *testing.T) {
	isolateAgentConfig(t)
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
	isolateAgentConfig(t)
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

// A hidden entry on the legacy target is dropped, and the autonomic cycle
// probes that target exactly as with no hidden file: same action, and the
// target is dialled.
func TestHiddenProvider_AutonomicCycleAsMain(t *testing.T) {
	isolateAgentConfig(t)
	srv, hits := countingServer(t)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	cycle := func(withHidden bool) (localHarnessCycleRecord, int64) {
		root := makeWorkspace(t)
		cfg := makeConfig(t, root)
		if withHidden {
			writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", srv.URL))
		}
		proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
		s := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
		c, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, s.mcpServer)
		if err != nil {
			t.Fatalf("NewLocalHarnessController: %v", err)
		}
		before := hits.Load()
		c.running.Store(true)
		w := make(chan localHarnessCycleOutcome, 1)
		c.runCycle(context.Background(), "test", 0, w)
		return (<-w).record, hits.Load() - before
	}
	ctl, ctlHits := cycle(false)
	rec, n := cycle(true)
	if rec.Action != ctl.Action || n == 0 || ctlHits == 0 {
		t.Errorf("cycle with a dropped hidden entry on the target = %q %q (%d requests); want %q as with no hidden file (%d requests)",
			rec.Action, rec.Reason, n, ctl.Action, ctlHits)
	}
	if strings.Contains(rec.Reason, "not probed") {
		t.Errorf("cycle reason %q: the legacy target was left alone", rec.Reason)
	}
}

// resolveLocalProviderTimeout never takes a hidden provider's timeout.
func TestHiddenProvider_LocalTimeoutIgnoresHidden(t *testing.T) {
	isolateAgentConfig(t)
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

// A hidden provider gets no model-state reconciler, even with
// options.model_state.manage: true.
func TestHiddenProvider_NoModelStateReconciler(t *testing.T) {
	isolateAgentConfig(t)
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

// Doctor labels: doctor lists a hidden provider labelled hidden and never as
// a routing-health WARN or FAIL, and lists a dropped hidden entry under
// providers.hidden.yaml. An entry dropped for a server something else dials
// says that server may be reached by general routing and to give the hidden
// model its own port. Nothing reports a general path left alone: none is.
func TestHiddenProvider_DoctorLabelsHidden(t *testing.T) {
	isolateAgentConfig(t)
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
	var sawHidden, sawDropped, sawProbe bool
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
		if c.Name == "providers.hidden.yaml entry: shadow-probe" && strings.Contains(c.Detail, "may be reached by general routing") && strings.Contains(c.Detail, "its own port") {
			sawProbe = true
		}
		if c.Name == "harness legacy local probe" || strings.HasPrefix(c.Name, "auto-discovery:") {
			t.Errorf("doctor reports a general path left alone: %q %s", c.Name, c.Detail)
		}
	}
	if !sawHidden || !sawDropped || !sawProbe {
		t.Errorf("hidden=%v dropped=%v probe=%v; checks=%+v", sawHidden, sawDropped, sawProbe, g.Checks)
	}
}

// Harness dispatch by model id never constructs a hidden provider whose name
// the static alias table resolves to (Path 1).
func TestHiddenProvider_HarnessModelRouteRefused(t *testing.T) {
	isolateAgentConfig(t)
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
	isolateAgentConfig(t)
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

// For harness dispatch, harness_provider naming a dropped entry (a hidden
// one, or one carrying a routable key in providers.yaml) falls through to the
// legacy path instead of failing every request with "not configured".
func TestHiddenProvider_HarnessProviderDroppedFallsThrough(t *testing.T) {
	isolateAgentConfig(t)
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

// A write, node-root or seat grant on a mapped surface routes generally, as
// without the mapping, and is logged at warn once per grant id. An
// inference-only grant, or a grant on a surface that is not mapped, is not
// logged.
func TestHiddenProvider_NonPureGrantOnMappedSurfaceWarnsOnce(t *testing.T) {
	isolateAgentConfig(t)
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
	got := f.router.warnedGrants.ids()
	sort.Strings(got)
	if want := []string{"g-root", "g-seat", "g-write"}; !reflect.DeepEqual(got, want) {
		t.Errorf("warned grants = %v; want %v", got, want)
	}
}

// Harness dispatch Path 3 probes its target exactly as with no hidden file,
// even when a (dropped) hidden entry names it.
func TestHiddenProvider_HarnessPath3AsMain(t *testing.T) {
	isolateAgentConfig(t)
	srv, hits := countingServer(t)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	dispatch := func(withHidden bool) (int64, error) {
		root := makeWorkspace(t)
		cfg := makeConfig(t, root)
		writeTestFile(t, filepath.Join(root, ".cog", "config", "providers.yaml"), "providers: {}\nrouting: {}\n")
		if withHidden {
			writeHiddenFile(t, root, "providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", srv.URL))
		}
		proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
		s := NewServer(cfg, makeNucleus("Cog", "tester"), proc)
		ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, s.mcpServer)
		if err != nil {
			t.Fatalf("NewLocalHarnessController: %v", err)
		}
		before := hits.Load()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, dispErr := ctrl.DispatchToHarness(ctx, DispatchRequest{Task: "t", N: 1, TimeoutSeconds: 3})
		return hits.Load() - before, dispErr
	}
	ctlHits, ctlErr := dispatch(false)
	n, err := dispatch(true)
	if n == 0 || ctlHits == 0 {
		t.Errorf("Path 3 dialled its target %d times (control %d); want it probed as on main", n, ctlHits)
	}
	if (err == nil) != (ctlErr == nil) || (err != nil && strings.Contains(err.Error(), "not probed")) {
		t.Errorf("dispatch err = %v; want as with no hidden file (%v)", err, ctlErr)
	}
}

// An entry of providers.hidden.yaml refused for its routable value, or for an
// endpoint off loopback (a named remote host on a probe port), switches
// nothing off: auto-discovery registers its provider and the harness legacy
// probe dials its target, as with no hidden file.
func TestHiddenProvider_RejectedEntrySwitchesNothingOff(t *testing.T) {
	isolateAgentConfig(t)
	srv, hits := countingServer(t)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })
	t.Setenv(localLLMEndpointEnv, srv.URL)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	for name, entry := range map[string]string{
		"routable not plainly false": strings.Replace(hiddenEntryYAML("shadow-local", "openai-compat", srv.URL), "routable: false", `routable: "false"`, 1),
		"named remote host":          hiddenEntryYAML("shadow-local", "openai-compat", "http://remote-host.example:"+port),
	} {
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", "providers:\n"+entry)
		if pcfg, _ := loadProvidersConfig(cfg); pcfg.droppedReason(providersHiddenFileName, "shadow-local") == "" {
			t.Fatalf("%s: entry kept; the case is not exercised", name)
		}
		r, err := BuildRouter(cfg)
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", name, err)
		}
		if _, ok := r.(*SimpleRouter).ProviderForName("lmstudio"); !ok {
			t.Errorf("%s: auto-discovery did not register lmstudio", name)
		}
		before := hits.Load()
		if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil || hits.Load() == before {
			t.Errorf("%s: legacy probe = %v; want it to run as on main", name, err)
		}
	}
}

// A configured routable provider owns the legacy target; a hidden entry on
// the same server is dropped, the provider serves, and the legacy probe still
// dials.
func TestHiddenProvider_HiddenOnConfiguredServerDropsOnlyHidden(t *testing.T) {
	isolateAgentConfig(t)
	srv, hits := fakeModelServer(t, "main-model", false)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	cfg := loadWorkspaceFiles(t, "providers:\n  lms:\n    type: openai-compat\n    endpoint: "+srv.URL+"\n    model: main-model\nrouting:\n  default: lms\n", "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", srv.URL)+mappingYAML)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if why := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(why, "may be reached by general routing") || !strings.Contains(why, "own port") {
		t.Errorf("drop reason %q; want it to say the server may be reached by general routing and to use its own port", why)
	}
	r, err := BuildRouter(cfg, WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("BuildRouter: %v", err)
	}
	p, _, err := r.Route(context.Background(), &CompletionRequest{})
	if err != nil || p.Name() != "lms" {
		t.Fatalf("general route = %v, %v; want lms", p, err)
	}
	if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil || hits.Load() != 1 {
		t.Errorf("lms complete: %v (hits %d)", err, hits.Load())
	}
	if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil {
		t.Errorf("legacy probe = %v; want it to find the configured server", err)
	}
	if _, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true}); !errors.Is(err, ErrPureInferenceNoLocalProvider) {
		t.Errorf("review-shadow = %v; want 503", err)
	}
}

// With no hidden file, routable: true in providers.yaml is ignored and the
// entry serves exactly as on main. routable: false drops the entry, and
// nothing else changes: discovery and the legacy probe at its address run as
// with no routable key.
func TestHiddenProvider_RoutableKeyNoHiddenFile(t *testing.T) {
	isolateAgentConfig(t)
	srv, hits := fakeModelServer(t, "main-model", false)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	saved := openaiCompatWellKnownEndpoints
	openaiCompatWellKnownEndpoints = []openaiCompatProbeEndpoint{{name: "lmstudio", endpoint: srv.URL}}
	t.Cleanup(func() { openaiCompatWellKnownEndpoints = saved })
	entry := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + srv.URL + "\n    model: main-model\n%s" + "routing:\n  default: main\n"
	build := func(routable string) (*SimpleRouter, ProvidersConfig) {
		cfg := loadWorkspaceFiles(t, strings.Replace(entry, "%s", routable, 1), "", "")
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%q: %v", routable, err)
		}
		r, err := BuildRouter(cfg)
		if err != nil {
			t.Fatalf("%q: BuildRouter: %v", routable, err)
		}
		return r.(*SimpleRouter), pcfg
	}
	ctl, _ := build("")
	want := registeredNames(ctl)

	r, pcfg := build("    routable: true\n")
	if got := registeredNames(r); !reflect.DeepEqual(got, want) || len(pcfg.dropped) != 0 {
		t.Errorf("routable: true: registered %v dropped %v; want %v and nothing dropped (as main)", got, pcfg.dropped, want)
	}
	p, _, err := r.Route(context.Background(), &CompletionRequest{})
	if err != nil || p.Name() != "main" {
		t.Fatalf("routable: true: route = %v, %v; want main", p, err)
	}
	if _, err := p.Complete(context.Background(), &CompletionRequest{Messages: []ProviderMessage{{Role: "user", Content: "hi"}}}); err != nil || hits.Load() != 1 {
		t.Errorf("routable: true: main complete: %v (hits %d)", err, hits.Load())
	}

	for _, v := range []string{"    routable: false\n", "    routable: \"true\"\n", "    routable: ~\n"} {
		r, pcfg := build(v)
		if _, ok := pcfg.Providers["main"]; ok || !strings.Contains(pcfg.droppedReason("providers.yaml", "main"), providersHiddenFileName) {
			t.Errorf("%q: main kept, or dropped without pointing at %s", v, providersHiddenFileName)
		}
		if _, ok := r.ProviderForName("lmstudio"); !ok {
			t.Errorf("%q: auto-discovery did not register lmstudio at the dropped entry's address", v)
		}
		if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil {
			t.Errorf("%q: legacy probe = %v; want it to run as on main", v, err)
		}
	}
}

// An overlay entry saying routable: false is dropped and the base entry
// serves; one saying routable: true merges as on main. Neither touches the
// legacy probe.
func TestHiddenProvider_OverlayRoutableKey(t *testing.T) {
	isolateAgentConfig(t)
	srv, _ := fakeModelServer(t, "main-model", false)
	t.Setenv(localLLMEndpointEnv, srv.URL)
	base := "providers:\n  lmstudio-local:\n    type: openai-compat\n    endpoint: " + srv.URL + "\n    model: main-model\nrouting:\n  default: lmstudio-local\n"
	for overlay, wantTimeout := range map[string]int{
		"providers:\n  lmstudio-local: {routable: false}\n":              0,
		"providers:\n  lmstudio-local: {timeout: 120, routable: true}\n": 120,
	} {
		cfg := loadWorkspaceFiles(t, base, overlay, "")
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if pc, ok := pcfg.Providers["lmstudio-local"]; !ok || pc.Timeout != wantTimeout || !pc.IsRoutable() {
			t.Errorf("%q: lmstudio-local = %+v, %v; want routable, timeout %d", overlay, pc, ok, wantTimeout)
		}
		if dropped := pcfg.droppedReason("providers.local.yaml", "lmstudio-local") != ""; dropped != (wantTimeout == 0) {
			t.Errorf("%q: overlay dropped = %v", overlay, dropped)
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatal(err)
		}
		if p, _, err := r.Route(context.Background(), &CompletionRequest{}); err != nil || p.Name() != "lmstudio-local" {
			t.Errorf("%q: route = %v, %v", overlay, p, err)
		}
		if _, err := detectLocalLLMTarget(context.Background(), ""); err != nil {
			t.Errorf("%q: legacy probe = %v", overlay, err)
		}
	}
}

// The mapped lookup reads the hidden availability snapshot (hiddenAvail) in
// available(). A fresh snapshot that says down wins over a provider that
// would answer, and one that says up wins over a provider that would not.
func TestHiddenProvider_AvailableReadsHiddenSnapshot(t *testing.T) {
	isolateAgentConfig(t)
	for _, c := range []struct {
		name          string
		snap, provide bool
	}{
		{"snapshot down, provider up", false, true},
		{"snapshot up, provider down", true, false},
	} {
		p := NewStubProvider("shadow-local", "answer")
		p.endpoint = "http://127.0.0.1:18081"
		p.available = c.provide
		r := NewSimpleRouter(RoutingConfig{PureInferenceSurfaceProviders: map[string]string{"review-shadow": "shadow-local"}})
		r.RegisterHiddenProvider(p)
		r.hiddenAvail.Store(&availSnapshot{"shadow-local": {ready: c.snap, lastSeen: time.Now()}})
		_, _, err := r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true})
		if c.snap && err != nil {
			t.Errorf("%s: %v; want served (the snapshot says up)", c.name, err)
		}
		if !c.snap && !errors.Is(err, ErrPureInferenceNoLocalProvider) {
			t.Errorf("%s: %v; want 503 (the snapshot says down)", c.name, err)
		}
	}
}

// A hidden entry named like a providers.yaml entry that load dropped
// (routable: false there) is dropped too, by the name check, though nothing
// else would refuse it.
func TestHiddenProvider_NameOfDroppedEntryRefused(t *testing.T) {
	isolateAgentConfig(t)
	const providers = "providers:\n  main:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18080\n    model: main-model\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18082\n    model: example-model\n%s" + "routing:\n  default: main\n"
	hidden := "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081") + mappingYAML
	// Control: providers.yaml without the misplaced entry keeps the hidden one.
	ctl, err := loadProvidersConfig(loadWorkspaceFiles(t, "providers:\n  main:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18080\n    model: main-model\nrouting:\n  default: main\n", "", hidden))
	if err != nil {
		t.Fatal(err)
	}
	if pc, ok := ctl.Providers["shadow-local"]; !ok || pc.IsRoutable() {
		t.Fatal("control: the hidden entry was not kept; the case is not exercised")
	}
	pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, strings.Replace(providers, "%s", "    routable: false\n", 1), "", hidden))
	if err != nil {
		t.Fatal(err)
	}
	if pcfg.droppedReason("providers.yaml", "shadow-local") == "" {
		t.Fatal("the providers.yaml entry was not dropped; the case is not exercised")
	}
	if _, ok := pcfg.Providers["shadow-local"]; ok || !strings.Contains(pcfg.droppedReason(providersHiddenFileName, "shadow-local"), "name is used") {
		t.Errorf("hidden entry kept under a dropped entry's name (reason %q)", pcfg.droppedReason(providersHiddenFileName, "shadow-local"))
	}
}

// The kernel's own listen port, the Stage UI listeners and their Python
// Stage upstream, Hermes profile base_urls, stage.env endpoints,
// cogdoc_review's ollama_endpoint, the Codex CLI's config.toml base_urls,
// Claude Code's settings env.ANTHROPIC_BASE_URL and pi's registry backend
// are compared. A hidden entry that may share a server with one of them is
// dropped; on another port it is kept (control).
func TestHiddenProvider_AgentAndKernelEndpointsCompared(t *testing.T) {
	home := isolateAgentConfig(t)
	writeFileMkdir := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, body)
	}
	const keptPort = "18190"
	hidden := func(port string) string {
		return "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:"+port) + mappingYAML
	}
	for _, c := range []struct {
		name, port, source string
		setup              func(t *testing.T, cfg *Config)
	}{
		{"kernel port", "18191", "kernel's own listener", func(t *testing.T, cfg *Config) { cfg.Port = 18191 }},
		{"hermes provider base_url", "18192", "base_url in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".hermes", "profiles", "lane", "config.yaml"), "providers:\n  local:\n    base_url: http://127.0.0.1:18192/v1\n")
		}},
		{"hermes model base_url", "18193", "model.base_url", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".hermes", "profiles", "lane2", "config.yaml"), "model:\n  default: example-model\n  base_url: http://localhost:18193/v1\n")
		}},
		{"stage.env", "18194", "stage.env", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, "stage-state", "stage.env"), "INFERENCE_URL=\"http://127.0.0.1:18194/v1\"\n")
		}},
		{"stage.env bare host:port", "18195", "stage.env", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, "stage-state", "stage.env"), "INFERENCE_ADDR=127.0.0.1:18195\n")
		}},
		{"cogdoc_review", "18196", "cogdoc_review.ollama_endpoint", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(cfg.WorkspaceRoot, ".cog", "hooks", "hook-config.yaml"), "cogdoc_review:\n  enabled: true\n  ollama_endpoint: http://127.0.0.1:18196\n")
		}},
		{"pi registry", "18197", "pi's registry", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":{"lmstudio":{"baseUrl":"http://127.0.0.1:18197/v1"}}}`)
			writeFileMkdir(t, filepath.Join(cfg.WorkspaceRoot, ".cog", "config", "providers.yaml"), "providers:\n  pi-agent:\n    type: pi\n    options: {provider: lmstudio}\nrouting: {}\n")
		}},
		{"codex model_providers table", "18201", "an address in " + filepath.Join(home, ".codex", "config.toml"), func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "model = \"example-model\"\nmodel_provider = \"local\"\n\n[model_providers.local]\nname = \"local\"\nbase_url = \"http://localhost:18201/v1\"\n")
		}},
		{"codex inline table", "18202", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "model_providers = { local = { name = \"local\", base_url = 'http://127.0.0.1:18202/v1' } }\n")
		}},
		{"codex multi-line string", "18211", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "[model_providers.local]\nbase_url = \"\"\"http://127.0.0.1:18211/v1\"\"\"\n")
		}},
		{"codex quoted key", "18212", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "[model_providers.local]\n\"base_url\" = \"http://127.0.0.1:18212/v1\"\n")
		}},
		{"codex \\u escape", "18213", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "[model_providers.local]\nbase_url = \"http://127.0.0.1:\\u0031\\u00382\\u00313/v1\"\n")
		}},
		{"codex \\U escape", "18214", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "[model_providers.local]\nbase_url = \"http\\U0000003a//127.0.0.1:1821\\U00000034/v1\"\n")
		}},
		{"codex line-ending backslash", "18215", "an address in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".codex", "config.toml"), "[model_providers.local]\nbase_url = \"\"\"http://127.0.0.1:\\\n    18215/v1\"\"\"\n")
		}},
		{"claude-code user settings", "18203", "env.ANTHROPIC_BASE_URL in " + filepath.Join(home, ".claude", "settings.json"), func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:18203"}}`)
		}},
		{"claude-code workspace settings", "18204", "env.ANTHROPIC_BASE_URL in", func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(cfg.WorkspaceRoot, ".claude", "settings.local.json"), `{"env":{"ANTHROPIC_BASE_URL":"http://localhost:18204/"}}`)
		}},
		{"stage_ui listener", "18205", "stage_ui listener", func(t *testing.T, cfg *Config) { cfg.StageUI.Addr = "127.0.0.1:18205" }},
		{"stage_ui listener on every interface", "18206", "stage_ui listener", func(t *testing.T, cfg *Config) { cfg.StageUI.Addr = ":18206" }},
		{"stage_ui upstream", "18207", "stage_ui upstream (the Python Stage)", func(t *testing.T, cfg *Config) { cfg.StageUI.Upstream = "http://127.0.0.1:18207" }},
		{"stage_ui default upstream", "7872", "stage_ui upstream (the Python Stage)", func(t *testing.T, cfg *Config) {}},
		{"stage_ui_listeners entry", "18208", "stage_ui_listeners.lan listener", func(t *testing.T, cfg *Config) {
			cfg.StageUIListeners = []StageUIListenerConfig{{Name: "lan", StageUI: StageUIConfig{Addr: "[::1]:18208", Upstream: StageUIUpstreamNone}, UpstreamSet: true}}
		}},
		{"stage_ui_listeners upstream", "18209", "stage_ui_listeners.lan upstream", func(t *testing.T, cfg *Config) {
			cfg.StageUIListeners = []StageUIListenerConfig{{Name: "lan", StageUI: StageUIConfig{Addr: "127.0.0.1:18210", Upstream: "http://127.0.0.1:18209"}, UpstreamSet: true}}
		}},
	} {
		for _, port := range []string{c.port, keptPort} {
			for _, f := range []string{".hermes", "stage-state", ".pi", ".codex", ".claude"} {
				if err := os.RemoveAll(filepath.Join(home, f)); err != nil {
					t.Fatal(err)
				}
			}
			cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", hidden(port))
			c.setup(t, cfg)
			pcfg, err := loadProvidersConfig(cfg)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
			if port == keptPort {
				if why != "" {
					t.Errorf("%s control: dropped on another port: %s", c.name, why)
				}
				continue
			}
			if !strings.Contains(why, c.source) || !strings.Contains(why, "own port") {
				t.Errorf("%s: drop reason %q; want it to name %q and ask for its own port", c.name, why, c.source)
			}
		}
	}
}

// A routable provider on a named host (which may be another machine) on the
// same port drops a loopback hidden entry, and the reason says the host name
// counts as this machine.
func TestHiddenProvider_NamedHostDropReason(t *testing.T) {
	isolateAgentConfig(t)
	cfg := loadWorkspaceFiles(t, "providers:\n  remote:\n    type: openai-compat\n    endpoint: http://remote-host.example:18198\n    model: main-model\nrouting:\n  default: remote\n", "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18198")+mappingYAML)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if why := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(why, "remote-host.example is a host name") {
		t.Errorf("drop reason %q; want it to explain the named host", why)
	}
}

// The set of warned grant ids is bounded; the oldest is forgotten first.
func TestHiddenProvider_WarnedGrantsBounded(t *testing.T) {
	isolateAgentConfig(t)
	var w warnedGrantSet
	for i := 0; i < maxWarnedGrants+10; i++ {
		if !w.add(fmt.Sprintf("g%03d", i)) {
			t.Fatalf("id %d reported as seen", i)
		}
	}
	ids := w.ids()
	if len(ids) != maxWarnedGrants || len(w.seen) != maxWarnedGrants {
		t.Fatalf("set holds %d ids (%d in map); want %d", len(ids), len(w.seen), maxWarnedGrants)
	}
	if w.add(ids[len(ids)-1]) {
		t.Error("the newest id was forgotten")
	}
	if !w.add("g000") {
		t.Error("the oldest id was not forgotten")
	}
}

// applyLocalModelConfig leaves a hidden entry's model alone even when it is
// called with one (load adds hidden entries after it runs, so this holds the
// rule for any other caller); a routable entry gets local_model (control).
func TestHiddenProvider_ApplyLocalModelSkipsHidden(t *testing.T) {
	isolateAgentConfig(t)
	no := false
	pcfg := ProvidersConfig{Providers: map[string]ProviderConfig{
		"main":         {Type: "openai-compat", Endpoint: "http://127.0.0.1:18080", Model: "main-model"},
		"shadow-local": {Type: "openai-compat", Endpoint: "http://127.0.0.1:18081", Model: "example-model", Routable: &no},
	}}
	applyLocalModelConfig(&Config{LocalModel: "override-model", localModelConfigured: true}, &pcfg)
	if got := pcfg.Providers["main"].Model; got != "override-model" {
		t.Fatalf("control: main model = %q; want local_model applied", got)
	}
	if got := pcfg.Providers["shadow-local"].Model; got != "example-model" {
		t.Errorf("hidden model = %q; want it left alone", got)
	}
}

// A mapped surface whose target is missing or was dropped answers 503 to
// an inference-only request whatever model it names (the hidden model id
// and the hidden provider's name included), on every model route: the
// surface is unavailable, not refused, and nothing else serves it.
func TestHiddenProvider_UnresolvedMappedSurface503ForAnyModel(t *testing.T) {
	isolateAgentConfig(t)
	for _, c := range []struct{ name, mapping, endpoint string }{
		{"target dropped (off loopback)", "shadow-local", "http://192.0.2.1:18081"},
		{"target missing", "no-such-entry", ""},
	} {
		f := buildHiddenFixture(t, true, c.mapping, c.endpoint)
		if len(f.router.hidden) != 0 && c.endpoint != "" {
			t.Fatalf("%s: the hidden entry was kept; the case is not exercised", c.name)
		}
		srv := newGrantAuthTestServer(t)
		srv.SetRouter(f.router)
		tok := mintScopedTestGrant(t, srv, "review-shadow", ScopeInference)
		for _, model := range []string{"", "local", "example-model", "shadow-local", "main-model"} {
			bodies := map[string]string{
				"/v1/chat/completions": `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`,
				"/v1/messages":         `{"model":"` + model + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
				"/v1/responses":        `{"model":"` + model + `","input":"hi"}`,
			}
			for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
				if w := sendWithGrant(srv, http.MethodPost, path, tok, bodies[path]); w.Code != http.StatusServiceUnavailable {
					t.Errorf("%s: %s model %q: status %d; want 503; body=%s", c.name, path, model, w.Code, w.Body.String())
				}
			}
		}
		if f.mainHits.Load() != 0 || f.shadowHits.Load() != 0 {
			t.Errorf("%s: main hits %d, shadow hits %d; want none", c.name, f.mainHits.Load(), f.shadowHits.Load())
		}
	}
}

// providers.hidden.yaml is refused, before the strict decode, when its node
// tree is not of modest shape (hiddenFileShapeError): a mapping with more
// than maxHiddenMappingKeys keys, a key written twice, or more than
// maxHiddenFileNodes nodes with aliases expanded. yaml.v3's duplicate check
// is pairwise (and runs again for each alias), so each of these would
// otherwise cost time, memory and an error message quadratic in the file.
// Each case loads promptly as a broken file with a short report, and the
// same entry in a file of modest shape loads.
func TestHiddenProvider_HiddenFileShapeBounded(t *testing.T) {
	isolateAgentConfig(t)
	entry := "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18081")
	surfaces := func(n int) string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf("    s%d: shadow-local\n", i)
		}
		return entry + mappingYAML + strings.Join(lines, "")
	}
	options := func(body string) string {
		return "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    model: example-model\n    routable: false\n    options: " + body + "\n" + mappingYAML
	}
	refs := make([]string, 100)
	for i := range refs {
		refs[i] = "*x"
	}
	big := repeatedKeysYAML(5000)
	if len(big) < 45000 || len(big) >= maxHiddenFileBytes {
		t.Fatalf("repeated keys case is %d bytes; want about 45 KB, under the size cap", len(big))
	}
	// aliasedUnknownKey is an entry with an unknown key keyLen bytes long,
	// anchored and aliased by n more provider names: yaml.v3's strict
	// decode writes the key in full into one error for each alias.
	aliasedUnknownKey := func(keyLen, n int) string {
		var b strings.Builder
		b.WriteString("providers:\n  p0: &e\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    model: example-model\n    routable: false\n    ? ")
		b.WriteString(strings.Repeat("k", keyLen))
		b.WriteString("\n    : 1\n")
		for i := 1; i <= n; i++ {
			fmt.Fprintf(&b, "  p%d: *e\n", i)
		}
		return b.String() + mappingYAML
	}
	longKey := aliasedUnknownKey(240000, 511)
	if len(longKey) >= maxHiddenFileBytes {
		t.Fatalf("long aliased key case is %d bytes, past maxHiddenFileBytes", len(longKey))
	}
	// aliasedEntry is one entry, anchored and aliased by 511 more provider
	// names, whose fields are fields (written after its type, endpoint,
	// model and routable lines, any of which fields may replace).
	aliasedEntry := func(fields map[string]string, extra string) string {
		base := map[string]string{"type": "openai-compat", "endpoint": "http://127.0.0.1:18081", "model": "example-model", "routable": "false"}
		for k, v := range fields {
			base[k] = v
		}
		var b strings.Builder
		b.WriteString("providers:\n  p0: &e\n")
		for _, k := range []string{"type", "endpoint", "model", "routable"} {
			fmt.Fprintf(&b, "    %s: %s\n", k, base[k])
		}
		b.WriteString(extra)
		for i := 1; i <= 511; i++ {
			fmt.Fprintf(&b, "  p%d: *e\n", i)
		}
		return b.String() + mappingYAML
	}
	// A 240 KB tag on timeout, which three more fields alias: yaml.v3's
	// strict decode writes the tag in full into one error for each of the
	// 2 048 fields it cannot decode.
	longTag := aliasedEntry(nil, "    timeout: &t !<"+strings.Repeat("k", 240000)+"> x\n    max_tokens: *t\n    context_window: *t\n    enabled: *t\n")
	// A 240 KB type, or a 240 KB endpoint host, which each of the 512 drop
	// reasons would quote.
	longType := aliasedEntry(map[string]string{"type": strings.Repeat("t", 240000)}, "")
	longHost := aliasedEntry(map[string]string{"endpoint": "http://" + strings.Repeat("h", 240000) + ".example:1"}, "")
	// tagExpansion is a %TAG directive with a 120 KB prefix, used on
	// every scalar of a flow sequence filling the file to just under the
	// size cap (about 17 000 uses): yaml.v3 writes the prefix into each
	// node's tag while it parses, gigabytes before any budget on the node
	// tree could refuse it. It is refused from the raw bytes, and neither
	// the shape check nor the surface recovery parses it.
	tagExpansion := func() string {
		var b strings.Builder
		b.WriteString("%TAG !e! tag:" + strings.Repeat("p", 120000) + ":\n---\n" + mappingYAML + "x: [")
		for b.Len()+len("!e!x 1, ]\n") < maxHiddenFileBytes-16 {
			b.WriteString("!e!x 1, ")
		}
		b.WriteString("!e!x 1]\n")
		return b.String()
	}()
	const tagCase = "a 120 KB %TAG prefix used on 17 000 scalars"
	for name, body := range map[string]string{"long tag": longTag, "long type": longType, "long host": longHost, "tag expansion": tagExpansion} {
		if len(body) >= maxHiddenFileBytes {
			t.Fatalf("%s case is %d bytes, past maxHiddenFileBytes", name, len(body))
		}
	}
	for _, c := range []struct {
		name, body, why string
	}{
		{"45 KB of one key repeated", big, ""},
		{"a key written twice", repeatedKeysYAML(300), "already defined"},
		{"more keys than a mapping may have", surfaces(maxHiddenMappingKeys + 50), "keys (at most"},
		{"too many nodes", options("{big: [" + strings.Repeat("0,", maxHiddenFileNodes) + "0]}"), "YAML nodes"},
		{"too many nodes through aliases", options("{a: &x [" + strings.Repeat("0,", 199) + "0], b: [" + strings.Join(refs, ", ") + "]}"), "YAML nodes"},
		// A 240 KB unknown key aliased by 511 provider names is refused by
		// the key cap before the strict decode would build a 120 MB error.
		{"a 240 KB unknown key aliased 511 times", longKey, "bytes long (at most"},
		// Under the key cap and the text budget, the strict decode's error
		// (one per alias, about 180 KB in all) is cut to one short report,
		// marked as cut.
		{"a 300-byte unknown key aliased 511 times", aliasedUnknownKey(300, 511), "not found in type"},
		// The text budget counts each alias as the keys, values and tags of
		// what it names, so none of these reaches the strict decode or the
		// drop reasons.
		{"a 240 KB tag on 4 fields aliased 511 times", longTag, "bytes of keys, values and tags"},
		{"a 240 KB type aliased 511 times", longType, "bytes of keys, values and tags"},
		{"a 240 KB endpoint host aliased 511 times", longHost, "bytes of keys, values and tags"},
		// A 1 KiB key aliased 511 times is under the key cap, and past the
		// text budget.
		{"a 1 KiB unknown key aliased 511 times", aliasedUnknownKey(maxHiddenKeyBytes, 511), "bytes of keys, values and tags"},
		// Refused before either parse: its mapping is lost, not recovered.
		{tagCase, tagExpansion, "line 1: a %TAG directive"},
	} {
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", c.body)
		// The load never parses the %TAG case, so it takes a fixed limit;
		// linearLimit would parse it (three times) to calibrate one.
		limit := 250 * time.Millisecond
		if c.name != tagCase {
			limit = linearLimit(t, c.body)
		}
		logs := captureSlog(t)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		pcfg, err := loadProvidersConfig(cfg)
		if d := time.Since(start); d > limit {
			t.Errorf("%s: load took %v; want within %v (linear in the input)", c.name, d, limit)
		}
		runtime.ReadMemStats(&after)
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
			t.Errorf("%s: load allocated %d MB; want a few times the file", c.name, alloc>>20)
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			if len(line) > 4<<10 {
				t.Errorf("%s: a log line is %d bytes; want one short report", c.name, len(line))
			}
		}
		if n := len(logs.String()); n > 64<<10 {
			t.Errorf("%s: load logged %d bytes; want a short report", c.name, n)
		}
		reasons := 0
		for _, d := range pcfg.dropped {
			reasons += len(d.reason)
		}
		if reasons > 16<<10 {
			t.Errorf("%s: %d drops with %d bytes of reasons; want a short report", c.name, len(pcfg.dropped), reasons)
		}
		if len(c.body) > 200000 && strings.Contains(pcfg.hiddenBroken, "kkkkkkkk") {
			t.Errorf("%s: the report holds the long key", c.name)
		}
		if strings.Contains(c.name, "300-byte") && !strings.HasSuffix(pcfg.hiddenBroken, hiddenErrorTruncated) {
			t.Errorf("%s: report %q; want it cut and marked %q", c.name, pcfg.hiddenBroken, hiddenErrorTruncated)
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if pcfg.hiddenBroken == "" || !strings.Contains(pcfg.hiddenBroken, c.why) {
			t.Errorf("%s: broken = %q; want the file refused (%q)", c.name, pcfg.hiddenBroken, c.why)
		}
		if len(pcfg.hiddenBroken) > 1024 {
			t.Errorf("%s: the report is %d bytes; want one short reason", c.name, len(pcfg.hiddenBroken))
		}
		for n, pc := range pcfg.Providers {
			if !pc.IsRoutable() {
				t.Errorf("%s: hidden provider %q loaded from a refused file", c.name, n)
			}
		}
		if c.name == tagCase {
			if !pcfg.hiddenMappingLost || len(pcfg.hiddenReserved) != 0 {
				t.Errorf("%s: reserved %v (lost %v); want nothing recovered and the mapping lost", c.name, pcfg.hiddenReserved, pcfg.hiddenMappingLost)
			}
			if strings.Contains(pcfg.hiddenBroken, "pppppppp") {
				t.Errorf("%s: the report holds the prefix", c.name)
			}
			continue
		}
		if _, held := pcfg.Routing.PureInferenceSurfaceProviders["review-shadow"]; !held {
			t.Errorf("%s: review-shadow not held: %v", c.name, pcfg.Routing.PureInferenceSurfaceProviders)
		}
	}
	// Surface recovery does not parse a file with a %TAG directive either,
	// whoever calls it.
	{
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		surfaces, lost := recoverHiddenSurfaces([]byte(tagExpansion))
		runtime.ReadMemStats(&after)
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
			t.Errorf("recovery of the %%TAG case allocated %d MB; want it not parsed", alloc>>20)
		}
		if len(surfaces) != 0 || !lost {
			t.Errorf("recovery of the %%TAG case = %v (lost %v); want nothing read and the mapping lost", surfaces, lost)
		}
	}
	// A 200 KB value written once is inside the text budget.
	for _, body := range []string{surfaces(maxHiddenMappingKeys - 50), options("{a: &x [0, 0], b: [*x, *x]}"), options("{note: " + strings.Repeat("n", 200000) + "}")} {
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", body)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil || pcfg.hiddenBroken != "" {
			t.Fatalf("control: %v, broken %q; want a file of modest shape to load", err, pcfg.hiddenBroken)
		}
		if pc, ok := pcfg.Providers["shadow-local"]; !ok || pc.IsRoutable() {
			t.Errorf("control: shadow-local = %+v, %v; want the hidden entry loaded", pc, ok)
		}
	}
}

// A %TAG directive is found from the raw bytes wherever yaml.v3 would read
// one (after a byte order mark, other directives, comments or blank lines,
// after an explicit document end, at any line break yaml.v3 reads, in a
// UTF-16 file), and %TAG text inside a value is not taken for one: such a
// file parses, and loads.
func TestHiddenProvider_TagDirectiveFromRawBytes(t *testing.T) {
	isolateAgentConfig(t)
	utf16le := func(s string) string {
		b := []byte{0xff, 0xfe}
		for _, r := range s {
			b = append(b, byte(r), byte(r>>8))
		}
		return string(b)
	}
	const dir = "%TAG !e! tag:example.invalid,2026:"
	for in, want := range map[string]int{
		dir + "\n---\na: 1\n": 1,
		// Another directive after %TAG does not end the directives.
		dir + "\n%YAML 1.1\n---\na: 1\n":                           1,
		"# note\n%YAML 1.1\n" + dir + "\n\n  # note\n--- \na: 1\n": 3,
		"\ufeff" + dir + "\n---\na: 1\n":                           1,
		"a: 1\n...\n" + dir + "\n---\nb: 2\n":                      3,
		dir:                                                        1,
		dir + "\r---\ra: 1\r":                                      1,
		dir + "\r\n---\r\na: 1\r\n":                                1,
		"a: 1\n...\u2028" + dir + "\u2028---\u2028b: 2":            3,
		"a: 1\n...\u0085" + dir + "\u0085---\u0085b: 2":            3,
		utf16le(dir + "\n---\na: 1\n"):                             1,
		"a: '" + dir + "'\n":                                       0,
		"a: 1 " + dir + "\n":                                       0,
		"a: |\n  " + dir + "\n  ---\n":                             0,
		"a: \"x\n" + dir + "\n y\"\n":                              0,
		"%TAGGED\na: 1\n":                                          0,
	} {
		if got := hiddenTagDirectiveLine([]byte(in)); got != want {
			t.Errorf("hiddenTagDirectiveLine(%q) = %d; want %d", in, got, want)
		}
	}
	// The values that hold %TAG text parse as values.
	for _, in := range []string{"a: '" + dir + "'\n", "a: |\n  " + dir + "\n", "a: \"x\n" + dir + "\n y\"\n"} {
		var v map[string]string
		if err := yaml.Unmarshal([]byte(in), &v); err != nil || !strings.Contains(v["a"], "%TAG") {
			t.Errorf("yaml.v3 reads %q as %v, %v; want a value holding the text", in, v, err)
		}
	}
	// A hidden file whose values hold %TAG text loads.
	body := "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18081\n    model: example-model\n    routable: false\n" +
		"    options: {note: \"x\n" + dir + "\n      y\", other: '" + dir + "'}\n" + mappingYAML
	cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", body)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil || pcfg.hiddenBroken != "" {
		t.Fatalf("%v, broken %q; want a file whose values hold %%TAG text to load", err, pcfg.hiddenBroken)
	}
	if pc, ok := pcfg.Providers["shadow-local"]; !ok || pc.IsRoutable() {
		t.Errorf("shadow-local = %+v, %v; want the hidden entry loaded", pc, ok)
	}
}

// Every address the Codex config's text holds is compared, but only the
// server of a URL is read (never its user info, query or path), and a bare
// host:port, which may be any word of the file, is printed without its host
// unless that is an IP address or localhost. Each case has the hidden entry
// on the port the secret-shaped text carries; the fake secret never reaches
// a log line, the drop reason or doctor, and a bare host:port outside a URL
// still drops the entry.
func TestHiddenProvider_CodexTextAddressesShowNoSecrets(t *testing.T) {
	home := isolateAgentConfig(t)
	const port = "18081"
	for _, c := range []struct {
		name, toml, secret string
		dropped            bool
		shown              string
	}{
		{"user info", "[model_providers.gw]\nbase_url = \"https://fakeuser:" + port + "@gw.example/v1\"\n", "fakeuser", false, ""},
		{"query value", "[model_providers.gw]\nbase_url = \"https://gw.example/v1?via=fakebackend.example:" + port + "\"\n", "fakebackend", false, ""},
		{"header value", "[model_providers.gw]\nbase_url = \"https://gw.example/v1\"\nhttp_headers = { \"X-Team\" = \"faketeamtoken:" + port + "\" }\n", "faketeamtoken", true, "a bare host name with port " + port},
		{"bare address", "[model_providers.gw]\nbase_url = \"https://gw.example/v1\"\n# relay at 127.0.0.1:" + port + "\n", "", true, "the bare address 127.0.0.1:" + port},
		{"bare localhost", "relay = \"LOCALHOST:" + port + "\"\n", "", true, "the bare address localhost:" + port},
	} {
		if err := os.RemoveAll(filepath.Join(home, ".codex")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(home, ".codex", "config.toml"), c.toml)
		logs := captureSlog(t)
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "",
			"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:"+port)+mappingYAML)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		if c.dropped != (why != "") {
			t.Errorf("%s: drop reason %q; want dropped = %v", c.name, why, c.dropped)
		}
		if c.dropped && (!strings.Contains(why, c.shown) || !strings.Contains(why, "own port")) {
			t.Errorf("%s: drop reason %q; want it to show %q", c.name, why, c.shown)
		}
		r, err := BuildRouter(cfg, WithoutAutoDiscovery())
		if err != nil {
			t.Fatalf("%s: BuildRouter: %v", c.name, err)
		}
		_, _, _ = r.Route(shadowGrantCtx(), &CompletionRequest{PureInference: true})
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		var doctor strings.Builder
		for _, ch := range dg.Checks {
			doctor.WriteString(ch.Name + ": " + ch.Detail + "\n")
		}
		if c.dropped && !strings.Contains(doctor.String(), c.shown) {
			t.Errorf("%s: doctor does not report the drop: %s", c.name, doctor.String())
		}
		if c.secret == "" {
			continue
		}
		for place, text := range map[string]string{"the drop reason": why, "the log": logs.String(), "doctor": doctor.String()} {
			if strings.Contains(strings.ToLower(text), c.secret) {
				t.Errorf("%s: %s holds the fake secret %q: %s", c.name, place, c.secret, text)
			}
		}
	}
	got := addressesInText("https://fakeuser:18081@gw.example/v1?via=fakebackend.example:18082 then 10.0.0.9:18083")
	want := []textAddr{{"https://gw.example", ""}, {"10.0.0.9:18083", "the bare address 10.0.0.9:18083"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("addressesInText = %v; want %v (no user info or query read as an address)", got, want)
	}
}

// Every address a drop reason prints, for every source, is only its server
// (scheme://host[:port]): the user info, path and query of an agent-config
// URL, a routable provider's endpoint or the hidden entry's own endpoint
// never reach the drop reason, the error log, the surface map's 503 warning
// or doctor. Each case puts fake credentials (user info and a token in the
// query) on the hidden entry's port; the comparison still drops the entry.
// The hidden entry's own endpoint with them is dropped for its user info,
// and with a fake value in its path for the path, before any comparison.
func TestHiddenProvider_AgentConfigURLsShowOnlyTheServer(t *testing.T) {
	home := isolateAgentConfig(t)
	const port = "18081"
	const creds = "fakeuser:fakepass@"
	writeFileMkdir := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, body)
	}
	hiddenAt := func(ep string) string {
		return "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", ep) + mappingYAML
	}
	for _, c := range []struct {
		name, providers, hidden, shown string
		setup                          func(t *testing.T, cfg *Config)
	}{
		{"stage.env HTTP_PROXY", "", "", "http://proxy.example:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, "stage-state", "stage.env"), "HTTP_PROXY=http://"+creds+"proxy.example:"+port+"/p?token=faketok\n")
		}},
		{"hermes model.base_url", "", "", "http://127.0.0.1:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".hermes", "profiles", "lane", "config.yaml"), "model:\n  default: example-model\n  base_url: http://"+creds+"127.0.0.1:"+port+"/v1?api_key=faketok\n")
		}},
		{"claude ANTHROPIC_BASE_URL", "", "", "http://localhost:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"http://`+creds+`localhost:`+port+`/?token=faketok"}}`)
		}},
		{"pi registry baseUrl", "providers:\n  pi-agent:\n    type: pi\n    options: {provider: lmstudio}\nrouting: {}\n", "", "http://127.0.0.1:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":{"lmstudio":{"baseUrl":"http://`+creds+`127.0.0.1:`+port+`/v1?api_key=faketok"}}}`)
		}},
		{"routable provider endpoint", "providers:\n  main:\n    type: openai-compat\n    endpoint: http://" + creds + "127.0.0.1:" + port + "/v1?api_key=faketok\n    model: main-model\nrouting:\n  default: main\n", "", "http://127.0.0.1:" + port, nil},
		{"hidden endpoint", "", "http://" + creds + "127.0.0.1:" + port + "/v1?token=faketok", "http://127.0.0.1:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, "stage-state", "stage.env"), "RELAY=http://127.0.0.1:"+port+"\n")
		}},
		{"hidden endpoint path", "", "http://127.0.0.1:" + port + "/v1/faketok", "http://127.0.0.1:" + port, func(t *testing.T, cfg *Config) {
			writeFileMkdir(t, filepath.Join(home, "stage-state", "stage.env"), "RELAY=http://127.0.0.1:"+port+"\n")
		}},
	} {
		for _, f := range []string{".hermes", "stage-state", ".pi", ".codex", ".claude"} {
			if err := os.RemoveAll(filepath.Join(home, f)); err != nil {
				t.Fatal(err)
			}
		}
		// Each drop is logged once per process; forget the earlier ones so
		// this case's lines are written (and checked) again.
		hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
		logs := captureSlog(t)
		providers := c.providers
		if providers == "" {
			providers = "providers: {}\nrouting: {}\n"
		}
		hidden := hiddenAt("http://127.0.0.1:" + port)
		if c.hidden != "" {
			hidden = hiddenAt(c.hidden)
		}
		cfg := loadWorkspaceFiles(t, providers, "", hidden)
		if c.setup != nil {
			c.setup(t, cfg)
		}
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		switch {
		case c.name == "hidden endpoint":
			// Its own user info drops it before any comparison; the
			// reason names the part, never its value.
			if !strings.Contains(why, "the endpoint has user info") {
				t.Errorf("%s: drop reason %q; want the entry dropped for its user info", c.name, why)
			}
		case c.name == "hidden endpoint path":
			if !strings.Contains(why, "the endpoint has a path other than /v1") {
				t.Errorf("%s: drop reason %q; want the entry dropped for its path", c.name, why)
			}
		case !strings.Contains(why, c.shown) || !strings.Contains(why, "own port"):
			t.Errorf("%s: drop reason %q; want the entry dropped, showing %q", c.name, why, c.shown)
		}
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		var doctor strings.Builder
		for _, ch := range dg.Checks {
			doctor.WriteString(ch.Name + ": " + ch.Detail + "\n")
		}
		if !strings.Contains(doctor.String(), "dropped at load") {
			t.Errorf("%s: doctor does not report the drop: %s", c.name, doctor.String())
		}
		var errLog, warn503 strings.Builder
		for _, line := range strings.Split(logs.String(), "\n") {
			switch {
			case strings.Contains(line, "level=ERROR"):
				errLog.WriteString(line + "\n")
			case strings.Contains(line, "the surface answers 503"):
				warn503.WriteString(line + "\n")
			}
		}
		if !strings.Contains(errLog.String(), "dropped a provider entry") || !strings.Contains(warn503.String(), "target was dropped") {
			t.Errorf("%s: want the drop logged at ERROR and the surface's 503 warning; got %q", c.name, logs.String())
		}
		for place, text := range map[string]string{"the drop reason": why, "the ERROR log": errLog.String(), "the 503 warning": warn503.String(), "doctor": doctor.String()} {
			for _, secret := range []string{"fakeuser", "fakepass", "faketok"} {
				if strings.Contains(strings.ToLower(text), secret) {
					t.Errorf("%s: %s holds the fake secret %q: %s", c.name, place, secret, text)
				}
			}
		}
	}
}

// A drop reason is cut to maxHiddenErrorBytes, marked as cut, before it is
// stored, logged or used as the log-once key: a hidden entry whose type or
// endpoint host is 200 KB long (inside the text budget, so the file loads)
// is dropped with one short reason, one short log line and a short doctor
// line.
func TestHiddenProvider_DropReasonBounded(t *testing.T) {
	isolateAgentConfig(t)
	long := strings.Repeat("t", 200000)
	for _, c := range []struct {
		name, typ, endpoint, why string // why is how the reason starts
	}{
		{"a 200 KB type", long, "http://127.0.0.1:18081", `type "ttt`},
		{"a 200 KB endpoint host", "openai-compat", "http://" + long + ".example:1", "endpoint http://ttt"},
	} {
		hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
		logs := captureSlog(t)
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "",
			"providers:\n"+hiddenEntryYAML("shadow-local", c.typ, c.endpoint)+mappingYAML)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if pcfg.hiddenBroken != "" {
			t.Fatalf("%s: broken %q; want the file to load and the entry dropped", c.name, pcfg.hiddenBroken)
		}
		why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		if !strings.HasPrefix(why, c.why) {
			t.Errorf("%s: drop reason %.200q; want the entry dropped (%q…)", c.name, why, c.why)
		}
		if len(why) > maxHiddenErrorBytes || !strings.HasSuffix(why, hiddenErrorTruncated) {
			t.Errorf("%s: drop reason is %d bytes; want at most %d, marked %q", c.name, len(why), maxHiddenErrorBytes, hiddenErrorTruncated)
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			if len(line) > 4<<10 {
				t.Errorf("%s: a log line is %d bytes; want one short line", c.name, len(line))
			}
		}
		hiddenLogged.Range(func(k, _ any) bool {
			if n := len(k.(string)); n > 4<<10 {
				t.Errorf("%s: a log-once key is %d bytes; want a short one", c.name, n)
			}
			return true
		})
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		for _, ch := range dg.Checks {
			if len(ch.Detail) > 4<<10 {
				t.Errorf("%s: doctor line %q is %d bytes; want a short one", c.name, ch.Name, len(ch.Detail))
			}
		}
	}
}

// A value in stage.env with no scheme is a bare host:port, whose host may
// be any word of the file, so a drop reason shows it without its host
// (bareShown) unless that is an IP address or localhost. A bare IPv6
// address in brackets is compared too, and shown as the address.
func TestHiddenProvider_StageEnvBareValues(t *testing.T) {
	home := isolateAgentConfig(t)
	const port = "18081"
	for _, c := range []struct {
		name, value, shown, hidden string
	}{
		{"schemeless host name", "svc.example:" + port, "a bare host name with port " + port, "svc.example"},
		{"bracketed IPv6", "[::1]:" + port, "the bare address [::1]:" + port, ""},
		{"bracketed IPv6, another port", "[::1]:18082", "", ""},
		{"bracketed IPv6 with no port", "[::1]", "", ""},
		// A path, query or fragment after the port is ignored, as for the
		// IPv4 form: the value is compared, and shown as the address alone.
		{"bracketed IPv6 with a path and a query", "[::1]:" + port + "/v1?k=fakeval", "the bare address [::1]:" + port, "fakeval"},
		{"bracketed IPv6 with a fragment", "[::1]:" + port + "#fakefrag", "the bare address [::1]:" + port, "fakefrag"},
	} {
		if err := os.RemoveAll(filepath.Join(home, "stage-state")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, "stage-state"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(home, "stage-state", "stage.env"), "RELAY="+c.value+"\n")
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "",
			"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:"+port)+mappingYAML)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		if c.shown == "" {
			if why != "" {
				t.Errorf("%s: dropped (%s); want the entry kept", c.name, why)
			}
			continue
		}
		if !strings.Contains(why, c.shown) || !strings.Contains(why, "RELAY in ") {
			t.Errorf("%s: drop reason %q; want RELAY to drop the entry, shown as %q", c.name, why, c.shown)
		}
		if c.hidden != "" && strings.Contains(why, c.hidden) {
			t.Errorf("%s: drop reason %q shows the host %q", c.name, why, c.hidden)
		}
	}
	// Brackets are read by the hidden path's own parser; doctor's placement
	// check (hostOfSetting) reads a value as on main, where a bracketed
	// value is no host.
	for v, want := range map[string]string{
		"[::1]:18081":              "::1",
		"[2001:db8::1]:7860":       "2001:db8::1",
		"[::1]:18081/v1":           "::1",
		"[::ffff:127.0.0.1]:18081": "::ffff:127.0.0.1",
		"[2001:db8::1]":            "",
		"[127.0.0.1]:18081":        "",
		"[nothex]:18081":           "",
		"[::1]:port":               "",
		"[::1] :18081":             "",
		"[::1]:18081?k=v":          "::1",
		"[::1]:18081#f":            "::1",
		"[::1]:18081/v1?k=v":       "::1",
		"[::1]?k=v":                "",
		"u@[::1]:18081":            "",
		"::1":                      "",
	} {
		if got := bracketedSettingHost(v); got != want {
			t.Errorf("bracketedSettingHost(%q) = %q; want %q", v, got, want)
		}
	}
	for v, want := range map[string]string{"[::1]:18081": "", "[2001:db8::10]:7860": "", "svc.example:18081": "svc.example"} {
		if got := hostOfSetting(v); got != want {
			t.Errorf("hostOfSetting(%q) = %q; want %q, as on main", v, got, want)
		}
	}
	for v, want := range map[string]string{"[::1]:18081": "http://[::1]:18081", "[::1]": "", "127.0.0.1": "", "svc.example:18081": "http://svc.example:18081"} {
		if got := settingEndpoint(v); got != want {
			t.Errorf("settingEndpoint(%q) = %q; want %q", v, got, want)
		}
	}
}

// doctor's network probe of a hidden entry shows its endpoint as the server
// alone, and so the URLs in the errors the probe gives, which repeat the URL
// it dialed. A hidden endpoint with user info, a query, a fragment or a
// path other than /v1 (fake credentials here, one after a quote, a space or
// a backtick, which net/http leaves raw in a probe error, and one in the
// path of a server that answers 404, which the ping error names bare) is
// dropped at load and never probed, and its reason names only the part, so
// none of its values is on any doctor line; a kept entry's path is at most
// /v1. A providers.yaml entry's line is as on main: its endpoint as written.
func TestHiddenProvider_DoctorNetworkProbeShowsOnlyTheServer(t *testing.T) {
	isolateAgentConfig(t)
	ok, _ := countingServer(t)
	var flakyHits atomic.Int64
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if flakyHits.Add(1) > 1 {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"example-model"}]}`))
	}))
	t.Cleanup(flaky.Close)
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	withCreds := func(base, user string) string {
		return strings.Replace(base, "http://", "http://"+user+":"+user+"pass@", 1) + "/v1?token=" + user + "tok"
	}
	entry := func(name, ep, model string) string {
		return "  " + name + ":\n    type: openai-compat\n    endpoint: " + ep + "\n    model: " + model + "\n    routable: false\n"
	}
	closed := closedLoopbackURL(t)
	mainEP := withCreds(closedLoopbackURL(t), "mainuser")
	dropped := map[string]struct{ endpoint, part string }{
		"shadow-userinfo":   {strings.Replace(closed, "http://", "http://fakeuser:fakepass@", 1) + "/v1", "user info"},
		"shadow-username":   {strings.Replace(closed, "http://", "http://fakeuser@", 1) + "/v1", "user info"},
		"shadow-token":      {closed + "/v1?token=faketok1", "a query"},
		"shadow-quote":      {closed + "/v1?x='&token=faketok2", "a query"},
		"shadow-dquote":     {closed + `/v1?x="&token=faketok3`, "a query"},
		"shadow-space":      {closed + "/v1?x= &token=faketok4", "a query"},
		"shadow-backtick":   {closed + "/v1?x=`&token=faketok5", "a query"},
		"shadow-empty-q":    {closed + "/v1?", "a query"},
		"shadow-fragment":   {closed + "/v1#faketok6", "a fragment"},
		"shadow-404-path":   {notFound.URL + "/faketok7/v1", "a path other than /v1"},
		"shadow-path-quote": {closed + "/v1'faketok8", "a path other than /v1"},
	}
	hidden := "providers:\n" +
		entry("shadow-local", ok.URL+"/v1", "example-model") +
		entry("shadow-missing", ok.URL+"/v1", "other-model") +
		entry("shadow-list", flaky.URL+"/v1", "example-model") +
		entry("shadow-closed", closed+"/v1", "example-model")
	for name, d := range dropped {
		hidden += entry(name, d.endpoint, "example-model")
	}
	cfg := loadWorkspaceFiles(t,
		"providers:\n  main:\n    type: openai-compat\n    endpoint: "+mainEP+"\n    model: main-model\nrouting: {}\n", "",
		hidden+mappingYAML)
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pcfg.hiddenBroken != "" || len(pcfg.dropped) != len(dropped) {
		t.Fatalf("dropped %v, broken %q; want exactly the %d entries with user info, a query, a fragment or another path dropped", pcfg.dropped, pcfg.hiddenBroken, len(dropped))
	}
	for name, d := range dropped {
		why := pcfg.droppedReason(providersHiddenFileName, name)
		if !strings.Contains(why, "the endpoint has "+d.part) {
			t.Errorf("%s: drop reason %q; want it dropped for %s", name, why, d.part)
		}
	}
	var dg DoctorGroup
	doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{})
	lines := map[string]string{}
	for _, ch := range dg.Checks {
		lines[ch.Name] = ch.Detail
		for _, secret := range []string{"fakeuser", "fakepass", "faketok"} {
			if strings.Contains(strings.ToLower(ch.Name+" "+ch.Detail), secret) {
				t.Errorf("doctor line holds the fake secret %q: %s | %s", secret, ch.Name, ch.Detail)
			}
		}
	}
	for name := range dropped {
		if detail, probed := lines[providersHiddenFileName+" endpoint: "+name+" (hidden; not routing health)"]; probed {
			t.Errorf("%s: probed (%s); want a dropped entry never probed", name, detail)
		}
		if _, listed := lines[providersHiddenFileName+" entry: "+name]; !listed {
			t.Errorf("%s: no doctor drop line; got %v", name, lines)
		}
	}
	for name, want := range map[string]string{
		"shadow-local":   "declared model present",
		"shadow-missing": "is not among them",
		"shadow-list":    "ListModels failed",
		"shadow-closed":  "ping",
	} {
		server := ok.URL
		switch name {
		case "shadow-list":
			server = flaky.URL
		case "shadow-closed":
			server = closed
		}
		detail, found := lines[providersHiddenFileName+" endpoint: "+name+" (hidden; not routing health)"]
		if !found {
			t.Errorf("%s: no doctor line; got %v", name, lines)
			continue
		}
		if !strings.Contains(detail, want) || !strings.HasPrefix(detail, server+":") && !strings.HasPrefix(detail, server+" ") {
			t.Errorf("%s: doctor line %q; want it to start with the server %s and say %q", name, detail, server, want)
		}
		if strings.Contains(detail, "/v1") {
			t.Errorf("%s: doctor line %q shows the endpoint's path; want the server alone", name, detail)
		}
	}
	if detail := lines["providers.yaml endpoint: main"]; !strings.HasPrefix(detail, mainEP+": ") {
		t.Errorf("main: doctor line %q; want it as on main, starting with the endpoint as written", detail)
	}
}

// A probe on one of this machine's own (non-loopback) interface addresses
// reaches a server bound to every interface, so it shares a server with a
// hidden entry on loopback at the same port: the probe side of the
// comparison asks the interface list, not only the hidden side.
func TestHiddenProvider_ProbeOnOwnInterfaceIPDropsHidden(t *testing.T) {
	isolateAgentConfig(t)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("no interface list: %v", err)
	}
	var own net.IP
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsUnspecified() && !n.IP.IsLinkLocalUnicast() {
			own = n.IP
			break
		}
	}
	if own == nil {
		t.Skip("this machine has no non-loopback interface address")
	}
	const port = "18311"
	for _, p := range []string{port, "18312"} {
		cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "",
			"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:"+port)+mappingYAML)
		cfg.Mod3URL = "http://" + net.JoinHostPort(own.String(), p)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		why := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		if p != port {
			if why != "" {
				t.Errorf("control: dropped with mod3_url on another port: %s", why)
			}
			continue
		}
		if !strings.Contains(why, "mod3_url") {
			t.Errorf("drop reason %q; want mod3_url on this machine's address %s to drop the hidden entry", why, own)
		}
	}
}

// One sanitize pass reads the interface list at most once, however many
// addresses it compares: each probe address is parsed once, and the list is
// cached for the pass.
func TestHiddenProvider_InterfaceListReadOncePerPass(t *testing.T) {
	home := isolateAgentConfig(t)
	var calls atomic.Int64
	saved := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) {
		calls.Add(1)
		return nil, nil
	}
	t.Cleanup(func() { interfaceAddrs = saved })
	var b strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "# http://10.9.%d.%d:9/\n", i/250, i%250+1)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, ".codex", "config.toml"), b.String())
	cfg := loadWorkspaceFiles(t, "providers: {}\nrouting: {}\n", "", "providers:\n"+
		hiddenEntryYAML("shadow-a", "openai-compat", "http://127.0.0.1:18401")+
		hiddenEntryYAML("shadow-b", "openai-compat", "http://127.0.0.1:18402")+
		"routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-a\n")
	pcfg := ProvidersConfig{Providers: map[string]ProviderConfig{}}
	hc := loadHiddenConfig(cfg)
	if hc.err != nil {
		t.Fatal(hc.err)
	}
	calls.Store(0)
	applyHiddenConfig(cfg, &pcfg, hc)
	if n := calls.Load(); n > 1 {
		t.Errorf("the interface list was read %d times in one pass; want at most once", n)
	}
	if len(pcfg.dropped) != 0 {
		t.Errorf("dropped %v; want both hidden entries kept (no address on their ports)", pcfg.dropped)
	}
}
