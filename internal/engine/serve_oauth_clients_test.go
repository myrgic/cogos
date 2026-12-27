package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Golden bodies captured from stage-python oauth_clients.py (611027f) through
// Starlette's JSONResponse, with STAGE_OAUTH_RESOURCE=https://stage.example.test/mcp
// and no STAGE_OAUTH_*_REDIRECT_URI set:
//
//	.venv/bin/python -c 'import os; os.environ["STAGE_OAUTH_RESOURCE"]="https://stage.example.test/mcp";
//	  import oauth_clients as oc; from starlette.responses import JSONResponse;
//	  [print(JSONResponse(oc.document(c)).body.decode()) for c in oc.CLIENTS if oc.served(c)]'
//
// The production values, from a live GET http://127.0.0.1:7872/oauth/clients/{dsh,cog-codex},
// differ only in the host (stage.myrgic.com).
const (
	goldenPyDSH = `{"client_id":"https://stage.example.test/oauth/clients/dsh","client_name":"DeepSeek Harness (stage bridge)",` +
		`"redirect_uris":["https://dsh.myrgic.com/oauth/stage-bridge/callback"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
	goldenPyCodex = `{"client_id":"https://stage.example.test/oauth/clients/cog-codex","client_name":"Cog Codex",` +
		`"redirect_uris":["http://127.0.0.1:14673/callback/yg4stctw29e7"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
	// Python, with STAGE_OAUTH_DSH_REDIRECT_URI="https://x.test/cb?a=1&b=<é>":
	// Starlette does not HTML-escape and keeps non-ASCII literal.
	goldenPyDSHEscapes = `{"client_id":"https://stage.example.test/oauth/clients/dsh","client_name":"DeepSeek Harness (stage bridge)",` +
		`"redirect_uris":["https://x.test/cb?a=1&b=<é>"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
)

var oauthClientRedirectEnvs = []string{
	"STAGE_OAUTH_DSH_REDIRECT_URI", "STAGE_OAUTH_COG_DUET_REDIRECT_URI", "STAGE_OAUTH_COG_CODEX_REDIRECT_URI",
	"STAGE_OAUTH_STAGE_WEB_REDIRECT_URI", "STAGE_OAUTH_STAGE_ANDROID_REDIRECT_URI",
}

// clearOAuthClientEnv unsets the redirect env vars for the test.
func clearOAuthClientEnv(t *testing.T) {
	t.Helper()
	for _, k := range oauthClientRedirectEnvs {
		t.Setenv(k, "")
	}
}

func oauthClientGet(t *testing.T, mux *http.ServeMux, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestOAuthClients_RegistryMirrorsStage(t *testing.T) {
	want := []struct{ key, path, env string }{
		{"dsh", "/oauth/clients/dsh", "STAGE_OAUTH_DSH_REDIRECT_URI"},
		{"cog-duet", "/oauth/clients/cog-duet", "STAGE_OAUTH_COG_DUET_REDIRECT_URI"},
		{"cog-codex", "/oauth/clients/cog-codex", "STAGE_OAUTH_COG_CODEX_REDIRECT_URI"},
		{"stage-web", "/oauth/clients/stage-web", "STAGE_OAUTH_STAGE_WEB_REDIRECT_URI"},
		{"stage-android", "/oauth/clients/stage-android", "STAGE_OAUTH_STAGE_ANDROID_REDIRECT_URI"},
	}
	if len(oauthStageClients) != len(want) {
		t.Fatalf("%d clients, want %d", len(oauthStageClients), len(want))
	}
	for i, w := range want {
		c := oauthStageClients[i]
		if c.Key != w.key || c.Path != w.path || c.RedirectEnv != w.env {
			t.Errorf("client %d = %+v, want %+v", i, c, w)
		}
	}
	if d := oauthStageClients[1].DefaultRedirect; d != "" {
		t.Errorf("cog-duet must have no default redirect (operator input), has %q", d)
	}
}

func TestOAuthClients_DocumentsMatchPythonBytes(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true) // Issuer https://stage.example.test/, Resource derived
	for _, c := range []struct{ path, golden string }{
		{"/oauth/clients/dsh", goldenPyDSH},
		{"/oauth/clients/cog-codex", goldenPyCodex},
	} {
		rec := oauthClientGet(t, mux, "GET", c.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", c.path, rec.Code)
		}
		if got := rec.Body.String(); got != c.golden {
			t.Errorf("GET %s body differs from the stage's:\n got %s\nwant %s", c.path, got, c.golden)
		}
		for k, v := range map[string]string{
			"Content-Type": "application/json", "Cache-Control": "no-cache", "Access-Control-Allow-Origin": "*",
		} {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("GET %s %s = %q, want %q", c.path, k, got, v)
			}
		}
	}

	t.Setenv("STAGE_OAUTH_DSH_REDIRECT_URI", "https://x.test/cb?a=1&b=<é>")
	if got := oauthClientGet(t, mux, "GET", "/oauth/clients/dsh").Body.String(); got != goldenPyDSHEscapes {
		t.Errorf("escaping differs from Starlette's:\n got %s\nwant %s", got, goldenPyDSHEscapes)
	}
}

func TestOAuthClients_ClientIDIsTheServedURL(t *testing.T) {
	clearOAuthClientEnv(t)
	t.Setenv("STAGE_OAUTH_COG_DUET_REDIRECT_URI", "https://claude.ai/api/mcp/auth_callback")
	for _, resource := range []string{"https://stage.example.test/mcp", "https://other.example.test/mcp/", "https://h.example.test:8443/x/mcp"} {
		cfg := &Config{WorkspaceRoot: "/nonexistent-oauth-test"}
		cfg.OAuth = OAuthConfig{Enabled: true, Issuer: "https://issuer.example.test", Resource: resource}
		s := &Server{cfg: cfg}
		mux := http.NewServeMux()
		s.registerOAuthRoutes(mux)
		ts := httptest.NewServer(mux)
		origin, _ := oauthClientOrigin(strings.TrimRight(resource, "/"))
		for _, c := range oauthStageClients {
			resp, err := http.Get(ts.URL + c.Path)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s %s = %d", resource, c.Path, resp.StatusCode)
			}
			// The public URL of this route is origin+path; parseClientMetadata is
			// the kernel's own byte-for-byte client_id check.
			if _, err := parseClientMetadata(origin+c.Path, body); err != nil {
				t.Errorf("%s %s: kernel validation refused its own document: %v", resource, c.Path, err)
			}
		}
		ts.Close()
	}
}

func TestOAuthClients_CogDuetNotServedUntilConfigured(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true)
	if rec := oauthClientGet(t, mux, "GET", "/oauth/clients/cog-duet"); rec.Code != http.StatusNotFound || rec.Body.Len() != 0 {
		t.Fatalf("unconfigured cog-duet = %d %q, want an empty 404", rec.Code, rec.Body.String())
	}
	t.Setenv("STAGE_OAUTH_COG_DUET_REDIRECT_URI", "  https://claude.ai/api/mcp/auth_callback\x1c\n")
	rec := oauthClientGet(t, mux, "GET", "/oauth/clients/cog-duet")
	want := `{"client_id":"https://stage.example.test/oauth/clients/cog-duet","client_name":"Cog Duet",` +
		`"redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}` // Python, same env
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Errorf("configured cog-duet = %d %s, want 200 %s", rec.Code, rec.Body.String(), want)
	}
}

func TestOAuthClients_RedirectEnvPrecedenceMatchesPython(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true)
	// Python: (os.environ.get(env) or default or "").strip()
	// empty -> default (served); whitespace -> stripped to "" (NOT served).
	t.Setenv("STAGE_OAUTH_COG_CODEX_REDIRECT_URI", "")
	if rec := oauthClientGet(t, mux, "GET", "/oauth/clients/cog-codex"); rec.Code != http.StatusOK {
		t.Errorf("empty env: %d, want 200 with the default", rec.Code)
	}
	t.Setenv("STAGE_OAUTH_COG_CODEX_REDIRECT_URI", "   ")
	if rec := oauthClientGet(t, mux, "GET", "/oauth/clients/cog-codex"); rec.Code != http.StatusNotFound {
		t.Errorf("whitespace env: %d, want 404 (Python's served() is false)", rec.Code)
	}
	t.Setenv("STAGE_OAUTH_COG_CODEX_REDIRECT_URI", "http://127.0.0.1:1/cb")
	rec := oauthClientGet(t, mux, "GET", "/oauth/clients/cog-codex")
	if !strings.Contains(rec.Body.String(), `"redirect_uris":["http://127.0.0.1:1/cb"]`) {
		t.Errorf("env override not used: %s", rec.Body.String())
	}
}

func TestOAuthClients_MethodsAndUnknownPaths(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true)
	if rec := oauthClientGet(t, mux, "HEAD", "/oauth/clients/dsh"); rec.Code != http.StatusOK {
		t.Errorf("HEAD = %d, want 200", rec.Code)
	}
	rec := oauthClientGet(t, mux, "POST", "/oauth/clients/dsh")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST = %d Allow=%q, want 405 Allow: GET, HEAD", rec.Code, rec.Header().Get("Allow"))
	}
	for _, p := range []string{"/oauth/clients/nope", "/oauth/clients/", "/oauth/clients/dsh/x"} {
		if rec := oauthClientGet(t, mux, "GET", p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
		}
	}
}

func TestOAuthClients_OffWhenOAuthDisabled(t *testing.T) {
	_, mux := newOAuthTestServer(false)
	if rec := oauthClientGet(t, mux, "GET", "/oauth/clients/dsh"); rec.Code != http.StatusNotFound {
		t.Errorf("oauth disabled: GET = %d, want 404", rec.Code)
	}
}

// Candidate only: the public stage_ui listener must still proxy these paths to
// the Python stage. Flipping this is the cutover, not this change.
func TestOAuthClients_NotOnPublicListenerYet(t *testing.T) {
	for _, c := range oauthStageClients {
		if isOAuthListenerPath(c.Path) {
			t.Errorf("%s is on the public listener allowlist; the cutover is a separate step", c.Path)
		}
	}
}

// The documents pass the kernel's whole /authorize client check: served over
// TLS, fetched by the real SSRF-guarded fetcher, and each redirect_uri on the
// live kernel.yaml oauth.redirect_uris allowlist (copied below).
func TestOAuthClients_AcceptedByKernelFetcherAndAllowlist(t *testing.T) {
	clearOAuthClientEnv(t)
	cfg := &Config{WorkspaceRoot: "/nonexistent-oauth-test"}
	cfg.OAuth = OAuthConfig{Enabled: true, Issuer: "https://stage.myrgic.com", Resource: "https://stage.myrgic.com/mcp"}
	s := &Server{cfg: cfg}
	mux := http.NewServeMux()
	s.registerOAuthRoutes(mux)
	liveRedirectAllowlist := []string{ // .cog/config/kernel.yaml oauth.redirect_uris, 2026-12-13
		"https://claude.ai/api/mcp/auth_callback",
		"https://dsh.myrgic.com/oauth/stage-bridge/callback",
		"https://chatgpt.com/connector/oauth/xpkWNdN9JZkc",
		"http://127.0.0.1:14673/callback/yg4stctw29e7",
	}
	host := newFakeCIMDHostNamed(t, "stage.myrgic.com", "", "")
	host.setHandler(mux.ServeHTTP)
	for _, c := range []string{"dsh", "cog-codex"} {
		fe := newOAuthClientMetadataFetcher()
		host.wire(t, fe)
		id := "https://stage.myrgic.com/oauth/clients/" + c
		m, err := fe.Fetch(context.Background(), id, []string{"stage.myrgic.com"})
		if err != nil {
			t.Fatalf("%s: kernel fetcher refused the kernel's document: %v", c, err)
		}
		for _, u := range m.RedirectURIs {
			if !oauthRedirectAllowed(liveRedirectAllowlist, u) {
				t.Errorf("%s: redirect %q is not on oauth.redirect_uris", c, u)
			}
		}
	}
}

// pyCIMDDifferential is stage-python's own output for edge-case redirect
// strings: each "in" set as STAGE_OAUTH_DSH_REDIRECT_URI with
// STAGE_OAUTH_RESOURCE=https://stage.example.test/mcp, then oauth_clients.served
// and JSONResponse(oauth_clients.document(c)).body (null when not served).
// Covers U+2028/U+2029 (which encoding/json escapes and Starlette does not),
// C0/C1 controls, \x1c-\x1f and Unicode spaces at the edges and inside, a
// literal backslash-u2028 text, astral and combining characters, and HTML
// characters. Regenerate with the stage venv; the escapes below are ASCII JSON.
const pyCIMDDifferential = `[
 {
  "in": "a\u2028b\u2029c",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"a\u2028b\u2029c\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "x\u0085y\u00a0z\u3000w",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"x\u0085y\u00a0z\u3000w\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "q\u001cr\u001fs",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"q\\u001cr\\u001fs\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\u0001\u0007\b\u000b\f\u000e\u001b\u007f",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"\\u0001\\u0007\\b\\u000b\\f\\u000e\\u001b\u007f\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "t\tn\nr\rb\bf\f",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"t\\tn\\nr\\rb\\bf\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "quote\"back\\slash/sl",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"quote\\\"back\\\\slash/sl\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\\u2028 literal",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"\\\\u2028 literal\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "emoji\ud83d\ude00",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"emoji\ud83d\ude00\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "e\u0301",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"e\u0301\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "<>&'",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"<>&'\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\u0085lead",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"lead\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "trail\u2029",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"trail\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\u200bzw",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"\u200bzw\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\ufeffbom",
  "served": true,
  "body": "{\"client_id\":\"https://stage.example.test/oauth/clients/dsh\",\"client_name\":\"DeepSeek Harness (stage bridge)\",\"redirect_uris\":[\"\ufeffbom\"],\"token_endpoint_auth_method\":\"none\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
 },
 {
  "in": "\u001c",
  "served": false,
  "body": null
 },
 {
  "in": "\u00a0",
  "served": false,
  "body": null
 },
 {
  "in": "\u2028",
  "served": false,
  "body": null
 }
]`

func TestOAuthClients_DifferentialAgainstPython(t *testing.T) {
	var cases []struct {
		In     string  `json:"in"`
		Served bool    `json:"served"`
		Body   *string `json:"body"`
	}
	if err := json.Unmarshal([]byte(pyCIMDDifferential), &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 15 {
		t.Fatalf("differential table has %d cases", len(cases))
	}
	for _, c := range cases {
		env := func(k string) string {
			if k == "STAGE_OAUTH_DSH_REDIRECT_URI" {
				return c.In
			}
			return ""
		}
		doc, ok := oauthClientDocumentFor(oauthStageClients[0], "https://stage.example.test/mcp", env)
		if ok != c.Served {
			t.Errorf("%q: served = %v, Python %v", c.In, ok, c.Served)
			continue
		}
		if !ok {
			continue
		}
		got, err := encodeOAuthClientDocument(doc)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != *c.Body {
			t.Errorf("%q: bytes differ\n  go %q\n  py %q", c.In, got, *c.Body)
		}
	}
}

func TestOAuthClients_OriginRefusesUserinfo(t *testing.T) {
	for _, r := range []string{"https://u:p@stage.example.test/mcp", "https://u@stage.example.test/mcp", "/mcp", "stage.example.test/mcp", "://x"} {
		if o, ok := oauthClientOrigin(r); ok {
			t.Errorf("oauthClientOrigin(%q) = %q, want refused", r, o)
		}
	}
}

// stage-web is a kernel-only client (no Python counterpart): a public PKCE client
// whose loopback callback is the chat's default port, registered as its own seat.
func TestOAuthClients_StageWebDocumentAndSeat(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true)
	rec := oauthClientGet(t, mux, "GET", "/oauth/clients/stage-web")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /oauth/clients/stage-web = %d, want 200", rec.Code)
	}
	want := `{"client_id":"https://stage.example.test/oauth/clients/stage-web","client_name":"Stage Web",` +
		`"redirect_uris":["http://127.0.0.1:4300/oauth/callback"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
	if got := rec.Body.String(); got != want {
		t.Errorf("stage-web document:\n got %s\nwant %s", got, want)
	}
	if seat := stageOAuthSeats[stageOAuthStageWebClient]; seat != "stage-web" {
		t.Errorf("stage-web seat = %q", seat)
	}
	if !stageOAuthRegistered(stageOAuthStageWebClient) {
		t.Error("stage-web is not a registered connector client")
	}
}

// stage-android is kernel-only too: a public PKCE client whose callback is a
// private-use URI scheme named after the app id, registered as its own seat.
func TestOAuthClients_StageAndroidDocumentAndSeat(t *testing.T) {
	clearOAuthClientEnv(t)
	_, mux := newOAuthTestServer(true)
	rec := oauthClientGet(t, mux, "GET", "/oauth/clients/stage-android")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /oauth/clients/stage-android = %d, want 200", rec.Code)
	}
	want := `{"client_id":"https://stage.example.test/oauth/clients/stage-android","client_name":"Stage for Android",` +
		`"redirect_uris":["com.myrgic.stage:/oauth/callback"],"token_endpoint_auth_method":"none",` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
	if got := rec.Body.String(); got != want {
		t.Errorf("stage-android document:\n got %s\nwant %s", got, want)
	}
	if seat := stageOAuthSeats[stageOAuthAndroidClient]; seat != "stage-android" {
		t.Errorf("stage-android seat = %q", seat)
	}
	if !stageOAuthRegistered(stageOAuthAndroidClient) {
		t.Error("stage-android is not a registered connector client")
	}
}
