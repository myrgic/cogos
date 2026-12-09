// serve_stage_ui_kernel_routes_test.go — the Stage UI listener's own kernel
// routes and reloadable owned prefixes (serve_stage_ui_kernel_routes.go).
package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// kernelRouteBody is what the stub kernel Stage route answers with.
const kernelRouteBody = "kernel-stage"

func allowAll(http.ResponseWriter, *http.Request) bool { return true }

func kernelRoutesMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /v1/rooms/{room}/entries", stageUIAuthedRoute{authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(kernelRouteBody + ":" + r.PathValue("room")))
		})})
	mux.Handle("GET /v1/groups/{rest...}", stageUIAuthedRoute{authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("groups:" + r.PathValue("rest")))
		})})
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

	// A non-empty v3 list wins over the top level, as at startup; an empty
	// one does not, so a reload and a restart agree.
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\nv3:\n  stage_ui:\n    owned_prefixes: []\n")
	if res, err = s.reloadStageUIOwnedPrefixes(); err != nil || len(res.After) != 1 || res.After[0] != "/v1/rooms" {
		t.Fatalf("empty v3 list: %+v %v", res, err)
	}
	cfg, err := LoadConfig(s.cfg.WorkspaceRoot, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !slices.Equal(cfg.StageUI.OwnedPrefixes, res.After) {
		t.Fatalf("startup reads %v, reload %v", cfg.StageUI.OwnedPrefixes, res.After)
	}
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

// The owned check and the mux must see the same path: an encoded dot segment
// must not carry a request from an owned prefix into a route whose prefix is
// not owned.
func TestStageUIKernelRouteEncodedPathCannotEscape(t *testing.T) {
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  kernelRoutesMux(),
	})
	for _, target := range []string{
		"/v1/groups/%2E%2E/rooms/x",
		"/v1/rooms/%2E%2E/groups/x",
		"/v1/rooms/..%2Fgroups/x",
	} {
		rec := ownedRequest(t, h, http.MethodGet, target, nil)
		if strings.HasPrefix(rec.Body.String(), "groups:") {
			t.Fatalf("%s reached the unowned groups route (%d %q)", target, rec.Code, rec.Body.String())
		}
	}
}

// Unclean and trailing-slash paths are matched in their cleaned form: served
// by the route after its authorizer, never answered with a mux redirect.
func TestStageUIKernelRouteCleanPaths(t *testing.T) {
	up, hits := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{
		OwnedPrefixes: []string{"/v1/rooms"},
		kernelRoutes:  kernelRoutesMux(),
	})
	for _, target := range []string{"/v1//rooms/abc/entries", "/v1/rooms/abc/entries/", "/v1/rooms/./abc/entries"} {
		rec := ownedRequest(t, h, http.MethodGet, target, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != kernelRouteBody+":abc" {
			t.Fatalf("%s: got %d %q", target, rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits %d", hits.Load())
	}
}

// A handler the mux synthesises (redirect, 405) is not a kernel route.
func TestStageUIKernelRouteOnlyRegisteredHandlers(t *testing.T) {
	up, _ := ownedUpstream(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/rooms/raw", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("raw")) })
	h := ownedHandler(t, up.URL, StageUIConfig{OwnedPrefixes: []string{"/v1/rooms"}, kernelRoutes: mux})
	if rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/raw", nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("unwrapped handler served: %d %q", rec.Code, rec.Body.String())
	}
}

// Reloads racing with requests: every request sees one whole list.
func TestStageUIOwnedSetReloadUnderLoad(t *testing.T) {
	up, _ := ownedUpstream(t)
	set := newStageUIOwnedSet(nil)
	h := ownedHandler(t, up.URL, StageUIConfig{ownedSet: set, kernelRoutes: kernelRoutesMux()})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				_, _ = set.store([]string{"/v1/rooms"})
			} else {
				_, _ = set.store(nil)
			}
		}
	}()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				rec := ownedRequest(t, h, http.MethodGet, "/v1/rooms/abc/entries", nil)
				if b := rec.Body.String(); b != ownedUpstreamBody && b != kernelRouteBody+":abc" {
					t.Errorf("unexpected body %d %q", rec.Code, b)
					return
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// Through the real main listener and grant middleware: only an admin grant
// reaches the reload, on the exact path and method.
func TestStageUIReloadThroughGrantMiddleware(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	srv.stageUIOwned = newStageUIOwnedSet(nil)
	writeKernelYAML(t, srv, "stage_ui:\n  owned_prefixes: [\"/v1/rooms\"]\n")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	admin := mintScopedTestGrant(t, srv, "admin-surface", ScopeAdmin)
	writer := mintScopedTestGrant(t, srv, "write-surface", ScopeWrite)
	do := func(method, p, grant string) int {
		req, err := http.NewRequest(method, ts.URL+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if grant != "" {
			req.Header.Set(GrantHeaderName, grant)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := do(http.MethodPost, stageUIReloadPath, ""); c != http.StatusUnauthorized && c != http.StatusForbidden {
		t.Fatalf("no grant: %d", c)
	}
	if c := do(http.MethodPost, stageUIReloadPath, writer); c != http.StatusForbidden {
		t.Fatalf("write grant: %d, want 403", c)
	}
	if got := srv.stageUIOwned.load(); len(got) != 0 {
		t.Fatalf("a refused caller changed the owned list: %v", got)
	}
	for _, p := range []string{stageUIReloadPath + "/", "/v1/stage-ui/relo%61d"} {
		if c := do(http.MethodPost, p, writer); c == http.StatusOK {
			t.Fatalf("POST %s with a write grant reached the reload", p)
		}
	}
	if c := do(http.MethodPost, stageUIReloadPath, admin); c != http.StatusOK {
		t.Fatalf("admin grant: %d, want 200", c)
	}
	if got := srv.stageUIOwned.load(); len(got) != 1 || got[0] != "/v1/rooms" {
		t.Fatalf("after admin reload: %v", got)
	}
}
