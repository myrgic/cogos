// serve_stage_ui_kernel_routes_test.go — the Stage UI listener's own kernel
// routes and reloadable owned prefixes (serve_stage_ui_kernel_routes.go).
package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// kernelRouteBody is what the stub kernel Stage route answers with.
const kernelRouteBody = "kernel-stage"

func kernelRoutesMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/rooms/{room}/entries", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(kernelRouteBody + ":" + r.PathValue("room")))
	})
	return mux
}

func TestStageUIKernelRouteServesOwnedPath(t *testing.T) {
	up, hits := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  kernelRoutesMux(),
	})
	rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != kernelRouteBody+":abc" {
		t.Fatalf("got %d %q, want 200 from the kernel route", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hit %d times; an owned path must never reach Python", hits.Load())
	}
	var stats struct {
		Kernel map[string]int64 `json:"kernel"`
	}
	srec := ownedRequest(t, h, http.MethodGet, "/v1/stage-ui/stats", nil)
	if err := json.Unmarshal(srec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("stats decode: %v", err)
	}
	var total int64
	for _, v := range stats.Kernel {
		total += v
	}
	if total != 1 {
		t.Fatalf("kernel tally = %v, want one hit", stats.Kernel)
	}
}

func TestStageUIKernelRouteUnmatchedOwnedStill502(t *testing.T) {
	up, hits := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  kernelRoutesMux(),
	})
	// Owned, but no kernel pattern matches (wrong path, then wrong method).
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/rooms"},
		{http.MethodPost, "/v1/rooms/abc/entries"},
	} {
		rec := ownedRequest(t, h, c.method, c.path, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s %s: got %d, want 502 for an owned path with no kernel route", c.method, c.path, rec.Code)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hit %d times", hits.Load())
	}
}

func TestStageUIKernelRouteNotReachableUnlessOwned(t *testing.T) {
	up, hits := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{kernelRoutes: kernelRoutesMux()})
	rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil)
	if rec.Body.String() != ownedUpstreamBody || hits.Load() != 1 {
		t.Fatalf("got %q (hits %d); a registered route must not serve until its prefix is owned", rec.Body.String(), hits.Load())
	}
}

func TestStageUIKernelRouteBehindGuard(t *testing.T) {
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  kernelRoutesMux(),
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/rooms/abc/entries", nil)
	req.Host = "evil.example"
	req.RemoteAddr = "203.0.113.9:5000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK || rec.Body.String() == kernelRouteBody+":abc" {
		t.Fatalf("got %d %q; the guard must refuse a foreign host before any kernel route", rec.Code, rec.Body.String())
	}
}

// A keyless public caller on an API path passes the listener's own checks
// (key enforcement covers keyed /r/ /k/ /h/ paths only), so the route's own
// authorizer is what refuses it.
func TestStageUIKernelRouteAuthorizerRuns(t *testing.T) {
	up, hits := ownedUpstream(t)
	s := newTestServer(t)
	var served int
	s.RegisterStageUIRoute("GET /v1/rooms/{room}/entries",
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.Header.Get("X-Test-Allow") != "yes" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return false
			}
			return true
		},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served++
			_, _ = w.Write([]byte(kernelRouteBody + ":" + r.PathValue("room")))
		}))
	cfg := StageUIConfig{
		Upstream:      up.URL,
		PublicHost:    guardTH,
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  s.stageUIKernelRoutes(),
	}
	h, _, err := newStageUIHandlerG(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec := shadowDo(h, http.MethodGet, "/v1/rooms/abc/entries", "198.51.100.7", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credential: got %d %q, want 401 from the authorizer", rec.Code, rec.Body.String())
	}
	rec := shadowDo(h, http.MethodGet, "/v1/rooms/abc/entries", "198.51.100.7", false, "X-Test-Allow", "yes")
	if rec.Code != http.StatusOK || rec.Body.String() != kernelRouteBody+":abc" {
		t.Fatalf("allowed: got %d %q", rec.Code, rec.Body.String())
	}
	if served != 1 || hits.Load() != 0 {
		t.Fatalf("served %d, upstream hits %d; want 1 and 0", served, hits.Load())
	}
}

func TestStageUIKernelRouteNeedsAuthorizer(t *testing.T) {
	s := newTestServer(t)
	defer func() {
		if recover() == nil {
			t.Fatal("RegisterStageUIRoute accepted a nil authorizer")
		}
	}()
	s.RegisterStageUIRoute("GET /v1/rooms/{room}/entries", nil, http.NotFoundHandler())
}

func TestStageUIOwnedSetReloadSwaps(t *testing.T) {
	up, hits := ownedUpstream(t)
	set := newStageUIOwnedSet(nil)
	h := ownedHandler(t, up.URL, StageUIConfig{ownedSet: set, kernelRoutes: kernelRoutesMux()})

	if rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil); rec.Body.String() != ownedUpstreamBody {
		t.Fatalf("before flip: got %q, want the Python Stage", rec.Body.String())
	}
	if _, err := set.store([]string{"/v1/rooms"}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil); rec.Body.String() != kernelRouteBody+":abc" {
		t.Fatalf("after flip: got %q, want the kernel route", rec.Body.String())
	}
	if _, err := set.store(nil); err != nil {
		t.Fatalf("store empty: %v", err)
	}
	if rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil); rec.Body.String() != ownedUpstreamBody {
		t.Fatalf("after rollback: got %q, want the Python Stage", rec.Body.String())
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits.Load())
	}
}

func TestStageUIOwnedSetRejectsBadPrefixKeepsOld(t *testing.T) {
	set := newStageUIOwnedSet([]string{"/v1/rooms"})
	if _, err := set.store([]string{"rooms-without-slash"}); err == nil {
		t.Fatal("store accepted an invalid prefix")
	}
	if got := set.load(); len(got) != 1 || got[0] != "/v1/rooms" {
		t.Fatalf("after a refused store got %v, want the old list kept", got)
	}
}

func writeKernelYAML(t *testing.T, s *Server, body string) {
	t.Helper()
	dir := filepath.Join(s.cfg.CogDir, "config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kernel.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStageUIReloadReadsKernelYAML(t *testing.T) {
	s := newTestServer(t)
	if _, err := s.reloadStageUIOwnedPrefixes(); err == nil {
		t.Fatal("reload succeeded with no listener running")
	}
	s.stageUIOwned = newStageUIOwnedSet(nil)

	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\n")
	res, err := s.reloadStageUIOwnedPrefixes()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !res.Change || len(res.After) != 1 || res.After[0] != "/v1/rooms" {
		t.Fatalf("reload result %+v", res)
	}

	// v3 wins over the top level, as in LoadConfig.
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\nv3:\n  stage_ui:\n    owned_prefixes: [\"/v1/groups\"]\n")
	if res, err = s.reloadStageUIOwnedPrefixes(); err != nil || res.After[0] != "/v1/groups" {
		t.Fatalf("v3 precedence: %+v %v", res, err)
	}

	// An empty list hands everything back to Python.
	writeKernelYAML(t, s, "stage_ui:\n  upstream: http://127.0.0.1:7872\n")
	if res, err = s.reloadStageUIOwnedPrefixes(); err != nil || len(res.After) != 0 {
		t.Fatalf("empty list: %+v %v", res, err)
	}

	// A bad list is refused and the current list kept.
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\n")
	if _, err = s.reloadStageUIOwnedPrefixes(); err != nil {
		t.Fatal(err)
	}
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"no-slash\"]\n")
	if _, err = s.reloadStageUIOwnedPrefixes(); err == nil {
		t.Fatal("reload accepted an invalid prefix")
	}
	if got := s.stageUIOwned.load(); len(got) != 1 || got[0] != "/v1/rooms" {
		t.Fatalf("after a refused reload got %v, want the old list kept", got)
	}

	// No stage_ui block at all is an error, not a silent hand-back.
	writeKernelYAML(t, s, "port: 6931\n")
	if _, err = s.reloadStageUIOwnedPrefixes(); err == nil {
		t.Fatal("reload accepted a kernel.yaml with no stage_ui block")
	}
}

func TestStageUIReloadNeedsAdmin(t *testing.T) {
	if got := requiredScopeForRequest(httptest.NewRequest(http.MethodPost, stageUIReloadPath, nil)); got != ScopeAdmin {
		t.Fatalf("scope for POST %s = %q, want admin", stageUIReloadPath, got)
	}
}

func TestStageUIReloadHandler(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleStageUIReload(rec, httptest.NewRequest(http.MethodPost, stageUIReloadPath, nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("no listener: got %d, want 409", rec.Code)
	}
	s.stageUIOwned = newStageUIOwnedSet(nil)
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\n")
	rec = httptest.NewRecorder()
	s.handleStageUIReload(rec, httptest.NewRequest(http.MethodPost, stageUIReloadPath, nil))
	var res stageUIReloadResult
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &res) != nil || !res.Change {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}
