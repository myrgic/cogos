package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Everything here is in-process and synthetic: grants minted on the test
// server's own registry, requests served by the in-memory handler.

// canaryRead sends GET target the way the doc-activity canary does: the grant
// in X-Cogos-Grant and Accept-Encoding: identity, nothing else.
func canaryRead(srv *Server, method, target, tok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(GrantHeaderName, tok)
	req.Header.Set("Accept-Encoding", "identity")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

const canaryTarget = hookCanaryEventsPath + "?after_seq=0"

func TestHookGrant_CanaryBusRead_Allowed(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)
	for _, target := range []string{canaryTarget, hookCanaryEventsPath + "?after_seq=42"} {
		w := canaryRead(srv, http.MethodGet, target, tok)
		if got := gateRefusal(w); got != "" {
			t.Fatalf("GET %s as the hook grant refused (%s); want it through", target, got)
		}
		if w.Code != http.StatusOK {
			t.Errorf("GET %s as the hook grant = %d, want 200 (body %q)", target, w.Code, w.Body.String())
		}
	}
}

func TestHookGrant_CanaryBusRead_Refusals(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := hookTestGrant(t, srv)
	otherSurface := mintScopedTestGrant(t, srv, "stage-studio", ScopeHook)
	// A hook-surface grant without the hook scope, on its own server: the
	// registry keeps one live grant per surface.
	srv2 := newScopeRoutesTestServer(t)
	hookNoScope := mintScopedTestGrant(t, srv2, hookGrantSurface, ScopeRelaySend)

	cases := []struct {
		name, method, target, tok string
		srv                       *Server
	}{
		{"another bus", http.MethodGet, "/v1/bus/bus_doc_activity/events?after_seq=0", hook, srv},
		{"another surface", http.MethodGet, canaryTarget, otherSurface, srv},
		{"hook surface without the hook scope", http.MethodGet, canaryTarget, hookNoScope, srv2},
		{"encoded slash", http.MethodGet, "/v1/bus/bus_doc_activity_canary%2Fevents?after_seq=0", hook, srv},
		{"dot-dot segment", http.MethodGet, hookCanaryEventsPath + "/../events?after_seq=0", hook, srv},
		{"dot-dot to another bus", http.MethodGet, "/v1/bus/bus_doc_activity_canary/events/../../bus_doc_activity/events?after_seq=0", hook, srv},
		{"stream", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stream?after_seq=0", hook, srv},
		{"stream no query", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stream", hook, srv},
		{"stats", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stats", hook, srv},
		{"per-seq read", http.MethodGet, hookCanaryEventsPath + "/1", hook, srv},
		{"trailing slash", http.MethodGet, hookCanaryEventsPath + "/?after_seq=0", hook, srv},
		{"cross-bus search", http.MethodGet, "/v1/bus/events?bus_id=" + hookCanaryBus, hook, srv},
		{"peer awareness", http.MethodGet, "/v1/peer-awareness?sid=x", hook, srv},
		{"no query", http.MethodGet, hookCanaryEventsPath, hook, srv},
		{"extra query parameter", http.MethodGet, canaryTarget + "&limit=100000", hook, srv},
		{"other cursor name", http.MethodGet, hookCanaryEventsPath + "?after=0", hook, srv},
		{"negative cursor", http.MethodGet, hookCanaryEventsPath + "?after_seq=-1", hook, srv},
		{"HEAD", http.MethodHead, canaryTarget, hook, srv},
	}
	for _, c := range cases {
		w := canaryRead(c.srv, c.method, c.target, c.tok)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s: %s %s = %d %q; want 403 insufficient_scope", c.name, c.method, c.target, w.Code, got)
		}
	}

	// No write: the read allowance gives the hook grant nothing on the bus
	// write routes beyond serve_hook_scope.go's exact-shape sends.
	for _, target := range []string{"/v1/bus/open", "/v1/bus/consumers/x"} {
		method := http.MethodPost
		if target == "/v1/bus/consumers/x" {
			method = http.MethodDelete
		}
		w := canaryRead(srv, method, target, hook)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s %s as the hook grant = %d %q; want 403 insufficient_scope", method, target, w.Code, got)
		}
	}
}

// The request shape, checked directly: anything the canary does not send is
// refused, headers included.
func TestHookCanaryEventsRead_Shape(t *testing.T) {
	t.Parallel()
	hook := &IdentityGrant{GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeHook}}
	base := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, canaryTarget, nil)
		r.Header.Set(GrantHeaderName, "fake-token")
		r.Header.Set("Accept-Encoding", "identity")
		return r
	}
	if !hookCanaryEventsRead(hook, base()) {
		t.Fatal("the canary's own request shape is refused")
	}
	noAE := base()
	noAE.Header.Del("Accept-Encoding")
	if !hookCanaryEventsRead(hook, noAE) {
		t.Error("the shape without Accept-Encoding is refused")
	}

	cases := map[string]func(r *http.Request){
		"Authorization instead of the grant header": func(r *http.Request) {
			r.Header.Del(GrantHeaderName)
			r.Header.Set("Authorization", "Bearer fake-token")
		},
		"x-api-key instead of the grant header": func(r *http.Request) {
			r.Header.Del(GrantHeaderName)
			r.Header.Set("x-api-key", "fake-token")
		},
		"grant header twice":     func(r *http.Request) { r.Header.Add(GrantHeaderName, "fake-token-2") },
		"gzip":                   func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") },
		"extra header":           func(r *http.Request) { r.Header.Set("Range", "bytes=0-10") },
		"upgrade":                func(r *http.Request) { r.Header.Set("Upgrade", "websocket") },
		"event-stream accept":    func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") },
		"a body":                 func(r *http.Request) { r.ContentLength = 3 },
		"chunked":                func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		"leading zero cursor":    func(r *http.Request) { r.URL.RawQuery = "after_seq=01" },
		"oversized cursor":       func(r *http.Request) { r.URL.RawQuery = "after_seq=1234567890123456789" },
		"repeated cursor":        func(r *http.Request) { r.URL.RawQuery = "after_seq=0&after_seq=5" },
		"escaped query":          func(r *http.Request) { r.URL.RawQuery = "after%5Fseq=0" },
		"POST":                   func(r *http.Request) { r.Method = http.MethodPost },
		"escaped path":           func(r *http.Request) { r.URL.RawPath = "/v1/bus/bus_doc_activity_canary%2Fevents" },
		"case-variant bus":       func(r *http.Request) { r.URL.Path = "/v1/bus/BUS_DOC_ACTIVITY_CANARY/events" },
		"prefix of another bus":  func(r *http.Request) { r.URL.Path = "/v1/bus/bus_doc_activity_canary2/events" },
		"double slash":           func(r *http.Request) { r.URL.Path = "/v1/bus//bus_doc_activity_canary/events" },
		"no grant header at all": func(r *http.Request) { r.Header.Del(GrantHeaderName) },
	}
	for name, mutate := range cases {
		r := base()
		mutate(r)
		if hookCanaryEventsRead(hook, r) {
			t.Errorf("%s: allowed; want refused", name)
		}
	}

	grants := map[string]*IdentityGrant{
		"nil":                     nil,
		"another surface":         {GrantID: "g-fake", Surface: "stage-studio", Scope: []string{ScopeHook}},
		"hook surface, no scope":  {GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeRelaySend}},
		"hook surface, bus:read":  {GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeBusRead}},
		"hook-like surface":       {GrantID: "g-fake", Surface: hookGrantSurface + "-fake", Scope: []string{ScopeHook}},
		"hook surface, no scopes": {GrantID: "g-fake", Surface: hookGrantSurface},
	}
	for name, g := range grants {
		if hookCanaryEventsRead(g, base()) {
			t.Errorf("grant %s: allowed; want refused (only the hook grant qualifies)", name)
		}
	}
}
