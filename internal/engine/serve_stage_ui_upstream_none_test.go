// serve_stage_ui_upstream_none_test.go — stage_ui.upstream: none, the explicit
// no-upstream mode (amendment §5.11, review 7 MUST-FIX). An EMPTY upstream
// defaults to the Python Stage; none must mean no proxy at all.
//
// These tests are not parallel: TestStageUIUpstreamNone_NoProxyNoDial swaps
// http.DefaultTransport (what an httputil.ReverseProxy with no Transport, and
// probeKeyKnown's client, dial through) for a counting one.
package engine

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// countingRT counts every round trip and refuses it: under upstream: none no
// request may ever reach a transport.
type countingRT struct{ n atomic.Int64 }

func (c *countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrPermission}
}

// stageUIHandlerOf builds a listener handler and returns its concrete type.
func stageUIHandlerOf(t *testing.T, c StageUIConfig) *stageUIHandler {
	t.Helper()
	h, _, err := newStageUIHandlerG(c)
	if err != nil {
		t.Fatalf("newStageUIHandlerG(upstream %q): %v", c.Upstream, err)
	}
	sh, ok := h.(*stageUIHandler)
	if !ok {
		t.Fatalf("handler is %T, want *stageUIHandler", h)
	}
	return sh
}

// statsOf reads GET /v1/stage-ui/stats as raw JSON keys -> group -> count.
func statsOf(t *testing.T, h http.Handler) map[string]map[string]int64 {
	t.Helper()
	rec := ownedRequest(t, h, http.MethodGet, stageUIStatsPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats: got %d %q", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("stats decode: %v (%q)", err, rec.Body.String())
	}
	m := map[string]map[string]int64{}
	for k, v := range raw {
		if k == "stage_upstream" {
			continue // an object, read by stageUpstreamOf
		}
		var g map[string]int64
		if err := json.Unmarshal(v, &g); err != nil {
			t.Fatalf("stats %s decode: %v (%s)", k, err, v)
		}
		m[k] = g
	}
	return m
}

// stageUpstreamOf reads the G3-P counter (#786) from the stats body.
func stageUpstreamOf(t *testing.T, h http.Handler) stageUpstreamStats {
	t.Helper()
	rec := ownedRequest(t, h, http.MethodGet, stageUIStatsPath, nil)
	var body struct {
		StageUpstream *stageUpstreamStats `json:"stage_upstream"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.StageUpstream == nil {
		t.Fatalf("stats stage_upstream: err %v body %q", err, rec.Body.String())
	}
	return *body.StageUpstream
}

// The core proof. Two listeners side by side, as on the node: A is today's
// listener (an upstream, the stub Python Stage, which is live the whole time);
// B is upstream: none. Every request B is given answers a clean 404; B built
// no proxy and no target; no round trip reaches any transport; the stub sees
// no request and no TCP connection; B's upstream tally stays empty; and A's
// upstream tally does not move.
func TestStageUIUpstreamNone_NoProxyNoDial(t *testing.T) {
	var conns, hits atomic.Int64
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(ownedUpstreamBody))
	}))
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	up.Start()
	t.Cleanup(up.Close)

	a := stageUIHandlerOf(t, StageUIConfig{Upstream: up.URL})
	// Prime A with one proxied request so its tally is non-empty: "does not
	// move" is then a real comparison, not empty == empty.
	if rec := ownedRequest(t, a, http.MethodGet, "/v1/rooms", nil); rec.Body.String() != ownedUpstreamBody {
		t.Fatalf("A priming: got %d %q, want the stub", rec.Code, rec.Body.String())
	}
	aBefore := statsOf(t, a)["upstream"]
	aProxyBefore := stageUpstreamOf(t, a).Requests[stageUpstreamProxy]
	if aProxyBefore == 0 {
		t.Fatal("A's G3-P proxy counter did not count the priming request; the zero below would be vacuous")
	}
	hitsBefore, connsBefore := hits.Load(), conns.Load()

	// From here on, any dial through the default transport is counted.
	rt := &countingRT{}
	orig := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = orig })

	for _, up := range []string{"none", "NONE", " none "} {
		b := stageUIHandlerOf(t, StageUIConfig{Upstream: up, PublicHost: "stage-next.example.test"})
		if b.proxy != nil || b.target != nil {
			t.Fatalf("upstream %q: proxy %v target %v; want neither constructed", up, b.proxy, b.target)
		}
		// Over a real socket too, so nothing is special about the recorder.
		front := httptest.NewServer(b)
		client := &http.Client{Transport: &http.Transport{}} // not DefaultTransport
		for _, p := range []string{"/", "/r/somekey/", "/r/somekey/ws/pad", "/h/hk/", "/k/kk/x",
			"/mcp", "/mcp-connector/abc", "/local/dev/guard", "/local/rooms", "/v1/rooms",
			"/healthz", "/app-icons/orb.png", "/oauth/clients/dsh", "/.well-known/oauth-authorization-server"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				req, _ := http.NewRequest(method, front.URL+p, strings.NewReader(`{"ip": null}`)) // a body the guard's own /local/dev/guard check accepts
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", method, p, err)
				}
				var buf [64]byte
				n, _ := resp.Body.Read(buf[:])
				resp.Body.Close()
				if resp.StatusCode != http.StatusNotFound || string(buf[:n]) != "not found" {
					t.Errorf("upstream %q: %s %s: got %d %q, want 404 \"not found\"", up, method, p, resp.StatusCode, buf[:n])
				}
			}
		}
		// A websocket upgrade is refused the same way (the Stage's ws form).
		rec := ownedRequest(t, b, http.MethodGet, "/r/somekey/ws/pad",
			map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"})
		if rec.Code != http.StatusNotFound {
			t.Errorf("upstream %q: websocket: got %d, want 404", up, rec.Code)
		}
		front.Close()

		if su := stageUpstreamOf(t, b); su.Total != 0 {
			t.Errorf("upstream %q: B's G3-P stage_upstream counter %+v, want total 0", up, su)
		}
		st := statsOf(t, b)
		if len(st["upstream"]) != 0 {
			t.Errorf("upstream %q: B's upstream tally %v, want empty", up, st["upstream"])
		}
		if len(st["no_upstream"]) == 0 {
			t.Errorf("upstream %q: B's no_upstream tally is empty; the 404s were not counted", up)
		}
	}

	if n := rt.n.Load(); n != 0 {
		t.Fatalf("%d round trips reached http.DefaultTransport under upstream: none; want 0", n)
	}
	if hits.Load() != hitsBefore || conns.Load() != connsBefore {
		t.Fatalf("the live stub upstream saw %d requests and %d connections; want 0",
			hits.Load()-hitsBefore, conns.Load()-connsBefore)
	}
	http.DefaultTransport = orig
	if aAfter := statsOf(t, a)["upstream"]; !mapsEqual(aBefore, aAfter) {
		t.Fatalf("A's upstream tally moved: %v -> %v", aBefore, aAfter)
	}
	if n := stageUpstreamOf(t, a).Requests[stageUpstreamProxy]; n != aProxyBefore {
		t.Fatalf("A's G3-P proxy counter moved: %d -> %d", aProxyBefore, n)
	}
}

func mapsEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Guard against the regression the brief names: a later change to the EMPTY
// default (for example making "" mean none, or none fall back to the
// default) must not quietly change either mode. Empty still builds a proxy to
// DefaultStageUIUpstream; an explicit URL still builds one to that URL; none
// builds nothing. Each assertion fails on its own if its mode drifts.
func TestStageUIUpstreamNone_EmptyStillDefaultsToPython(t *testing.T) {
	empty := stageUIHandlerOf(t, StageUIConfig{})
	if empty.proxy == nil || empty.target == nil || empty.target.String() != DefaultStageUIUpstream {
		t.Fatalf("upstream \"\": proxy %v target %v; want a proxy to %s (unchanged default)",
			empty.proxy, empty.target, DefaultStageUIUpstream)
	}
	explicit := stageUIHandlerOf(t, StageUIConfig{Upstream: "http://127.0.0.1:65534"})
	if explicit.proxy == nil || explicit.target == nil || explicit.target.String() != "http://127.0.0.1:65534" {
		t.Fatalf("explicit upstream: proxy %v target %v", explicit.proxy, explicit.target)
	}
	none := stageUIHandlerOf(t, StageUIConfig{Upstream: StageUIUpstreamNone})
	if none.proxy != nil || none.target != nil {
		t.Fatalf("upstream none: proxy %v target %v; want neither", none.proxy, none.target)
	}
	// A malformed upstream is still refused, and the error names none.
	if _, _, err := newStageUIHandlerG(StageUIConfig{Upstream: "nope"}); err == nil || !strings.Contains(err.Error(), `"none"`) {
		t.Fatalf("upstream \"nope\": err %v, want a refusal that names none", err)
	}
	// A listener with an upstream reports no no_upstream key at all: its
	// stats body is byte-shape identical to before this mode existed.
	up, _ := ownedUpstream(t)
	a := stageUIHandlerOf(t, StageUIConfig{Upstream: up.URL})
	ownedRequest(t, a, http.MethodGet, "/x", nil)
	rec := ownedRequest(t, a, http.MethodGet, stageUIStatsPath, nil)
	if strings.Contains(rec.Body.String(), "no_upstream") {
		t.Fatalf("stats of a proxying listener grew a no_upstream key: %s", rec.Body.String())
	}
}

// What the listener serves itself still works under none: static files,
// kernel routes under an owned prefix, and the loud 502 for an owned prefix
// with no kernel route (a migration gap stays a 502, never a quiet 404).
func TestStageUIUpstreamNone_NativeRoutesStillServe(t *testing.T) {
	static := t.TempDir()
	if err := os.MkdirAll(filepath.Join(static, "app-icons"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(static, "app-icons", "orb.png"), []byte("PNG"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := stageUIHandlerOf(t, StageUIConfig{
		Upstream:      StageUIUpstreamNone,
		StaticDir:     static,
		OwnedPrefixes: []string{"/v1/rooms", "/v1/mods"},
		kernelRoutes:  kernelRoutesMux(),
	})
	if rec := ownedRequest(t, h, http.MethodGet, "/app-icons/orb.png", nil); rec.Code != 200 || rec.Body.String() != "PNG" {
		t.Errorf("static: got %d %q", rec.Code, rec.Body.String())
	}
	if rec := ownedRequest(t, h, http.MethodGet, "/app-icons/missing.png", nil); rec.Code != 404 {
		t.Errorf("static miss: got %d, want 404", rec.Code)
	}
	if rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil); rec.Code != 200 || rec.Body.String() != kernelRouteBody+":abc" {
		t.Errorf("kernel route: got %d %q", rec.Code, rec.Body.String())
	}
	if rec := ownedRequest(t, h, http.MethodGet, "/v1/mods/x", nil); rec.Code != http.StatusBadGateway {
		t.Errorf("owned without a route: got %d, want 502", rec.Code)
	}
	st := statsOf(t, h)
	if len(st["upstream"]) != 0 || st["kernel"]["/v1/rooms"] != 1 || st["owned_fallthrough"]["/v1/mods"] != 1 || st["no_upstream"]["/app-icons/missing.png"] != 1 {
		t.Errorf("tallies: %v", st)
	}
}

// Config: kernel.yaml upstream: none loads as-is, the renderer validates it,
// and a supervise block alongside it is refused (there is nothing to keep
// alive) by both the renderer and the supervisor.
func TestStageUIUpstreamNone_Config(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".cog", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	y := "stage_ui:\n  addr: 127.0.0.1:7874\n  upstream: none\n  public_host: stage-next.example.test\n"
	if err := os.WriteFile(filepath.Join(ws, ".cog", "config", "kernel.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(ws, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StageUI.Upstream != StageUIUpstreamNone {
		t.Fatalf("upstream loaded as %q, want none", cfg.StageUI.Upstream)
	}
	if h := stageUIHandlerOf(t, cfg.StageUI); h.proxy != nil {
		t.Fatal("a listener loaded from kernel.yaml with upstream: none built a proxy")
	}

	if err := validateStageUISection(&stageUISection{Upstream: "none"}, "t"); err != nil {
		t.Errorf("render validate upstream none: %v", err)
	}
	sup := &stageUISupervisorSection{Cmd: []string{"x"}, PidFile: "/p", LogFile: "/l"}
	if err := validateStageUISection(&stageUISection{Upstream: "none", Supervise: sup}, "t"); err == nil {
		t.Error("render validate: supervise with upstream none accepted")
	}
	c := StageUIConfig{Upstream: "none", Supervise: StageUISupervisorConfig{Present: true, Cmd: []string{"x"}, PidFile: "/p", LogFile: "/l"}}
	if _, err := newStageUISupervisor(c); err == nil {
		t.Error("newStageUISupervisor accepted upstream none")
	}
}

// Review finding (Sonnet, round 1, on 9804fe4): /oauth/authorize is served on
// the listener and POSTs the consent notice to oauth.stage_notify_url, which
// defaults to the Python Stage, independently of stage_ui.upstream. Under
// none the listener must not serve it. Real OAuth wiring, the real
// notifyStage (no test hook), a live notify stub: the none listener answers
// 404 and the stub and the oauth_notify counter stay at 0; the same request
// through a proxying listener on the same Server does reach the stub (so the
// 0 is not vacuous). Metadata stays served under none.
func TestStageUIUpstreamNone_OAuthAuthorizeDoesNotNotify(t *testing.T) {
	env := newOAuthAuthzEnv(t)
	env.state.notify = nil // the real HTTP POST
	var notified atomic.Int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notified.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(stub.Close)
	env.srv.cfg.OAuth.StageNotifyURL = stub.URL + "/local/oauth-consent"
	counter := env.srv.stageUpstreamCounter()

	build := func(up string) *stageUIHandler {
		return stageUIHandlerOf(t, StageUIConfig{Upstream: up, oauthPublic: env.srv.oauthPublicHandler, upstreamCounter: counter})
	}
	authorize := func(h http.Handler) *httptest.ResponseRecorder {
		return ownedRequest(t, h, http.MethodGet, oauthAuthorizePath+"?"+validQuery().Encode(),
			map[string]string{"Accept": "application/json"})
	}

	none := build(StageUIUpstreamNone)
	if rec := authorize(none); rec.Code != http.StatusNotFound {
		t.Fatalf("none: /oauth/authorize = %d %q, want 404", rec.Code, rec.Body.String())
	}
	if n, c := notified.Load(), counter.snapshot().Requests[stageUpstreamOAuthNotify]; n != 0 || c != 0 {
		t.Fatalf("none: consent notice sent %d times, oauth_notify %d; want 0 and 0", n, c)
	}
	if rec := ownedRequest(t, none, http.MethodGet, oauthWellKnownASPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("none: AS metadata = %d, want 200 (still served)", rec.Code)
	}

	up, _ := ownedUpstream(t)
	if rec := authorize(build(up.URL)); rec.Code == http.StatusNotFound {
		t.Fatalf("proxying listener: /oauth/authorize = 404 %q; the control must reach the handler", rec.Body.String())
	}
	if notified.Load() != 1 || counter.snapshot().Requests[stageUpstreamOAuthNotify] != 1 {
		t.Fatalf("control: notified %d, oauth_notify %d; want 1 and 1 (else the none 0 is vacuous)",
			notified.Load(), counter.snapshot().Requests[stageUpstreamOAuthNotify])
	}
}
