package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// corsTestMod3Origin is the mod3 dashboard origin the CORS tests configure as
// mod3_url, mirroring LoadConfig's production default.
const corsTestMod3Origin = "http://localhost:7860"

// newCORSTestServer is newTestServer with mod3_url set, so the mod3 dashboard
// origin is a trusted cross-origin consumer as it is in production.
func newCORSTestServer(t *testing.T) *Server {
	t.Helper()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.Mod3URL = corsTestMod3Origin
	nucleus := makeNucleus("Test", "unit-tester")
	return NewServer(cfg, nucleus, NewProcess(cfg, nucleus))
}

// TestCORSPreflight_OKStatus verifies that an OPTIONS preflight returns
// 204 No Content with the expected Access-Control-* headers. The handler
// under test is the wrapped server handler (mux + CORS middleware).
func TestCORSPreflight_OKStatus(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	req := httptest.NewRequest(http.MethodOptions, "/v1/channel-sessions/register", nil)
	req.Header.Set("Origin", "http://localhost:7860")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Content-Type")

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d; want 204", w.Code)
	}
	// All allow-* headers should be present on the preflight response.
	wantHeaders := map[string]string{
		"Access-Control-Allow-Methods": "GET, POST, PATCH, PUT, DELETE, OPTIONS",
		// x-api-key + anthropic-version: an Anthropic-SDK client in a browser
		// sends both and the grant gate now accepts x-api-key as a carrier.
		"Access-Control-Allow-Headers": "Content-Type, Mcp-Session-Id, X-Workspace-Root, Authorization, X-Cogos-Grant, x-api-key, anthropic-version",
		"Access-Control-Max-Age":       "86400",
	}
	for h, want := range wantHeaders {
		if got := w.Header().Get(h); got != want {
			t.Errorf("%s = %q; want %q", h, got, want)
		}
	}
}

// TestCORSPreflight_AllowsGrantHeader is the regression test for the
// write-route grant-auth gate (serve_grant_auth.go): a legitimate
// cross-origin loopback consumer (mod3 dashboard on :7860, canvas, THESEUS)
// that attaches X-Cogos-Grant to a write request first triggers a browser
// preflight asking whether that header is allowed. Before this fix the
// static Access-Control-Allow-Headers list did not include it, so the
// preflight failed at the browser and the real write never left the client.
func TestCORSPreflight_AllowsGrantHeader(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	req := httptest.NewRequest(http.MethodOptions, "/v1/identity/grants", nil)
	req.Header.Set("Origin", "http://localhost:7860")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type, x-cogos-grant")

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d; want 204", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:7860" {
		t.Errorf("Allow-Origin = %q; want the echoed mod3 origin", got)
	}
	allowHeaders := w.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(strings.ToLower(allowHeaders), "x-cogos-grant") {
		t.Errorf("Access-Control-Allow-Headers = %q; want it to include X-Cogos-Grant so the preflight for a grant-bearing write succeeds", allowHeaders)
	}
}

// TestCORSPreflight_AllowsBrowserOrigin verifies that a preflight from a
// trusted origin echoes the Origin header (not "*") so credentialed requests
// can round-trip, and sets Allow-Credentials. Trusted: the configured mod3
// origin (and its other loopback spellings on the same port) and the kernel's
// own origin for the request's Host.
func TestCORSPreflight_AllowsBrowserOrigin(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	for _, tc := range []struct{ origin, host string }{
		{"http://localhost:7860", "127.0.0.1:6931"}, // mod3_url
		{"http://127.0.0.1:7860", "127.0.0.1:6931"}, // mod3_url, other loopback spelling
		{"http://[::1]:7860", "127.0.0.1:6931"},     // mod3_url, IPv6 loopback
		{"http://127.0.0.1:6931", "127.0.0.1:6931"}, // own origin
		{"http://localhost:6931", "127.0.0.1:6931"}, // own origin, other loopback spelling
		{"http://[::1]:6931", "[::1]:6931"},         // own origin over IPv6
		{"http://localhost", "localhost"},           // own origin, default port
		{"http://example.com", "example.com"},       // own origin, listed name
	} {
		tc := tc
		t.Run(tc.origin+"@"+tc.host, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodOptions, "/v1/manifest", nil)
			req.Host = tc.host
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Access-Control-Request-Method", "GET")

			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("Allow-Origin = %q; want %q (echo for a trusted origin)", got, tc.origin)
			}
			if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Errorf("Allow-Credentials = %q; want %q (echo origin enables credentials)", got, "true")
			}
			if got := w.Header().Get("Vary"); got != "Origin" {
				t.Errorf("Vary = %q; want %q", got, "Origin")
			}
		})
	}
}

// TestCORS_OtherLocalhostPortsNotEchoed is the regression test for the
// credentialed echo: corsMiddleware used to echo ANY http://localhost:PORT or
// 127.0.0.1:PORT origin with Access-Control-Allow-Credentials: true, so any
// page served from any local port could read the content tier. An untrusted
// loopback origin now gets nothing on a content route and "*" without
// credentials on a permissive one, on the preflight and the real request.
func TestCORS_OtherLocalhostPortsNotEchoed(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	for _, origin := range []string{
		"http://localhost:5173",
		"http://127.0.0.1:8000",
		"http://[::1]:3000",
		"https://localhost:7860", // mod3's port, wrong scheme
		"http://localhost",
		"http://127.0.0.2:6931", // loopback, but not the port the request arrived on
	} {
		for _, method := range []string{http.MethodOptions, http.MethodGet} {
			// Content route: no Allow-Origin at all.
			req := httptest.NewRequest(method, "/v1/ledger", nil)
			req.Host = "127.0.0.1:6932"
			req.RemoteAddr = "127.0.0.1:9999"
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", "GET")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s /v1/ledger from %s: Allow-Origin = %q; want empty", method, origin, got)
			}
			if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s /v1/ledger from %s: Allow-Credentials = %q; want empty", method, origin, got)
			}

			// Permissive route: "*" and never credentials.
			req2 := httptest.NewRequest(method, "/v1/manifest", nil)
			req2.Host = "127.0.0.1:6932"
			req2.Header.Set("Origin", origin)
			req2.Header.Set("Access-Control-Request-Method", "GET")
			w2 := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w2, req2)
			if got := w2.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Errorf("%s /v1/manifest from %s: Allow-Origin = %q; want %q", method, origin, got, "*")
			}
			if got := w2.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s /v1/manifest from %s: Allow-Credentials = %q; want empty with *", method, origin, got)
			}
		}
	}
}

// TestCORS_ConfiguredOriginTrusted pins cors_origins: a listed origin is
// echoed with credentials on the content tier; its loopback twins on the same
// port match, other ports and schemes do not.
func TestCORS_ConfiguredOriginTrusted(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.CORSOrigins = []string{"https://dash.example.internal", "http://127.0.0.1:5173/", "not an origin"}
	nucleus := makeNucleus("Test", "unit-tester")
	srv := NewServer(cfg, nucleus, NewProcess(cfg, nucleus))

	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{"https://dash.example.internal", true},
		{"https://DASH.example.internal", true},
		{"http://dash.example.internal", false},
		{"https://dash.example.internal:8443", false},
		{"http://localhost:5173", true},
		{"http://[::1]:5173", true},
		{"http://localhost:5174", false},
		{"http://evil.example.com", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/ledger", nil)
		req.Host = "127.0.0.1:6931"
		req.RemoteAddr = "127.0.0.1:9999"
		req.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		got := w.Header().Get("Access-Control-Allow-Origin")
		if tc.want && got != tc.origin {
			t.Errorf("%s: Allow-Origin = %q; want echo", tc.origin, got)
		}
		if !tc.want && got != "" {
			t.Errorf("%s: Allow-Origin = %q; want empty", tc.origin, got)
		}
		if gotC := w.Header().Get("Access-Control-Allow-Credentials"); (gotC == "true") != tc.want {
			t.Errorf("%s: Allow-Credentials = %q; want credentials only when trusted", tc.origin, gotC)
		}
	}
}

// TestCORSPreflight_NonLoopbackOriginGetsStar verifies the widening
// fallback for non-loopback origins (future pod/Tailnet deployments).
// Note: the kernel binds loopback by default, so this path is mostly
// about not breaking future non-dev deployments.
func TestCORSPreflight_NonLoopbackOriginGetsStar(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	req := httptest.NewRequest(http.MethodOptions, "/v1/manifest", nil)
	req.Header.Set("Origin", "http://evil.example.com")

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Allow-Origin = %q; want %q (widen for non-loopback)", got, "*")
	}
	// Allow-Credentials must not be set for star origin.
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Allow-Credentials = %q; want empty (star + credentials is illegal)", got)
	}
}

// TestCORSHeaders_OnRealGET verifies that a real (non-preflight) GET
// response still carries Access-Control-Allow-Origin when an Origin
// header is present. Uses /v1/manifest which is known to return 200.
func TestCORSHeaders_OnRealGET(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/manifest", nil)
	req.Header.Set("Origin", "http://localhost:7860")

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:7860" {
		t.Errorf("Allow-Origin = %q; want echo of the mod3 origin", got)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type = %q; want application/json (handler must still run)",
			w.Header().Get("Content-Type"))
	}
}

// TestCORSHeaders_NoOriginNoChange verifies that requests without an
// Origin header (curl, MCP CLI, same-origin fetches) are untouched —
// no CORS headers are added, and the underlying handler still runs.
func TestCORSHeaders_NoOriginNoChange(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/manifest", nil)
	// Deliberately no Origin header.

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Allow-Origin = %q; want empty (no Origin header should skip CORS)", got)
	}
}

// TestParseOrigin_Table unit-tests the Origin parser corsMiddleware's trust
// decision rests on.
func TestParseOrigin_Table(t *testing.T) {
	t.Parallel()
	cases := []struct {
		origin string
		ok     bool
		want   parsedOrigin
	}{
		{"http://localhost", true, parsedOrigin{"http", "localhost", "80"}},
		{"http://localhost:7860", true, parsedOrigin{"http", "localhost", "7860"}},
		{"https://127.0.0.1", true, parsedOrigin{"https", "127.0.0.1", "443"}},
		{"http://[::1]:6931", true, parsedOrigin{"http", "::1", "6931"}},
		{"HTTP://Dash.Example.Internal.", true, parsedOrigin{"http", "dash.example.internal", "80"}},
		{"http://dash.example.internal/", true, parsedOrigin{"http", "dash.example.internal", "80"}},
		{"http://[::1]evil.example.com", false, parsedOrigin{}},
		{"http://[127.0.0.1]", false, parsedOrigin{}},
		{"http://user@localhost", false, parsedOrigin{}},
		{"http://localhost/path", false, parsedOrigin{}},
		{"http://localhost:port", false, parsedOrigin{}},
		{"", false, parsedOrigin{}},
		{"null", false, parsedOrigin{}},
		{"file://", false, parsedOrigin{}},
		{"ftp://localhost", false, parsedOrigin{}},
	}
	for _, tc := range cases {
		got, ok := parseOrigin(tc.origin)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseOrigin(%q) = %+v, %v; want %+v, %v", tc.origin, got, ok, tc.want, tc.ok)
		}
	}
}

// ── content/credential routes: loopback-only CORS (#507 rounds 4 + 5) ──

// TestIsLoopbackOnlyPath covers the prefix matcher for the corsLoopbackOnly
// tier. As with isDebugPath the negative cases carry the weight: a bare
// strings.HasPrefix("/v1/ledger") would also swallow an unrelated future
// /v1/ledgering route and silently downgrade its CORS. The /v1/context pair
// pins the tier edge inside one route family: the GET fovea list (paths and
// scores) stays permissive while the rendered-text sibling is tiered.
func TestIsLoopbackOnlyPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want bool
	}{
		// Round 4 originals.
		{"/v1/conversation", true},
		{"/v1/ledger", true},
		{"/v1/events", true},
		{"/v1/events/stream", true},
		{"/v1/tool-calls", true},
		{"/v1/conversation/", true},
		// Round 5 sweep.
		{"/v1/cogdoc/read", true},
		{"/v1/cogdoc", true},
		{"/memory/read", true},
		{"/memory/search", true},
		{"/v1/bus/somebus/events", true},
		{"/v1/bus/events", true},
		{"/v1/sessions", true},
		{"/v1/sessions/abc/context", true},
		{"/v1/handoffs", true},
		{"/v1/blocks/manifest", true},
		{"/v1/blobs/sha256:abc", true},
		{"/v1/claude-code/projects", true},
		{"/v1/identity/grants/current", true},
		{"/v1/config", true},
		{"/v1/dispatch-jobs/j1", true},
		{"/v1/agents/root", true},
		{"/v1/agent/traces", true},
		{"/v1/skills/foo/exec", true},
		{"/mcp", true},
		{"/v1/chat/completions", true},
		{"/v1/managed-sessions", true},
		{"/v1/managed-sessions/s1/events", true},
		{"/v1/messages", true},
		{"/v1/responses", true},
		{"/v1/responses/resp_x", true},
		{"/v1/context/foveated", true},
		{"/v1/peer-awareness", true},
		{"/v1/assets", true},
		{"/v1/assets/abc", true},
		// Round 6: run-log surfaces whose rows carry model-emitted content
		// (ToolArgs in proprioceptive.jsonl, prompt/query previews in the
		// kernel slog; /v1/traces includes the proprioceptive source via
		// source=all).
		{"/v1/proprioceptive", true},
		{"/v1/traces", true},
		{"/v1/kernel-log", true},
		// Private-state routes that had defaulted to permissive.
		{"/v1/rooms", true},
		{"/v1/rooms/r1/entries", true},
		{"/v1/runs", true},
		{"/v1/runs/events", true},
		{"/v1/pairing/requests", true},
		{"/v1/stage/keys/list", true},
		{"/v1/stage/import/x", true},
		{"/ui/name/", true},
		{"/v1/ui/artifacts", true},
		{"/v1/stage-ui/stats", false},
		{"/uix", false},
		// The tier edge inside /v1/context.
		{"/v1/context", false},
		{"/v1/context/", false},
		// Telemetry and metadata stay permissive.
		{"/v1/manifest", false},
		{"/metrics", false},
		{"/v1/vitals", false},
		{"/v1/hud/state", true}, // field view / transcript resolver: LOOP
		{"/v1/resolve", false},
		{"/v1/uri/resolve", true}, // field view / transcript resolver: LOOP
		{"/v1/channel-sessions", false},
		{"/v1/channels/ch1/peers", false},
		{"/v1/constellation/fovea", true}, // field view / transcript resolver: LOOP
		{"/v1/observer/state", true},      // field view / transcript resolver: LOOP
		{"/v1/services", false},
		{"/health", false},
		// Separator discipline: string-prefixed but different routes.
		{"/v1/ledgering", false},
		{"/v1/eventsource", false},
		{"/v1/conversations", false},
		{"/v1/session", false},
		{"/v1/agentx", false},
		{"/v1/configs", false},
		{"/v1/kernel/rates", false}, // sibling of /v1/kernel-log, stays META
		{"/v1/tracesx", false},
		{"/mcpx", false},
		{"/memoryx", false},
		{"/", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isLoopbackOnlyPath(tc.path); got != tc.want {
			t.Errorf("isLoopbackOnlyPath(%q) = %v; want %v", tc.path, got, tc.want)
		}
	}
}

// TestCORSPolicyForPath pins the tier assignment itself, so a future edit that
// moves a path between isDebugPath and isSessionDataPath is visible.
func TestCORSPolicyForPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want corsPolicy
	}{
		{"/debug/pprof/heap", corsNone},
		{"/v1/debug/last", corsNone},
		{"/v1/conversation", corsLoopbackOnly},
		{"/v1/ledger", corsLoopbackOnly},
		{"/v1/events", corsLoopbackOnly},
		{"/v1/tool-calls", corsLoopbackOnly},
		{"/v1/cogdoc/read", corsLoopbackOnly},
		{"/v1/identity/grants/current", corsLoopbackOnly},
		{"/v1/blocks/manifest", corsLoopbackOnly},
		{"/mcp", corsLoopbackOnly},
		{"/v1/context/foveated", corsLoopbackOnly},
		{"/v1/proprioceptive", corsLoopbackOnly},
		{"/v1/traces", corsLoopbackOnly},
		{"/v1/kernel-log", corsLoopbackOnly},
		{"/v1/context", corsPermissive},
		{"/v1/manifest", corsPermissive},
		{"/v1/channel-sessions/register", corsPermissive},
		{"/metrics", corsPermissive},
		{"/v1/vitals", corsPermissive},
		{"/", corsPermissive},
	}
	for _, tc := range cases {
		if got := corsPolicyForPath(tc.path); got != tc.want {
			t.Errorf("corsPolicyForPath(%q) = %v; want %v", tc.path, got, tc.want)
		}
	}
}

// sessionDataTestRoutes are the corsLoopbackOnly routes exercised end-to-end
// through the wrapped handler with handler-level assertions (JSON answers,
// no 403). Routes whose handlers need setup (MCP sessions, live buses) or
// hold the connection (SSE streams) are covered by the header-only loop in
// TestLoopbackOnlyTier_AllPrefixes and the unit table above instead.
var sessionDataTestRoutes = []string{
	"/v1/conversation",
	"/v1/ledger",
	"/v1/events",
	"/v1/tool-calls",
	"/v1/cogdoc/read",
	// Round 6: run-log surfaces whose rows carry model-emitted tool args
	// and prompt/query previews. All three answer 200 JSON on a fresh
	// workspace (absent files → empty entries), so the handler-level
	// assertions hold without setup.
	"/v1/proprioceptive",
	"/v1/traces",
	"/v1/kernel-log",
}

// TestSessionDataRoutes_RemoteOriginGetsNoAllowOrigin is the regression test
// for the round-4 finding. Before the fix, corsMiddleware's non-loopback "*"
// fallback meant any page the operator visited could run
// fetch('http://127.0.0.1:6931/v1/ledger').then(r => r.json()) — a simple GET,
// no preflight — and read the full cross-session event ledger, or hit
// /v1/conversation for the live session's untruncated turn text. Without an
// Access-Control-Allow-Origin the browser refuses the read.
func TestSessionDataRoutes_RemoteOriginGetsNoAllowOrigin(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	for _, path := range sessionDataTestRoutes {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:9999"
		req.Header.Set("Origin", "http://evil.example.com")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q; want empty so a cross-origin page cannot read the body", path, got)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Credentials = %q; want empty", path, got)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Errorf("%s: Vary = %q; want %q so a cache cannot replay a loopback-blessed response", path, got, "Origin")
		}
	}
}

// TestSessionDataRoutes_PreflightRemoteOriginGetsNoAllowOrigin covers the
// non-simple-request path: a preflight from a remote origin must not be
// answered with an allow-origin, or the follow-up request would be permitted
// to read the body.
func TestSessionDataRoutes_PreflightRemoteOriginGetsNoAllowOrigin(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	for _, path := range sessionDataTestRoutes {
		req := httptest.NewRequest(http.MethodOptions, path, nil)
		req.Header.Set("Origin", "http://evil.example.com")
		req.Header.Set("Access-Control-Request-Method", "GET")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: preflight Access-Control-Allow-Origin = %q; want empty", path, got)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("%s: preflight Access-Control-Allow-Credentials = %q; want empty", path, got)
		}
	}
}

// TestSessionDataRoutes_LoopbackOriginStillAllowed is the other half of the
// contract: the fix must not break the trusted consumers — the mod3 dashboard
// (mod3_url) on another port, and the kernel's own pages. Their Origin is
// still echoed, credentials are still advertised, and the handler still runs.
func TestSessionDataRoutes_LoopbackOriginStillAllowed(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	for _, path := range sessionDataTestRoutes {
		for _, tc := range []struct{ origin, host string }{
			{"http://localhost:7860", "127.0.0.1:6931"},
			{"http://127.0.0.1:6931", "127.0.0.1:6931"},
			{"http://[::1]:6931", "localhost:6931"},
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = tc.host
			req.RemoteAddr = "127.0.0.1:9999"
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("%s from %s: Allow-Origin = %q; want the echoed trusted origin", path, tc.origin, got)
			}
			if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Errorf("%s from %s: Allow-Credentials = %q; want %q", path, tc.origin, got, "true")
			}
			if w.Code == http.StatusForbidden {
				t.Errorf("%s from %s: got 403 — the loopback-only CORS tier must not gate the handler", path, tc.origin)
			}
		}
	}
}

// TestSessionDataRoutes_SameOriginAndCLIUnaffected pins that dropping the star
// fallback costs same-origin browser clients and non-browser clients nothing:
// with no Origin header there was never an Access-Control-Allow-Origin to
// begin with, and the handler must still answer.
func TestSessionDataRoutes_SameOriginAndCLIUnaffected(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	for _, path := range sessionDataTestRoutes {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:9999"
		// Same-origin browser fetch: Referer, no Origin. Also the curl /
		// MCP-CLI shape.
		req.Header.Set("Referer", "http://127.0.0.1:6931/")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Allow-Origin = %q; want empty (no Origin header)", path, got)
		}
		if w.Code == http.StatusForbidden {
			t.Errorf("%s: got 403 — same-origin and CLI clients must still reach the handler", path)
		}
		if !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s: Content-Type = %q; want the handler's JSON response", path, w.Header().Get("Content-Type"))
		}
	}
}

// TestLoopbackOnlyTier_AllPrefixes sweeps EVERY prefix in
// loopbackOnlyPrefixes end-to-end with header-only assertions, so a prefix
// listed in the tier cannot silently fail to take effect (e.g. a typo'd
// entry). Handler status is deliberately not asserted — some handlers 400 or
// 404 without setup, some (config) 403 when their feature is disabled; the
// middleware sets its headers before the handler runs either way.
func TestLoopbackOnlyTier_AllPrefixes(t *testing.T) {
	t.Parallel()
	srv := newCORSTestServer(t)

	for _, prefix := range loopbackOnlyPrefixes {
		// Remote origin: no allow-origin, ever.
		req := httptest.NewRequest(http.MethodGet, prefix, nil)
		req.RemoteAddr = "127.0.0.1:9999"
		req.Header.Set("Origin", "http://evil.example.com")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s from remote origin: Allow-Origin = %q; want empty", prefix, got)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Errorf("%s from remote origin: Vary = %q; want %q", prefix, got, "Origin")
		}

		// Untrusted loopback origin (another local port): no allow-origin.
		req3 := httptest.NewRequest(http.MethodGet, prefix, nil)
		req3.RemoteAddr = "127.0.0.1:9999"
		req3.Header.Set("Origin", "http://localhost:5173")
		w3 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w3, req3)
		if got := w3.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s from an untrusted local port: Allow-Origin = %q; want empty", prefix, got)
		}

		// Trusted origin (mod3_url): still echoed.
		req2 := httptest.NewRequest(http.MethodGet, prefix, nil)
		req2.RemoteAddr = "127.0.0.1:9999"
		req2.Header.Set("Origin", corsTestMod3Origin)
		w2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w2, req2)
		if got := w2.Header().Get("Access-Control-Allow-Origin"); got != corsTestMod3Origin {
			t.Errorf("%s from the mod3 origin: Allow-Origin = %q; want the echoed origin", prefix, got)
		}
	}
}

// TestCORSPermissiveRoutesKeepStarFallback guards the blast radius: the tier
// split must not change anything for the routes that are not content or
// credential surfaces. /v1/channel-sessions/register is the mod3 dashboard's
// cross-origin POST that motivated this middleware in the first place.
func TestCORSPermissiveRoutesKeepStarFallback(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	for _, path := range []string{"/v1/manifest", "/health"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "http://evil.example.com")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("%s: Allow-Origin = %q; want %q (permissive tier unchanged)", path, got, "*")
		}
	}
}
