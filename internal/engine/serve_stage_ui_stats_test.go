package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A keyed path never becomes a counter key: the key is a bearer secret and
// the counters are served as JSON.
func TestStageUIRouteGroupRedactsKeys(t *testing.T) {
	cases := map[string]string{
		"/":                                 "/",
		"/health":                           "/health",
		"/v1/rooms":                         "/v1/rooms",
		"/v1/rooms/abc/board":               "/v1/rooms",
		"/r":                                "/r",
		"/r/AbCdEf0123456789xyz":            "/r/…",
		"/r/AbCdEf0123456789xyz/board.json": "/r/…",
		"/k/AbCdEf0123456789xyz/v/board":    "/k/…",
		"/h/AbCdEf0123456789xyz":            "/h/…",
		"/pair/123456":                      "/pair/…",
		"/rr/notakey":                       "/rr/notakey",
	}
	for in, want := range cases {
		if got := stageUIRouteGroup(in); got != want {
			t.Errorf("stageUIRouteGroup(%q) = %q, want %q", in, got, want)
		}
	}
}

// After keyed traffic, the stats body names no key.
func TestStageUIStatsHoldNoKey(t *testing.T) {
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{})
	const key = "SeCrEtRoOmKeY0123456789"
	for _, p := range []string{"/r/" + key + "/", "/k/" + key + "/board.json", "/h/" + key, "/pair/987654"} {
		if rec := ownedRequest(t, h, http.MethodGet, p, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d", p, rec.Code)
		}
	}
	rec := ownedRequest(t, h, http.MethodGet, "/v1/stage-ui/stats", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats: got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, key) || strings.Contains(body, "987654") {
		t.Fatalf("stats body holds a key or code: %s", body)
	}
	s := ownedStatsOf(t, h)
	for _, g := range []string{"/r/…", "/k/…", "/h/…", "/pair/…"} {
		if s.Upstream[g] != 1 {
			t.Errorf("upstream[%q] = %d, want 1 (all: %v)", g, s.Upstream[g], s.Upstream)
		}
	}
}

// The counters are for operators on the box: a tunnelled or remote caller
// gets the Stage's plain 404, on the public host too.
func TestStageUIStatsLoopbackOnly(t *testing.T) {
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{PublicHost: "stage.example.com"})
	req := func(remote, host string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/stage-ui/stats", nil)
		r.RemoteAddr = remote
		r.Host = host
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"tunnel":           req("127.0.0.1:5000", "stage.example.com", map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}),
		"remote":           req("203.0.113.9:5000", "stage.example.com", nil),
		"tunnel-localhost": req("127.0.0.1:5000", "localhost", map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}),
		"funnel":           req("127.0.0.1:5000", "stage.example.com", map[string]string{"Tailscale-Funnel-Request": "?1"}),
		"proxy-xff":        req("127.0.0.1:5000", "localhost", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
	} {
		if rec.Code != http.StatusNotFound || rec.Body.String() != "not found" {
			t.Errorf("%s: got %d %q, want 404 \"not found\"", name, rec.Code, rec.Body.String())
		}
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"loopback-public-host": req("127.0.0.1:5000", "stage.example.com", nil),
		"loopback-v6":          req("[::1]:5000", "localhost", nil),
	} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"upstream"`) {
			t.Errorf("%s: got %d %q, want the counters", name, rec.Code, rec.Body.String())
		}
	}
}
