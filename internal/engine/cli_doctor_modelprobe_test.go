//go:build !windows

package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctorModelProbes_DefaultIsUnknownWithFlag(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "x", "true")
	g := &DoctorGroup{Name: "t"}
	doctorModelProbes(g, t.TempDir(), DoctorOptions{host: newFakeProc(t).host(home)})
	c := groupCheck(g, "model probe")
	if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "--live") || !strings.Contains(c.Detail, "claude-opus-5-5") {
		t.Fatalf("got %s", allDetail(g))
	}
}

func TestDoctorModelProbes_LiveReportsPerModelRefusal(t *testing.T) {
	var seen []string
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // catalog unavailable: compiled alias table is used
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		auth = r.Header.Get("Authorization")
		seen = append(seen, req.Model)
		if req.MaxTokens != 1 {
			t.Errorf("max_tokens = %d", req.MaxTokens)
		}
		if req.Model == "claude-opus-5-5" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"model_not_supported","message":"Claude Code 2.1.74 does not support this model; version 2.1.280 or newer is required"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "x", "true")
	grant := home + "/node-root-grant"
	writeFileMode(t, grant, secretCanary+"\n", 0o600)
	opts := DoctorOptions{Live: true, host: newFakeProc(t).host(home), kernelEndpoint: srv.URL, grantPath: grant}

	g := &DoctorGroup{Name: "t"}
	doctorModelProbes(g, t.TempDir(), opts)
	d := allDetail(g)
	if auth != "Bearer "+secretCanary {
		t.Errorf("probe did not authenticate")
	}
	if strings.Contains(d, secretCanary) {
		t.Fatalf("leak:\n%s", d)
	}
	bad := groupCheck(g, "model probe: claude-opus-5-5")
	if bad == nil || bad.Status != StatusFail || !strings.Contains(bad.Detail, "model_not_supported") || !strings.Contains(bad.Detail, "2.1.280") || !strings.Contains(bad.Detail, "hermes profile cog model.default") {
		t.Fatalf("got:\n%s", d)
	}
	if ok := groupCheck(g, "model probe: claude-sonnet-5"); ok == nil || ok.Status != StatusOK {
		t.Fatalf("alias target should be OK:\n%s", d)
	}
}

func TestDoctorModelProbes_CapNamesSkipped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var env strings.Builder
	for i := 0; i < modelProbeCap+3; i++ {
		env.WriteString("STAGE_MODEL_X" + string(rune('A'+i)) + "=m" + string(rune('a'+i)) + "\n")
	}
	t.Setenv("STAGE_STATE", home+"/stage")
	writeFileMode(t, home+"/stage/stage.env", env.String(), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	grant := home + "/g"
	writeFileMode(t, grant, "tok", 0o600)
	g := &DoctorGroup{Name: "t"}
	doctorModelProbes(g, t.TempDir(), DoctorOptions{Live: true, host: newFakeProc(t).host(home), kernelEndpoint: srv.URL, grantPath: grant})
	sk := groupCheck(g, "model probe: skipped")
	if sk == nil || !strings.Contains(sk.Detail, "not probed") {
		t.Fatalf("want skipped note:\n%s", allDetail(g))
	}
}

func TestConfiguredProbeModels_StageRoomsJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := t.TempDir()
	t.Setenv("STAGE_STATE", state)
	writeFileMode(t, filepath.Join(state, "stage.env"), "STAGE_VOICE=x\n", 0o644)
	writeFileMode(t, filepath.Join(state, "rooms.json"), `{"rooms":[
		{"id":"a","prefs":{"model":"claude-opus-5-5","model_catalog_choice":"custom:cogos:claude-fable-7"}},
		{"id":"b","prefs":{"model":"opus"},"messages":[{"model_id":"custom:cogos:claude-opus-5-5"}]},
		{"id":"c","model":"not-a-pref"}]}`, 0o644)

	models, notes := configuredProbeModels(t.TempDir(), DoctorOptions{host: newFakeProc(t).host(home)}, nil)
	got := map[string]string{}
	for _, m := range models {
		got[m.id] = strings.Join(m.sources, ";")
	}
	for _, want := range []string{"claude-opus-5-5", "claude-fable-7", "claude-opus-4-8"} {
		if !strings.Contains(got[want], "rooms.json") {
			t.Errorf("model %q not found from rooms.json: %v", want, got)
		}
	}
	if _, bad := got["not-a-pref"]; bad {
		t.Errorf("model outside prefs must not be picked up")
	}
	if !strings.Contains(strings.Join(notes, "|"), "kernel's own default model") {
		t.Errorf("unscanned kernel sources not named: %v", notes)
	}
}

func TestDoctorModelProbes_DefaultRunNamesUnscannedSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STAGE_STATE", "")
	g := &DoctorGroup{Name: "t"}
	doctorModelProbes(g, t.TempDir(), DoctorOptions{host: newFakeProc(t).host(home)})
	c := groupCheck(g, "model probe")
	if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "Not scanned") || !strings.Contains(c.Detail, "rooms.json") {
		t.Fatalf("got %s", allDetail(g))
	}
}

func TestClassifyProbeFailure_RealKernelEnvelope(t *testing.T) {
	// serve.go wraps every upstream failure as HTTP 500 / server_error / null code.
	refused := `{"error":{"type":"server_error","code":null,"message":"claude-oauth: status 400: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Claude Code 2.1.74 does not support this model; version 2.1.280 or newer is required\"}}"}}`
	st, d := classifyProbeFailure(500, []byte(refused))
	if st != StatusFail || !strings.Contains(d, "HTTP 400") || !strings.Contains(d, "invalid_request_error") || !strings.Contains(d, "2.1.280 or newer") {
		t.Fatalf("provider 4xx should be a refusal: %s %s", st, d)
	}
	transient := `{"error":{"type":"server_error","code":null,"message":"claude-oauth: status 529: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}"}}`
	if st, d := classifyProbeFailure(500, []byte(transient)); st != StatusUnknown || !strings.Contains(d, "overloaded_error") {
		t.Fatalf("provider 5xx is inconclusive: %s %s", st, d)
	}
	if st, _ := classifyProbeFailure(500, []byte(`{"error":{"type":"server_error","message":"context deadline exceeded"}}`)); st != StatusUnknown {
		t.Fatalf("kernel 500 without provider status is inconclusive, got %s", st)
	}
	if st, _ := classifyProbeFailure(429, []byte(`{}`)); st != StatusUnknown {
		t.Fatalf("429 is inconclusive, got %s", st)
	}
}

func TestRoomModelsFromJSON_CurrentPrefsOnlyAndOpencodeApart(t *testing.T) {
	models, outside := roomModelsFromJSON([]byte(`{"rooms":[
		{"id":"a","prefs":{"model":"codex/gpt-6-luna"},
		 "board":[{"state":"done","runtime":"opencode","model_id":"opencode/deepseek-v4.1-flash-free"}],
		 "work_queue":[{"model_id":"claude-history-only"}]},
		{"id":"b","prefs":{"model":"opencode/x-free","model_catalog_choice":"custom:cogos:claude-fable-7"}}]}`))
	if strings.Join(models, ",") != "codex/gpt-6-luna,claude-fable-7" {
		t.Fatalf("models = %v", models)
	}
	if strings.Join(outside, ",") != "opencode/x-free" {
		t.Fatalf("outside = %v", outside)
	}
}

func TestConfiguredProbeModels_HermesProviderRoutingAndLiveAliases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STAGE_STATE", "")
	for name, model := range map[string]string{
		"viakernel": "{default: m-kernel, provider: cogos}",
		"direct":    "{default: m-direct, provider: openrouter}",
		"localurl":  "{default: m-local, base_url: 'http://127.0.0.1:6931/v1'}",
		"otherport": "{default: m-other, base_url: 'http://127.0.0.1:6932/v1'}",
	} {
		writeFileMode(t, filepath.Join(home, ".hermes", "profiles", name, "config.yaml"), "model: "+model+"\n", 0o600)
	}
	models, notes := configuredProbeModels(t.TempDir(), DoctorOptions{host: newFakeProc(t).host(home)}, []string{"foreground", "sonnet", "claude-sonnet-5", "something-else"})
	got := map[string]bool{}
	for _, m := range models {
		got[m.id] = true
	}
	for _, want := range []string{"m-kernel", "m-local", "foreground", "sonnet"} {
		if !got[want] {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	for _, bad := range []string{"m-direct", "m-other", "something-else"} {
		if got[bad] {
			t.Errorf("%q must not be probed", bad)
		}
	}
	n := strings.Join(notes, "|")
	if !strings.Contains(n, "m-direct") || !strings.Contains(n, "openrouter") || !strings.Contains(n, "m-other") {
		t.Errorf("unrouted not named: %s", n)
	}
	if strings.Contains(n, "aliases above come from this doctor binary") {
		t.Errorf("live catalog was supplied; compiled-table caveat must be gone: %s", n)
	}
}

func TestProbeOneModel_DeadlineIsNotUnreachable(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	old := modelProbeTimeout
	modelProbeTimeout = 50 * time.Millisecond
	defer func() { modelProbeTimeout = old }()
	if st, d := probeOneModel(srv.URL, "t", "m"); st != StatusUnknown || strings.Contains(d, "unreachable") || !strings.Contains(d, "no answer") {
		t.Fatalf("%s %s", st, d)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if st, d := probeOneModel(closed.URL, "t", "m"); st != StatusUnknown || !strings.Contains(d, "unreachable") {
		t.Fatalf("%s %s", st, d)
	}
}

func TestConfiguredProbeModels_LocalProbedAndUnprobedAliasesNamed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STAGE_STATE", "")
	models, notes := configuredProbeModels(t.TempDir(), DoctorOptions{host: newFakeProc(t).host(home)}, []string{"foreground", "local", "claude", "codex", "ollama", "kernel-agent"})
	got := map[string]bool{}
	for _, m := range models {
		got[m.id] = true
	}
	if !got["local"] || got["claude"] || got["codex"] {
		t.Errorf("probe set wrong: %v", got)
	}
	n := strings.Join(notes, "|")
	for _, want := range []string{"claude", "codex", "kernel-agent", "ollama", "not probed"} {
		if !strings.Contains(n, want) {
			t.Errorf("coverage line missing %q: %s", want, n)
		}
	}
}

// R3-F4: the real /v1/models lists only foreground/deliberation/local; the
// kernel-accepted aliases must still be probed/named.
func TestConfiguredProbeModels_RealShapedCatalog(t *testing.T) {
	models, notes := configuredProbeModels(t.TempDir(), DoctorOptions{host: newFakeProc(t).host(t.TempDir())},
		[]string{"foreground", "deliberation", "local", "claude-sonnet-5", "openrouter/x"})
	got := map[string]bool{}
	for _, m := range models {
		got[m.id] = true
	}
	for _, want := range []string{"haiku", "sonnet", "opus", "fable", "foreground"} {
		if !got[want] {
			t.Errorf("alias %q not probed: %v", want, got)
		}
	}
	n := strings.Join(notes, "|")
	for _, a := range []string{"claude", "codex", "kernel-agent", "ollama"} {
		if !strings.Contains(n, a) {
			t.Errorf("unprobed alias %q not named: %s", a, n)
		}
	}
}

// The node-root grant must never leave this machine, whatever the workspace
// state file says, and must not follow a redirect.
func TestDoctorModelProbes_GrantOnlyGoesToLoopback(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STAGE_STATE", "")
	old := probeClient.Transport
	t.Cleanup(func() { probeClient.Transport = old })
	var hosts []string
	probeClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		return nil, errors.New("no network in this test")
	})
	for _, ep := range []string{"http://192.0.2.7:6931", "http://kernel.example.test:6931", "http://127.0.0.1.example.test:6931", "http://127.0.0.1:1@192.0.2.7:6931", "not a url", ""} {
		opts := DoctorOptions{Live: true, host: newFakeProc(t).host(home), kernelEndpoint: ep, grantPath: filepath.Join(home, "missing")}
		if ep == "" { // taken from the workspace's daemon state file
			if err := saveDaemonState(&DaemonState{Workspace: root, Endpoint: "http://192.0.2.7:6931"}); err != nil {
				t.Fatal(err)
			}
		}
		g := &DoctorGroup{Name: "t"}
		doctorModelProbes(g, root, opts)
		if len(g.Checks) != 1 || g.Checks[0].Status != StatusUnknown || !strings.Contains(g.Checks[0].Detail, "not a loopback") {
			t.Errorf("%q: got %s", ep, allDetail(g))
		}
	}
	if len(hosts) != 0 {
		t.Fatalf("doctor sent requests to %v", hosts)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeOneModel_RedirectNotFollowed(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if st, d := probeOneModel(srv.URL, secretCanary, "m"); st != StatusUnknown || !strings.Contains(d, "redirect") {
		t.Fatalf("got %s %s", st, d)
	}
	if followed {
		t.Fatal("the probe followed the redirect with the grant")
	}
}
