package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// The bodies are the Python Stage's own bytes (app.py on stage-python main
// and on the live branch, 2026-12-09): MANIFEST rendered the way Starlette's
// JSONResponse renders it (json.dumps, ensure_ascii=False, separators
// (",", ":")), START as written. Change these only together with app.py.
const (
	stageAppManifestSHA256  = "af51929c9290d9405ed4d22d13699f904779760ca547ad25a10c2e847decd28f"
	stageAppManifestLen     = 721
	stageAppStartPageSHA256 = "16fa320f67ee86137b684b8b112dc5123eb8772fe484904581f3bfbf1cbe8d10"
	stageAppStartPageLen    = 1013
)

func appShellSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestStageAppShellBodiesMatchPython(t *testing.T) {
	if got := appShellSHA256(stageAppManifest); got != stageAppManifestSHA256 || len(stageAppManifest) != stageAppManifestLen {
		t.Fatalf("manifest: sha256 %s len %d; want %s len %d", got, len(stageAppManifest), stageAppManifestSHA256, stageAppManifestLen)
	}
	if got := appShellSHA256(stageAppStartPage); got != stageAppStartPageSHA256 || len(stageAppStartPage) != stageAppStartPageLen {
		t.Fatalf("start page: sha256 %s len %d; want %s len %d", got, len(stageAppStartPage), stageAppStartPageSHA256, stageAppStartPageLen)
	}
}

// appShellHandler is the Stage listener of a real Server, with the given
// owned set, in front of a stub Python Stage.
func appShellHandler(t *testing.T, set *stageUIOwnedSet, extra StageUIConfig) (http.Handler, func() int64) {
	t.Helper()
	up, hits := ownedUpstream(t)
	s := newTestServer(t)
	extra.ownedSet = set
	extra.kernelRoutes = s.stageUIKernelRoutes()
	h := ownedHandler(t, up.URL, extra)
	return h, hits.Load
}

type appShellWant struct {
	path, body, contentType, cacheControl string
}

func appShellWants() []appShellWant {
	return []appShellWant{
		{stageAppManifestPath, string(stageAppManifest), "application/manifest+json", "no-cache"},
		{stageAppStartPath, string(stageAppStartPage), "text/html; charset=utf-8", "no-store"},
	}
}

// The phase 0 exit check: the group flips to the kernel and back with no
// restart, by swapping the owned set (what POST /v1/stage-ui/reload does).
func TestStageAppShellFlipsAndBack(t *testing.T) {
	set := newStageUIOwnedSet(nil)
	h, hits := appShellHandler(t, set, StageUIConfig{})

	for _, w := range appShellWants() {
		if rec := ownedRequest(t, h, http.MethodGet, w.path, nil); rec.Body.String() != ownedUpstreamBody {
			t.Fatalf("before the flip %s: got %d %q, want the Python Stage", w.path, rec.Code, rec.Body.String())
		}
	}
	before := hits()

	if _, err := set.store([]string{stageAppManifestPath, stageAppStartPath}); err != nil {
		t.Fatalf("flip: %v", err)
	}
	for _, w := range appShellWants() {
		rec := ownedRequest(t, h, http.MethodGet, w.path, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != w.body {
			t.Fatalf("after the flip %s: got %d, body %d bytes; want 200 and the kernel's body", w.path, rec.Code, rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Type"); got != w.contentType {
			t.Fatalf("%s Content-Type %q, want %q", w.path, got, w.contentType)
		}
		if got := rec.Header().Get("Cache-Control"); got != w.cacheControl {
			t.Fatalf("%s Cache-Control %q, want %q", w.path, got, w.cacheControl)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(w.body)) {
			t.Fatalf("%s Content-Length %q, want %d", w.path, got, len(w.body))
		}
	}
	if hits() != before {
		t.Fatalf("the Python Stage was called %d times after the flip", hits()-before)
	}

	if _, err := set.store(nil); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	for _, w := range appShellWants() {
		if rec := ownedRequest(t, h, http.MethodGet, w.path, nil); rec.Body.String() != ownedUpstreamBody {
			t.Fatalf("after the rollback %s: got %d %q, want the Python Stage", w.path, rec.Code, rec.Body.String())
		}
	}
}

// Owning one path flips only that path.
func TestStageAppShellFlipsOnePathAtATime(t *testing.T) {
	set := newStageUIOwnedSet([]string{stageAppStartPath})
	h, _ := appShellHandler(t, set, StageUIConfig{})
	if rec := ownedRequest(t, h, http.MethodGet, stageAppStartPath, nil); rec.Body.String() != string(stageAppStartPage) {
		t.Fatalf("/start owned: got %d %q", rec.Code, rec.Body.String())
	}
	if rec := ownedRequest(t, h, http.MethodGet, stageAppManifestPath, nil); rec.Body.String() != ownedUpstreamBody {
		t.Fatalf("manifest not owned: got %d, want the Python Stage", rec.Code)
	}
}

// Both paths are public on the Python Stage: a keyless caller from the
// internet, through the host guard and with keys enforced, gets them.
func TestStageAppShellPublicCallerUnderEnforce(t *testing.T) {
	st := shadowStore(t, map[string]string{"tok-good": "device"})
	cfg := StageUIConfig{PublicHost: guardTH, Keys: "enforce"}
	cfg.shareLinks = func() *ShareLinkStore { return st }
	h, _ := appShellHandler(t, newStageUIOwnedSet([]string{stageAppManifestPath, stageAppStartPath}), cfg)
	for _, w := range appShellWants() {
		rec := shadowDo(h, http.MethodGet, w.path, "198.51.100.7", false)
		if rec.Code != http.StatusOK || rec.Body.String() != w.body {
			t.Fatalf("public %s: got %d, body %d bytes", w.path, rec.Code, rec.Body.Len())
		}
	}
}

// The guard still runs first: a foreign host never reaches the kernel route.
func TestStageAppShellGuardRunsFirst(t *testing.T) {
	cfg := StageUIConfig{PublicHost: guardTH}
	h, _ := appShellHandler(t, newStageUIOwnedSet([]string{stageAppStartPath}), cfg)
	req := httptest.NewRequest(http.MethodGet, stageAppStartPath, nil)
	req.Host = "evil.example"
	req.RemoteAddr = "203.0.113.9:5000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK || rec.Body.String() == string(stageAppStartPage) {
		t.Fatalf("foreign host got %d and the start page", rec.Code)
	}
}

// HEAD gets the headers and no body; other methods are not served by the
// kernel route (an owned path with no match answers loudly, never Python).
func TestStageAppShellMethods(t *testing.T) {
	h, hits := appShellHandler(t, newStageUIOwnedSet([]string{stageAppManifestPath, stageAppStartPath}), StageUIConfig{})
	rec := ownedRequest(t, h, http.MethodHead, stageAppManifestPath, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("HEAD: got %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = ownedRequest(t, h, http.MethodPost, stageAppStartPath, nil)
	if rec.Code == http.StatusOK || rec.Body.String() == string(stageAppStartPage) {
		t.Fatalf("POST /start: got %d and the page", rec.Code)
	}
	if hits() != 0 {
		t.Fatalf("an owned path reached the Python Stage %d times", hits())
	}
}

// Registration happens in the server's wiring; owning nothing serves nothing.
func TestStageAppShellRegisteredAtWiring(t *testing.T) {
	s := newTestServer(t)
	mux := s.stageUIKernelRoutes()
	for _, p := range []string{stageAppManifestPath, stageAppStartPath} {
		req, _ := http.NewRequest(http.MethodGet, p, nil)
		if _, pattern := mux.Handler(req); pattern != "GET "+p {
			t.Fatalf("%s: matched %q, want GET %s", p, pattern, p)
		}
	}
}
