package engine

import (
	"net/http"
	"strings"
	"testing"
)

// Under a wildcard entry: a trailing slash, a literal "*" in the path and a
// wildcard-tail route are all loud 502s, never the upstream, never served.
func TestStageUIWildcardOwnedEdges(t *testing.T) {
	up, hits := ownedUpstream(t)
	mux := http.NewServeMux()
	mux.Handle("GET /r/{key}/board.json", stageUIAuthedRoute{prefix: stageUIPatternPrefix("GET /r/{key}/board.json"), authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("kernel:" + r.PathValue("key"))) })})
	mux.Handle("GET /r/{rest...}", stageUIAuthedRoute{prefix: stageUIPatternPrefix("GET /r/{rest...}"), authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tail")) })})
	h := ownedHandler(t, up.URL, StageUIConfig{OwnedPrefixes: []string{"/r/*/board.json"}, kernelRoutes: mux})
	before := hits.Load()
	for _, p := range []string{"/r/AbC123/board.json/", "/r/AbC123/board.json/x"} {
		rec := ownedRequest(t, h, http.MethodGet, p, nil)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: got %d %q, want 502", p, rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != before {
		t.Error("an owned path reached the upstream")
	}
	// A literal "*" segment is just a key value to the route.
	if rec := ownedRequest(t, h, http.MethodGet, "/r/*/board.json", nil); rec.Body.String() != "kernel:*" {
		t.Errorf("literal *: got %d %q", rec.Code, rec.Body.String())
	}
	// GET /r/{rest...} has prefix /r, which /r/*/board.json does not own.
	if rec := ownedRequest(t, h, http.MethodGet, "/r/AbC123/other", nil); rec.Body.String() == "tail" {
		t.Error("a /r/{rest...} route was served under /r/*/board.json")
	}
}

// A wildcard list reloads from kernel.yaml like a literal one.
func TestStageUIReloadWildcardList(t *testing.T) {
	s := newTestServer(t)
	s.stageUIOwned = newStageUIOwnedSet(nil)
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/r/*/board.json\", \"/k/*/board.json\"]\n")
	res, err := s.reloadStageUIOwnedPrefixes()
	if err != nil || len(res.After) != 2 || res.After[0] != "/r/*/board.json" {
		t.Fatalf("reload: %+v %v", res, err)
	}
	writeKernelYAML(t, s, "stage_ui:\n  owned_prefixes: [\"/r/{key}/board.json\"]\n")
	if _, err := s.reloadStageUIOwnedPrefixes(); err == nil {
		t.Fatal("a {name} entry was accepted on reload")
	}
	if got := s.stageUIOwned.load(); len(got) != 2 {
		t.Fatalf("a failed reload changed the list: %v", got)
	}
}

func TestOwnedPrefixMatchWildcard(t *testing.T) {
	type c struct {
		p, pre string
		want   bool
	}
	for _, tc := range []c{
		{"/r/KEY/board.json", "/r/*/board.json", true},
		{"/r/KEY/board.json/x", "/r/*/board.json", true},
		{"/r/KEY/", "/r/*/board.json", false},
		{"/r/KEY", "/r/*/board.json", false},
		{"/r/KEY/board.jsonx", "/r/*/board.json", false},
		{"/k/KEY/board.json", "/r/*/board.json", false},
		{"/r//board.json", "/r/*/board.json", false},
		{"/r/*/board.json", "/r/*/board.json", true}, // a route prefix
		{"/r/*/board.json", "/r/abc", false},         // a literal never owns a wildcard
		{"/r/*/board.json", "/r", true},
		{"/v1/rooms/*/entries", "/v1/rooms", true},
		{"/v1/*/x", "/v1/rooms", false},
		{"/v1/rooms", "/v1/rooms", true},
		{"/v1/roomsx", "/v1/rooms", false},
		{"/anything", "/", true},
	} {
		if got := ownedPrefixMatch(tc.p, tc.pre); got != tc.want {
			t.Errorf("ownedPrefixMatch(%q, %q) = %v, want %v", tc.p, tc.pre, got, tc.want)
		}
	}
}

func TestValidateOwnedPrefixesWildcards(t *testing.T) {
	for _, ok := range []string{"/r/*/board.json", "/k/*/board.json", "/v1/rooms", "/v1/rooms/", "/"} {
		if err := validateStageUIOwnedPrefixes([]string{ok}); err != nil {
			t.Errorf("%q: unexpected error %v", ok, err)
		}
	}
	for _, bad := range []string{"/*/board.json", "/r/{key}/board.json", "/r/k*/board.json", "/r/**", "r/*",
		"/r/*//board.json", "/r/*/./board.json", "/r/../board.json", "//r"} {
		if err := validateStageUIOwnedPrefixes([]string{bad}); err == nil {
			t.Errorf("%q: accepted, want an error", bad)
		}
	}
}

// Owning one route under /r/ serves that route from the kernel and leaves
// every other /r/ path with the Python Stage.
func TestStageUIOwnsOneKeyedRoute(t *testing.T) {
	up, hits := ownedUpstream(t)
	mux := http.NewServeMux()
	mux.Handle("GET /r/{key}/board.json", stageUIAuthedRoute{prefix: stageUIPatternPrefix("GET /r/{key}/board.json"), authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("kernel:" + r.PathValue("key"))) })})
	h := ownedHandler(t, up.URL, StageUIConfig{OwnedPrefixes: []string{"/r/*/board.json"}, kernelRoutes: mux})

	if rec := ownedRequest(t, h, http.MethodGet, "/r/AbC123/board.json", nil); rec.Body.String() != "kernel:AbC123" {
		t.Fatalf("board.json: got %d %q, want the kernel route", rec.Code, rec.Body.String())
	}
	before := hits.Load()
	for _, p := range []string{"/r/AbC123/", "/r/AbC123/views.json", "/k/AbC123/board.json"} {
		rec := ownedRequest(t, h, http.MethodGet, p, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ownedUpstreamBody) {
			t.Errorf("%s: got %d %q, want the upstream", p, rec.Code, rec.Body.String())
		}
	}
	if got := hits.Load() - before; got != 3 {
		t.Errorf("upstream hits = %d, want 3", got)
	}
	// Under the owned route but not served: loud 502, never upstream.
	before = hits.Load()
	if rec := ownedRequest(t, h, http.MethodPost, "/r/AbC123/board.json", nil); rec.Code != http.StatusBadGateway {
		t.Errorf("POST board.json: got %d, want 502", rec.Code)
	}
	if hits.Load() != before {
		t.Error("an owned path reached the upstream")
	}
}

// A literal owned entry does not open a wildcard route under it.
func TestStageUILiteralOwnedDoesNotOpenWildcardRoute(t *testing.T) {
	up, _ := ownedUpstream(t)
	mux := http.NewServeMux()
	mux.Handle("GET /r/{key}/board.json", stageUIAuthedRoute{prefix: stageUIPatternPrefix("GET /r/{key}/board.json"), authorize: allowAll,
		h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("kernel")) })})
	h := ownedHandler(t, up.URL, StageUIConfig{OwnedPrefixes: []string{"/r/AbC123"}, kernelRoutes: mux})
	if rec := ownedRequest(t, h, http.MethodGet, "/r/AbC123/board.json", nil); rec.Body.String() == "kernel" {
		t.Fatal("owning one literal key opened the wildcard route")
	}
}
