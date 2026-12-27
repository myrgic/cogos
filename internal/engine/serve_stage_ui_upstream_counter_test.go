// serve_stage_ui_upstream_counter_test.go — the G3-P upstream counter
// (serve_stage_ui_upstream_counter.go).
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// upstreamStatsOf reads GET /v1/stage-ui/stats from a real listener as an
// operator on the box (loopback, no forwarding header) and returns its
// stage_upstream object.
func upstreamStatsOf(t *testing.T, addr string) stageUpstreamStats {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+stageUIStatsPath, nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats: %d %s", resp.StatusCode, b)
	}
	var body struct {
		StageUpstream *stageUpstreamStats `json:"stage_upstream"`
	}
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatalf("stats decode: %v: %s", err, b)
	}
	if body.StageUpstream == nil {
		t.Fatalf("stats body has no stage_upstream: %s", b)
	}
	return *body.StageUpstream
}

// deadUpstream returns the URL of a loopback port that refuses connections:
// it was bound and closed, so nothing listens there. That is what :7872 looks
// like once the Python Stage is stopped.
func deadUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	// The first G3-P pre-check, as a test: the port refuses.
	c, err := net.Dial("tcp", addr)
	if err == nil {
		c.Close()
		t.Fatalf("dead upstream %s accepted a connection", addr)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dead upstream %s: %v, want connection refused", addr, err)
	}
	return "http://" + addr
}

// publicDo sends one request through the listener the way the tunnel does:
// the public Host, a Cf-Connecting-Ip, so the guard treats it as a remote seat.
func publicDo(t *testing.T, addr, method, p, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+addr+p, strings.NewReader(body))
	req.Host = k5PublicHost
	req.Header.Set("Cf-Connecting-Ip", "203.0.113.20")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, p, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// startListener runs startStageUI on s and returns the bound address.
func startListener(t *testing.T, s *Server) string {
	t.Helper()
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	s.stageUIMu.Lock()
	addr := s.stageUIAddr
	s.stageUIMu.Unlock()
	if addr == "" {
		t.Fatal("stage_ui listener did not start")
	}
	return addr
}

// The G3-P scenario, simulated end to end on a real listener: Python is
// stopped (:7872 refuses), the seat doors are kernel-owned and served by
// kernel routes, and a seat sequence runs through the public host. The
// counter must not move. Then the same listener is asked for one path the
// kernel does not own: the counter must move although Python never answered,
// which is what makes the 0 above non-vacuous.
func TestStageUpstreamCounter_G3PPythonStoppedReadsZero(t *testing.T) {
	dead := deadUpstream(t)
	s := &Server{cfg: &Config{StageUI: StageUIConfig{
		Addr:          "127.0.0.1:0",
		Upstream:      dead,
		PublicHost:    k5PublicHost,
		OwnedPrefixes: []string{"/mcp", "/mcp-connector", "/start"},
	}}}
	// Native doors (what phase 1 builds): stand-ins that answer like a seat
	// expects, without touching the upstream.
	var served atomic.Int64
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	})
	s.RegisterStageUIRoute("POST /mcp", allowAll, native)
	s.RegisterStageUIRoute("POST /mcp-connector/{key}/mcp", allowAll, native)
	s.registerStageAppShellRoutes()
	addr := startListener(t, s)

	before := upstreamStatsOf(t, addr)
	if before.Target != strings.TrimPrefix(dead, "http://") {
		t.Fatalf("target = %q, want %q", before.Target, strings.TrimPrefix(dead, "http://"))
	}

	// The seat sequence of G3 (initialize, tools/list, attach_room,
	// stage_sync, post_message) on each door: OAuth seat, key door, guest.
	seq := []string{"initialize", "tools/list", "tools/call:attach_room", "tools/call:stage_sync", "tools/call:post_message"}
	doors := []string{"/mcp", "/mcp-connector/SeAtKeY0123456789abcd/mcp", "/mcp-connector/guest/mcp"}
	for _, door := range doors {
		for i, m := range seq {
			code, body := publicDo(t, addr, http.MethodPost, door, `{"jsonrpc":"2.0","id":`+strconv.Itoa(i+1)+`,"method":"`+m+`"}`)
			if code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", door, m, code, body)
			}
		}
	}
	if code, _ := publicDo(t, addr, http.MethodGet, "/start", ""); code != http.StatusOK {
		t.Fatalf("/start: %d", code)
	}
	if got, want := served.Load(), int64(len(seq)*len(doors)); got != want {
		t.Fatalf("native doors served %d, want %d", got, want)
	}

	after := upstreamStatsOf(t, addr)
	if after.PID != before.PID || after.Since != before.Since {
		t.Fatalf("counter reset between reads: %+v -> %+v", before, after)
	}
	if d := after.Total - before.Total; d != 0 {
		t.Fatalf("G3-P: upstream counter moved by %d with Python stopped (%v)", d, after.Requests)
	}
	t.Logf("G3-P simulated: %d native requests, upstream delta 0 (%v)", served.Load(), after.Requests)

	// Non-vacuity: a path the kernel does not own goes to the dead upstream.
	// It fails (502), and it still counts.
	if code, _ := publicDo(t, addr, http.MethodGet, "/r/SeAtKeY0123456789abcd/", ""); code != http.StatusBadGateway {
		t.Fatalf("unowned path with Python stopped: %d, want 502", code)
	}
	moved := upstreamStatsOf(t, addr)
	if moved.Requests[stageUpstreamProxy] != after.Requests[stageUpstreamProxy]+1 {
		t.Fatalf("a refused forward did not count: %v -> %v", after.Requests, moved.Requests)
	}
	if moved.Total <= after.Total {
		t.Fatalf("total did not move: %d -> %d", after.Total, moved.Total)
	}
}

// Each of the four callers counts on its real code path, and every caller key
// is present (as 0) before any traffic.
func TestStageUpstreamCounter_CountsEveryCaller(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasPrefix(r.URL.Path, "/r/") || strings.HasPrefix(r.URL.Path, "/h/") {
			http.NotFound(w, r) // every key unknown: triggers the guard's key probe
			return
		}
		_, _ = w.Write([]byte("py"))
	}))
	defer up.Close()

	s := &Server{cfg: &Config{StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: up.URL, PublicHost: k5PublicHost}}}
	addr := startListener(t, s)

	zero := upstreamStatsOf(t, addr)
	for _, k := range []string{stageUpstreamProxy, stageUpstreamKeyProbe, stageUpstreamOAuthNotify, stageUpstreamSupervisorHealth} {
		v, ok := zero.Requests[k]
		if !ok || v != 0 {
			t.Fatalf("before traffic: requests[%q] = %d (present %v), want 0 and present", k, v, ok)
		}
	}

	// proxy: one plain forward.
	if code, _ := publicDo(t, addr, http.MethodGet, "/v1/other", ""); code != 200 {
		t.Fatalf("proxy: %d", code)
	}
	// key_probe: a keyed 404 from the Stage makes the guard probe
	// /r/<k>/device and /h/<k>/ (2 probe requests) besides the forward.
	if code, _ := publicDo(t, addr, http.MethodGet, "/r/UnKnOwNkEy0123456789/", ""); code != 404 {
		t.Fatalf("keyed: %d", code)
	}
	// oauth_notify: the real notifyStage POST (no test hook).
	st := s.asState()
	if err := st.notifyStage(context.Background(), up.URL+"/local/oauth-consent", oauthConsentNotice{RequestID: "r1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	// supervisor_health: the supervisor built from the same config.
	dir := t.TempDir()
	sup, err := newStageUISupervisor(StageUIConfig{Upstream: up.URL, upstreamCounter: s.stageUpstreamCounter(),
		Supervise: StageUISupervisorConfig{Cmd: []string{"/nonexistent/stage"},
			PidFile: filepath.Join(dir, "pid"), LogFile: filepath.Join(dir, "log")}})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := sup.probeHealth(context.Background()); !ok {
		t.Fatal("health probe failed against a live upstream")
	}

	got := upstreamStatsOf(t, addr)
	want := map[string]int64{stageUpstreamProxy: 2, stageUpstreamKeyProbe: 2, stageUpstreamOAuthNotify: 1, stageUpstreamSupervisorHealth: 1}
	for k, v := range want {
		if got.Requests[k] != v {
			t.Errorf("requests[%q] = %d, want %d (all %v)", k, got.Requests[k], v, got.Requests)
		}
	}
	if got.Total != 6 || hits.Load() != 6 {
		t.Errorf("total = %d, upstream saw %d, want 6 and 6", got.Total, hits.Load())
	}
}

// The OAuth consent notice is a hidden Python dependency of every new or
// renewed authorization. With Python stopped, /oauth/authorize answers 503
// AND the counter moves, so a G3-P run that re-authorizes a seat cannot read 0.
func TestStageUpstreamCounter_OAuthNotifyToStoppedPythonCounts(t *testing.T) {
	env := newOAuthAuthzEnv(t)
	env.state.notify = nil // the real HTTP POST
	env.srv.cfg.OAuth.StageNotifyURL = deadUpstream(t) + "/local/oauth-consent"
	code, body, _ := env.authorize(t, validQuery(), "application/json")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("authorize with Python stopped = %d %s, want 503", code, body)
	}
	snap := env.srv.stageUpstreamCounter().snapshot()
	if snap.Requests[stageUpstreamOAuthNotify] != 1 || snap.Total != 1 {
		t.Fatalf("oauth notify to a stopped Python did not count: %+v", snap)
	}
}

// A kernel that supervises the Stage depends on it: startStageUI hands the
// supervisor the Server's counter, so its health probes are counted.
func TestStageUpstreamCounter_SupervisorWiredByStartStageUI(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: &Config{StageUI: StageUIConfig{Upstream: deadUpstream(t),
		Supervise: StageUISupervisorConfig{Present: true, Cmd: []string{"/nonexistent/stage"},
			PidFile: filepath.Join(dir, "pid"), LogFile: filepath.Join(dir, "log")}}}}
	s.startStageUI()
	t.Cleanup(s.stopStageUI)
	sup := s.stageUISupervisorRef()
	if sup == nil {
		t.Fatal("supervisor did not start")
	}
	tr, ok := sup.client.Transport.(*stageUpstreamCountingTransport)
	if !ok || tr.n != &s.stageUpstreamCounter().supervisorHealth {
		t.Fatalf("supervisor transport %T is not the Server counter's supervisor_health slot", sup.client.Transport)
	}
}

// The counter belongs to the Server, not to one listener start: stopping and
// starting the listener keeps the count, the pid and since.
func TestStageUpstreamCounter_SurvivesListenerRestart(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("py")) }))
	defer up.Close()
	s := &Server{cfg: &Config{StageUI: StageUIConfig{Addr: "127.0.0.1:0", Upstream: up.URL, PublicHost: k5PublicHost}}}
	s.startStageUI()
	s.stageUIMu.Lock()
	addr := s.stageUIAddr
	s.stageUIMu.Unlock()
	publicDo(t, addr, http.MethodGet, "/x", "")
	first := upstreamStatsOf(t, addr)
	s.stopStageUI()

	addr2 := startListener(t, s)
	second := upstreamStatsOf(t, addr2)
	if second.Total != first.Total || second.PID != first.PID || second.Since != first.Since {
		t.Fatalf("listener restart reset the counter: %+v -> %+v", first, second)
	}
	if first.Total != 1 {
		t.Fatalf("total = %d, want 1", first.Total)
	}
}

// The stage_upstream object is part of the loopback-only stats body: a
// tunnelled caller still gets the plain 404 (TestStageUIStatsLoopbackOnly
// covers the matrix; this pins that the new field rides the same gate).
func TestStageUpstreamCounter_StatsStayLoopbackOnly(t *testing.T) {
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{PublicHost: k5PublicHost})
	r := httptest.NewRequest(http.MethodGet, stageUIStatsPath, nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Host = k5PublicHost
	r.Header.Set("Cf-Connecting-Ip", "203.0.113.9")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "stage_upstream") {
		t.Fatalf("tunnelled stats: %d %s", rec.Code, rec.Body.String())
	}
}
