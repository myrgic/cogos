// serve_stage_ui_listeners_test.go — stage_ui_listeners, more than one
// stage_ui listener at a time (serve_stage_ui_listeners.go, amendment §5.11).
package engine

import (
	"context"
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

const nextHost = "stage-next.example.test"

// hostDo sends one request through a listener as a remote seat on host (a
// Cf-Connecting-Ip, so the guard treats it as tunnel traffic).
func hostDo(t *testing.T, addr, host, method, p, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+addr+p, strings.NewReader(body))
	req.Host = host
	req.Header.Set("Cf-Connecting-Ip", "203.0.113.30")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s on %s: %v", method, p, addr, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// routeStatsOf reads a real listener's GET /v1/stage-ui/stats route tallies.
func routeStatsOf(t *testing.T, addr string) stageUIRouteStats {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+stageUIStatsPath, nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer resp.Body.Close()
	var st stageUIRouteStats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("stats decode: %v", err)
	}
	return st
}

// startListenerNamed starts one entry and returns its bound address.
func startListenerNamed(t *testing.T, s *Server, name string) string {
	t.Helper()
	if err := s.startStageUIListener(name); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	addr := s.stageUIListenerAddr(name)
	if addr == "" {
		t.Fatalf("%s did not start", name)
	}
	return addr
}

func stubUpstream(t *testing.T, body string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasPrefix(r.URL.Path, "/r/") || strings.HasPrefix(r.URL.Path, "/h/") {
			http.NotFound(w, r) // every key unknown: the guard's key probe runs
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(up.Close)
	return up, &hits
}

// Two listeners at once: the primary stage_ui block proxying to Python
// (unchanged), a stage-next entry under upstream: none, and a third entry
// proxying to a different upstream. Each one's proxy and key_probe counts
// move only with its own traffic; oauth_notify and supervisor_health are the
// Server-wide numbers on every body; stopping and starting one leaves the
// others serving, and an entry's counter survives its own restart.
func TestStageUIListeners_SimultaneousAndIndependent(t *testing.T) {
	py, pyHits := stubUpstream(t, "python")
	alt, altHits := stubUpstream(t, "alt")
	s := &Server{cfg: &Config{
		StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: k5PublicHost},
		StageUIListeners: []StageUIListenerConfig{
			{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: nextHost}},
			{Name: "alt", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: alt.URL, PublicHost: nextHost}},
		},
	}}
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	s.stageUIMu.Lock()
	primary := s.stageUIAddr
	s.stageUIMu.Unlock()
	next, altAddr := s.stageUIListenerAddr("stage-next"), s.stageUIListenerAddr("alt")
	if primary == "" || next == "" || altAddr == "" {
		t.Fatalf("not all three listening: primary %q next %q alt %q", primary, next, altAddr)
	}

	// The primary's body has no listener/shared fields: unchanged shape.
	if p := upstreamStatsOf(t, primary); p.Listener != "" || p.Shared != nil {
		t.Fatalf("primary stage_upstream gained fields: %+v", p)
	}
	n0 := upstreamStatsOf(t, next)
	if n0.Listener != "stage-next" || len(n0.Shared) != 2 {
		t.Fatalf("stage-next stage_upstream: %+v, want listener stage-next and 2 shared callers", n0)
	}

	// Traffic on the primary: 1 forward + 1 keyed 404 (1 forward, 2 probes).
	if code, body := publicDo(t, primary, http.MethodGet, "/v1/other", ""); code != 200 || body != "python" {
		t.Fatalf("primary proxy: %d %q", code, body)
	}
	if code, _ := publicDo(t, primary, http.MethodGet, "/r/UnKnOwNkEy0123456789/", ""); code != 404 {
		t.Fatalf("primary keyed: %d", code)
	}
	// Traffic on stage-next: answered 404 natively, nothing proxied.
	for _, p := range []string{"/", "/r/UnKnOwNkEy0123456789/", "/mcp", "/v1/other"} {
		if code, body := hostDo(t, next, nextHost, http.MethodGet, p, ""); code != 404 || body != "not found" {
			t.Fatalf("stage-next %s: %d %q, want 404 not found", p, code, body)
		}
	}
	// Traffic on alt: 3 forwards to its own upstream.
	for i := 0; i < 3; i++ {
		if code, body := hostDo(t, altAddr, nextHost, http.MethodGet, "/v1/other", ""); code != 200 || body != "alt" {
			t.Fatalf("alt proxy: %d %q", code, body)
		}
	}
	// A shared caller: the real OAuth consent notice POST.
	if err := s.asState().notifyStage(context.Background(), py.URL+"/local/oauth-consent", oauthConsentNotice{RequestID: "r1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}

	pS, nS, aS := upstreamStatsOf(t, primary), upstreamStatsOf(t, next), upstreamStatsOf(t, altAddr)
	check := func(who string, got stageUpstreamStats, proxy, probe int64) {
		t.Helper()
		if got.Requests[stageUpstreamProxy] != proxy || got.Requests[stageUpstreamKeyProbe] != probe {
			t.Errorf("%s: proxy %d key_probe %d, want %d and %d (%v)", who, got.Requests[stageUpstreamProxy], got.Requests[stageUpstreamKeyProbe], proxy, probe, got.Requests)
		}
		if got.Requests[stageUpstreamOAuthNotify] != 1 {
			t.Errorf("%s: oauth_notify %d, want the shared 1", who, got.Requests[stageUpstreamOAuthNotify])
		}
	}
	check("primary", pS, 2, 2)
	check("stage-next", nS, 0, 0)
	check("alt", aS, 3, 0)
	if pyHits.Load() != 5 || altHits.Load() != 3 {
		t.Errorf("upstream hits: python %d (want 2 forwards + 2 probes + 1 notify), alt %d (want 3)", pyHits.Load(), altHits.Load())
	}
	if nS.Total != 1 {
		t.Errorf("stage-next total %d, want 1 (only the shared oauth_notify)", nS.Total)
	}
	// Route tallies are per listener too.
	if rt := routeStatsOf(t, next); len(rt.Upstream) != 0 || len(rt.NoUpstream) == 0 {
		t.Errorf("stage-next route tally: upstream %v no_upstream %v", rt.Upstream, rt.NoUpstream)
	}
	if rt := routeStatsOf(t, altAddr); rt.Upstream["/v1/other"] != 3 {
		t.Errorf("alt route tally: %v", rt.Upstream)
	}
	if rt := routeStatsOf(t, primary); rt.Upstream["/v1/other"] != 1 {
		t.Errorf("primary route tally: %v (alt's traffic must not show here)", rt.Upstream)
	}

	// Stop stage-next alone: the primary and alt keep serving.
	s.stopStageUIListener("stage-next")
	if _, err := http.Get("http://" + next + "/"); err == nil {
		t.Fatal("stage-next still accepts connections after its stop")
	}
	if code, _ := publicDo(t, primary, http.MethodGet, "/v1/other", ""); code != 200 {
		t.Fatalf("primary after stage-next stop: %d", code)
	}
	if code, _ := hostDo(t, altAddr, nextHost, http.MethodGet, "/v1/other", ""); code != 200 {
		t.Fatalf("alt after stage-next stop: %d", code)
	}
	// Start it again: its counter (pid, since, total) is kept.
	next2 := startListenerNamed(t, s, "stage-next")
	if n2 := upstreamStatsOf(t, next2); n2.Since != nS.Since || n2.PID != nS.PID || n2.Requests[stageUpstreamProxy] != 0 {
		t.Fatalf("stage-next restart: %+v -> %+v", nS, n2)
	}
	if err := s.startStageUIListener("stage-next"); err == nil {
		t.Fatal("starting a running entry twice did not refuse")
	}
	// Stop the primary alone: the entries keep serving.
	s.stopStageUIPrimary()
	if _, err := http.Get("http://" + primary + "/"); err == nil {
		t.Fatal("primary still accepts connections after its stop")
	}
	if code, _ := hostDo(t, next2, nextHost, http.MethodGet, "/", ""); code != 404 {
		t.Fatalf("stage-next after primary stop: %d", code)
	}
	if code, _ := hostDo(t, altAddr, nextHost, http.MethodGet, "/v1/other", ""); code != 200 {
		t.Fatalf("alt after primary stop: %d", code)
	}
	// And a full stop closes everything.
	s.stopStageUI()
	if names := s.stageUIListenerNames(); len(names) != 0 {
		t.Fatalf("after stopStageUI, still running: %v", names)
	}
}

// Dot's finding, as a test. Python is stopped (the primary's upstream
// refuses). The stage-next listener (upstream: none) serves the key doors:
// a room owner key and a member key read their room's board natively, a home
// key is refused without counting toward the lockout, an unknown key is
// refused, and the connector key door tells a held claude-web key from an
// unknown one. The guest connector door is proven ONLY at the credential
// level: the kernel has no native guest server, so the route here is one
// this test registers, whose authorizer is ShareLinkStore.ResolveConnector.
// stage-next's proxy and key_probe stay 0 throughout; the primary's proxy
// count then moves on one unowned request, so the 0 is not vacuous.
func TestStageUIListeners_PythonStoppedKeyDoorsOnNone(t *testing.T) {
	fx := newBoardJSONFixture(t, nil)
	s := fx.srv
	const guestKey = "gk_GUESTCONNECTORKEY00000777"
	for _, in := range []ShareLinkImport{
		{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web", Role: "owner",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(ckConnHome), Confessed: "pre-B0"},
		{Kind: ShareLinkKindConnector, Surface: "stage/guest/vroku", Actor: "vroku", Role: "guest",
			Scope: []string{"stage:connector"}, IntegrityHash: sha256Hex(guestKey), Confessed: "pre-B0"},
	} {
		if _, err := s.shareLinks.Import(in, ""); err != nil {
			t.Fatalf("import %s: %v", in.Surface, err)
		}
	}
	var keyDoor, guestDoor atomic.Int64
	native := func(n *atomic.Int64) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
		})
	}
	s.RegisterStageUIRoute("POST /mcp-connector/{key}/mcp", allowAll, native(&keyDoor))
	s.RegisterStageUIRoute("POST /mcp-connector/guest/mcp", func(w http.ResponseWriter, r *http.Request) bool {
		// Credential level only: the guest key is the X-Guest-Key header
		// stand-in here. No native guest tools/list exists in the kernel.
		if _, ok := s.shareLinks.ResolveConnector(r.Header.Get("X-Guest-Key")); !ok {
			writeStageKeyRefusal(w, false)
			return false
		}
		return true
	}, native(&guestDoor))

	s.cfg.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: deadUpstream(t), PublicHost: k5PublicHost}
	s.cfg.StageUIListeners = []StageUIListenerConfig{{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{
		Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: nextHost, ConnectorAuth: "enforce",
		OwnedPrefixes: []string{"/r/*/board.json", "/k/*/board.json", "/mcp-connector"},
		// With upstream: none the edge check has no default actor, as the
		// native key door has none (TestEdgeCheck_NoUpstreamFailsClosed).
		ConnectorActor: DefaultStageConnectorActor,
	}}}
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	s.stageUIMu.Lock()
	primary := s.stageUIAddr
	s.stageUIMu.Unlock()
	next := s.stageUIListenerAddr("stage-next")
	before := upstreamStatsOf(t, next)

	get := func(p string) (int, string) { return hostDo(t, next, nextHost, http.MethodGet, p, "") }
	if code, body := get("/r/" + boardOwnerKey + "/board.json"); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("room owner key: %d %q", code, body)
	}
	if code, body := get("/k/" + boardMemberKey + "/board.json"); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("member key: %d %q", code, body)
	}
	locks := s.stageGuardLockoutTable()
	missesOf := func(ip string) int {
		locks.mu.Lock()
		defer locks.mu.Unlock()
		return len(locks.fails[ip])
	}
	if code, _ := get("/r/" + boardHomeKey + "/board.json"); code != 404 {
		t.Fatalf("home key on a room route: %d, want 404", code)
	}
	if n := missesOf("203.0.113.30"); n != 0 {
		t.Fatalf("a home key counted %d lockout misses", n)
	}
	if code, _ := get("/r/NoSuChKeY000000000000/board.json"); code != 404 {
		t.Fatalf("unknown room key: %d, want 404", code)
	}
	// The miss lands on the shared table (stage-next's guard), which the
	// primary's guard reads too.
	if n := missesOf("203.0.113.30"); n != 1 {
		t.Fatalf("unknown key on stage-next: %d shared lockout misses, want 1", n)
	}
	s.stageUIMu.Lock()
	pg := s.stageUIGuard
	s.stageUIMu.Unlock()
	if _, misses := pg.snapshot(); misses["203.0.113.30"] != 1 {
		t.Fatalf("primary guard does not see stage-next's miss: %v", misses)
	}

	post := func(p string, hdr map[string]string) int {
		req, _ := http.NewRequest(http.MethodPost, "http://"+next+p, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Host = nextHost
		req.Header.Set("Cf-Connecting-Ip", "203.0.113.31")
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", p, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/mcp-connector/"+ckConnHome+"/mcp", nil); code != 200 || keyDoor.Load() != 1 {
		t.Fatalf("connector key door, held claude-web key: %d (served %d)", code, keyDoor.Load())
	}
	if code := post("/mcp-connector/NoSuChKeY000000000000/mcp", nil); code != http.StatusForbidden || keyDoor.Load() != 1 {
		t.Fatalf("connector key door, unknown key: %d (served %d), want 403 at the edge", code, keyDoor.Load())
	}
	if code := post("/mcp-connector/guest/mcp", map[string]string{"X-Guest-Key": guestKey}); code != 200 || guestDoor.Load() != 1 {
		t.Fatalf("guest door, live guest connector key (credential level): %d", code)
	}
	if code := post("/mcp-connector/guest/mcp", map[string]string{"X-Guest-Key": "gk_unknown"}); code != 404 || guestDoor.Load() != 1 {
		t.Fatalf("guest door, unknown guest key: %d", code)
	}

	after := upstreamStatsOf(t, next)
	if after.Requests[stageUpstreamProxy] != 0 || after.Requests[stageUpstreamKeyProbe] != 0 || after.Total != before.Total {
		t.Fatalf("stage-next dialled the upstream with Python stopped: %+v -> %+v", before, after)
	}
	if rt := routeStatsOf(t, next); len(rt.Upstream) != 0 {
		t.Fatalf("stage-next upstream tally: %v", rt.Upstream)
	}
	// Non-vacuity: the primary does dial the stopped Python, and counts it.
	p0 := upstreamStatsOf(t, primary).Requests[stageUpstreamProxy]
	if code, _ := publicDo(t, primary, http.MethodGet, "/v1/other", ""); code != http.StatusBadGateway {
		t.Fatalf("primary with Python stopped: %d, want 502", code)
	}
	if p1 := upstreamStatsOf(t, primary).Requests[stageUpstreamProxy]; p1 != p0+1 {
		t.Fatalf("primary proxy count %d -> %d, want +1", p0, p1)
	}
	if n := upstreamStatsOf(t, next).Requests[stageUpstreamProxy]; n != 0 {
		t.Fatalf("the primary's dial moved stage-next's proxy count to %d", n)
	}
}

// kernel.yaml: a file with no stage_ui_listeners loads exactly as before (no
// entries); the §5.11 shape loads; v3 overrides the top-level list.
func TestStageUIListeners_Config(t *testing.T) {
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
	single := load("stage_ui:\n  addr: 127.0.0.1:7873\n  public_host: stage.myrgic.com\n")
	if single.StageUIListeners != nil || single.StageUI.Addr != "127.0.0.1:7873" {
		t.Fatalf("single-listener file: listeners %v, primary %+v", single.StageUIListeners, single.StageUI)
	}
	cfg := load("stage_ui:\n  addr: 127.0.0.1:7873\n" +
		"stage_ui_listeners:\n  - name: stage-next\n    addr: 127.0.0.1:7874\n    public_host: stage-next.myrgic.com\n" +
		"    upstream: none\n    owned_prefixes: [/mcp, /mcp-connector]\n    connector_auth: enforce\n")
	if len(cfg.StageUIListeners) != 1 {
		t.Fatalf("listeners: %+v", cfg.StageUIListeners)
	}
	e := cfg.StageUIListeners[0]
	if e.Name != "stage-next" || !e.UpstreamSet || e.StageUI.Addr != "127.0.0.1:7874" || e.StageUI.Upstream != StageUIUpstreamNone ||
		e.StageUI.PublicHost != "stage-next.myrgic.com" || e.StageUI.ConnectorAuth != "enforce" || len(e.StageUI.OwnedPrefixes) != 2 {
		t.Fatalf("entry: %+v", e)
	}
	if cfg.StageUI.Addr != "127.0.0.1:7873" || cfg.StageUI.Upstream != "" {
		t.Fatalf("the list changed the primary: %+v", cfg.StageUI)
	}
	if err := validateStageUIListener(e); err != nil {
		t.Fatalf("§5.11 entry refused: %v", err)
	}
	v3 := load("stage_ui_listeners:\n  - name: a\n    addr: 127.0.0.1:1\n    upstream: none\n" +
		"v3:\n  stage_ui_listeners:\n    - name: b\n      addr: 127.0.0.1:2\n      upstream: none\n")
	if len(v3.StageUIListeners) != 1 || v3.StageUIListeners[0].Name != "b" {
		t.Fatalf("v3 override: %+v", v3.StageUIListeners)
	}
}

// Entry validation, and a bad entry never stops the others or the primary.
func TestStageUIListeners_ValidationAndIsolation(t *testing.T) {
	ok := StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone}
	cases := map[string]StageUIListenerConfig{
		"bad name":       {Name: "Stage Next", UpstreamSet: true, StageUI: ok},
		"no addr":        {Name: "a", UpstreamSet: true, StageUI: StageUIConfig{Upstream: StageUIUpstreamNone}},
		"not loopback":   {Name: "a", UpstreamSet: true, StageUI: StageUIConfig{Addr: "0.0.0.0:7874", Upstream: StageUIUpstreamNone}},
		"empty upstream": {Name: "a", StageUI: StageUIConfig{Addr: "127.0.0.1:0"}},
		"supervise": {Name: "a", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: "http://127.0.0.1:7872",
			Supervise: StageUISupervisorConfig{Present: true, Cmd: []string{"x"}, PidFile: "/p", LogFile: "/l"}}},
	}
	for name, e := range cases {
		if err := validateStageUIListener(e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	up, _ := stubUpstream(t, "python")
	s := &Server{cfg: &Config{
		StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: up.URL},
		StageUIListeners: []StageUIListenerConfig{
			cases["empty upstream"],
			{Name: "bad-owned", UpstreamSet: true, StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, OwnedPrefixes: []string{"nope"}}},
			{Name: "good", UpstreamSet: true, StageUI: ok},
			{Name: "good", UpstreamSet: true, StageUI: ok}, // duplicate: skipped
		},
	}}
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	if names := s.stageUIListenerNames(); len(names) != 1 || names[0] != "good" {
		t.Fatalf("running entries: %v, want [good]", names)
	}
	s.stageUIMu.Lock()
	primaryUp := s.stageUISrv != nil
	s.stageUIMu.Unlock()
	if !primaryUp {
		t.Fatal("bad entries stopped the primary listener")
	}
	if err := s.startStageUIListener("missing"); err == nil {
		t.Fatal("starting an unknown entry did not refuse")
	}
}
