// serve_stage_ui_listeners_round2_test.go — review round 1 of #793: the
// kernel-wide G3-P reading, per-entry decode isolation, entry key-shadow
// stats, the supervisor route on an entry, addr collisions, OAuth notify
// through a real listener, and a Python stub that fails on any hit.
package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// kernelOf reads stage_upstream.kernel from a listener's stats.
func kernelOf(t *testing.T, addr string) *stageUpstreamKernelStats {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+stageUIStatsPath, nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		StageUpstream *stageUpstreamStats `json:"stage_upstream"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.StageUpstream == nil {
		t.Fatalf("stats decode: %v", err)
	}
	return body.StageUpstream.Kernel
}

// M1: an entry that proxies to Python moves kernel.total on EVERY listener's
// body (including the primary's) while the primary's own proxy count stays,
// and a single-listener kernel has no kernel field at all.
func TestStageUIListeners_KernelWideG3PReading(t *testing.T) {
	py, _ := stubUpstream(t, "python")

	single := &Server{cfg: &Config{StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL}}}
	a := startListener(t, single)
	if k := kernelOf(t, a); k != nil {
		t.Fatalf("single-listener body grew a kernel field: %+v", k)
	}
	single.stopStageUI()

	s := &Server{cfg: &Config{
		StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: k5PublicHost},
		StageUIListeners: []StageUIListenerConfig{
			{Name: "to-python", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: nextHost}},
			{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: nextHost}},
		},
	}}
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	s.stageUIMu.Lock()
	primary := s.stageUIAddr
	s.stageUIMu.Unlock()
	toPy, next := s.stageUIListenerAddr("to-python"), s.stageUIListenerAddr("stage-next")

	k0 := kernelOf(t, primary)
	if k0 == nil || k0.Total != 0 || len(k0.ByListener) != 3 {
		t.Fatalf("kernel reading before traffic: %+v", k0)
	}
	for i := 0; i < 4; i++ {
		if code, _ := hostDo(t, toPy, nextHost, http.MethodGet, "/v1/other", ""); code != 200 {
			t.Fatalf("to-python: %d", code)
		}
	}
	for _, addr := range []string{primary, toPy, next} {
		k := kernelOf(t, addr)
		if k == nil || k.Total != 4 || k.ByListener["to-python"] != 4 || k.ByListener[stageUIPrimaryListenerName] != 0 || k.ByListener["stage-next"] != 0 {
			t.Fatalf("kernel reading on %s after 4 dials by to-python: %+v", addr, k)
		}
	}
	if p := upstreamStatsOf(t, primary); p.Requests[stageUpstreamProxy] != 0 {
		t.Fatalf("primary's own proxy moved: %v", p.Requests)
	}
	// A stopped entry's dials stay in the kernel reading.
	s.stopStageUIListener("to-python")
	if k := kernelOf(t, primary); k.Total != 4 {
		t.Fatalf("kernel reading after stopping to-python: %+v", k)
	}
}

// S1: a malformed entry is refused alone; the rest of kernel.yaml (the
// primary stage_ui block, other entries) still loads.
func TestStageUIListeners_DecodeErrorIsolated(t *testing.T) {
	load := func(y string) *Config {
		t.Helper()
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".cog", "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".cog", "config", "kernel.yaml"), []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(ws, 0)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load("stage_ui:\n  addr: 127.0.0.1:7873\n" +
		"stage_ui_listeners:\n" +
		"  - name: bad-scalar\n    addr: 127.0.0.1:7875\n    upstream: none\n    owned_prefixes: /mcp\n" +
		"  - name: typo\n    addr: 127.0.0.1:7876\n    upsteam: none\n" +
		"  - name: good\n    addr: 127.0.0.1:7874\n    upstream: none\n")
	if cfg.StageUI.Addr != "127.0.0.1:7873" {
		t.Fatalf("a bad entry dropped the primary block: %+v", cfg.StageUI)
	}
	if len(cfg.StageUIListeners) != 3 {
		t.Fatalf("entries: %+v", cfg.StageUIListeners)
	}
	for i, want := range []string{"bad-scalar", "typo"} {
		e := cfg.StageUIListeners[i]
		if e.Name != want || e.DecodeErr == nil || validateStageUIListener(e) == nil {
			t.Errorf("entry %d: %+v, want %s refused with a decode error", i, e, want)
		}
	}
	if g := cfg.StageUIListeners[2]; g.DecodeErr != nil || validateStageUIListener(g) != nil {
		t.Fatalf("good entry refused: %+v", g)
	}
	notList := load("stage_ui:\n  addr: 127.0.0.1:7873\nstage_ui_listeners:\n  name: x\n")
	if notList.StageUI.Addr != "127.0.0.1:7873" || len(notList.StageUIListeners) != 1 || notList.StageUIListeners[0].DecodeErr == nil {
		t.Fatalf("a non-list stage_ui_listeners: primary %+v entries %+v", notList.StageUI, notList.StageUIListeners)
	}
}

// S2: GET /v1/stage/keys/shadow carries each entry's own connector counters;
// S4: /v1/stage-ui/supervisor on an entry is loopback-operator only;
// S5: an entry on the primary's (or an earlier entry's) addr is refused;
// NIT 3: "primary" is a reserved name.
func TestStageUIListeners_EntryStatsSupervisorAddrsAndNames(t *testing.T) {
	srv := newTestServer(t)
	srv.cfg.StageUI = StageUIConfig{Addr: "127.0.0.1:47873", Upstream: deadUpstream(t)}
	srv.cfg.StageUIListeners = []StageUIListenerConfig{
		{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: nextHost, ConnectorAuth: "enforce"}},
		{Name: "clash-primary", UpstreamSet: true, StageUI: StageUIConfig{Addr: "localhost:47873", Upstream: StageUIUpstreamNone}},
		{Name: "primary", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone}},
	}
	srv.startStageUI()
	t.Cleanup(srv.stopStageUI)
	if names := srv.stageUIListenerNames(); len(names) != 1 || names[0] != "stage-next" {
		t.Fatalf("running entries %v, want [stage-next] (addr clash and reserved name refused)", names)
	}
	next := srv.stageUIListenerAddr("stage-next")

	// An unknown connector key, refused at stage-next's edge.
	req, _ := http.NewRequest(http.MethodPost, "http://"+next+"/mcp-connector/NoSuChKeY000000000000/mcp", strings.NewReader("{}"))
	req.Host = nextHost
	req.Header.Set("Cf-Connecting-Ip", "203.0.113.40")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	rec := httptest.NewRecorder()
	srv.handleKeyShadowStats(rec, httptest.NewRequest(http.MethodGet, "/v1/stage/keys/shadow", nil))
	var out KeyShadowStats
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("shadow stats: %v %s", err, rec.Body.String())
	}
	ls, ok := out.Listeners["stage-next"]
	if !ok || ls.Connector == nil {
		t.Fatalf("shadow stats has no stage-next connector counters: %s", rec.Body.String())
	}
	if out.Connector != nil {
		t.Fatalf("primary (connector_auth off) gained connector counters: %s", rec.Body.String())
	}

	// Supervisor status: 404 on stage-next's public host, served to the
	// operator on the box.
	if code, body := hostDo(t, next, nextHost, http.MethodGet, stageUISupervisorPath, ""); code != 404 || body != "not found" {
		t.Fatalf("supervisor via stage-next's public host: %d %q, want 404", code, body)
	}
	lreq, _ := http.NewRequest(http.MethodGet, "http://"+next+stageUISupervisorPath, nil)
	lreq.Host = "localhost"
	lresp, err := http.DefaultClient.Do(lreq)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(lresp.Body)
	lresp.Body.Close()
	if lresp.StatusCode != 200 || !strings.Contains(string(b), "enabled") {
		t.Fatalf("supervisor to the loopback operator: %d %s", lresp.StatusCode, b)
	}
}

// S6: the shared oauth_notify through a REAL listener. /oauth/authorize on a
// proxying entry sends the consent notice (shared count +1 on every body);
// the same request on the none entry answers 404 and moves nothing.
// S7: the Python stub fails the test on any hit except the one the control
// step makes on purpose.
func TestStageUIListeners_OAuthNotifyThroughListenersAndStrictPython(t *testing.T) {
	env := newOAuthAuthzEnv(t)
	var allowPy atomic.Bool
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowPy.Load() {
			t.Errorf("Python stub hit while it must be untouched: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte("python"))
	}))
	t.Cleanup(py.Close)
	var notified atomic.Int64
	env.state.notify = nil // the real HTTP POST, to a stub that counts
	notify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notified.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(notify.Close)
	env.srv.cfg.OAuth.StageNotifyURL = notify.URL + "/local/oauth-consent"
	env.srv.cfg.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: k5PublicHost}
	env.srv.cfg.StageUIListeners = []StageUIListenerConfig{
		{Name: "alt", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: nextHost}},
		{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: nextHost}},
	}
	env.srv.startStageUI()
	t.Cleanup(env.srv.stopStageUI)
	env.srv.stageUIMu.Lock()
	primary := env.srv.stageUIAddr
	env.srv.stageUIMu.Unlock()
	alt, next := env.srv.stageUIListenerAddr("alt"), env.srv.stageUIListenerAddr("stage-next")
	authorize := func(addr string) int {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+oauthAuthorizePath+"?"+validQuery().Encode(), nil)
		req.Host = nextHost
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := authorize(next); code != 404 {
		t.Fatalf("/oauth/authorize on stage-next: %d, want 404", code)
	}
	if notified.Load() != 0 || upstreamStatsOf(t, next).Requests[stageUpstreamOAuthNotify] != 0 {
		t.Fatalf("stage-next sent a consent notice")
	}
	if code := authorize(alt); code == 404 {
		t.Fatalf("/oauth/authorize on alt: 404; the control must reach the handler")
	}
	if notified.Load() != 1 {
		t.Fatalf("alt: consent notices %d, want 1", notified.Load())
	}
	for _, addr := range []string{primary, alt, next} {
		if n := upstreamStatsOf(t, addr).Requests[stageUpstreamOAuthNotify]; n != 1 {
			t.Fatalf("shared oauth_notify on %s = %d, want 1", addr, n)
		}
	}
	if k := kernelOf(t, next); k.Total != 1 || k.Shared[stageUpstreamOAuthNotify] != 1 {
		t.Fatalf("kernel reading: %+v, want total 1 (the notice, counted once)", k)
	}
	// Strict-Python control: only now may the stub be hit, through alt.
	allowPy.Store(true)
	if code, body := hostDo(t, alt, nextHost, http.MethodGet, "/v1/other", ""); code != 200 || body != "python" {
		t.Fatalf("control proxy through alt: %d %q", code, body)
	}
}
