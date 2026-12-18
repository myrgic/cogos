package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	testGeminiClientID = "https://stage.example.test/oauth/clients/cog-gemini"
	testGeminiRedirect = "https://oauth-redirect.googleusercontent.com/r/gemini-connected-apps"
)

func TestOAuthGoogleConnectedAppsRedirect(t *testing.T) {
	yes := []string{
		"https://oauth-redirect.googleusercontent.com/r/gemini-connected-apps",
		"https://oauth-redirect-sandbox.googleusercontent.com/r/abc_123",
		"https://oauth-redirect-test.googleusercontent.com/a/x.y-z",
		"https://oauth-redirect.googleusercontent.com/a/7",
	}
	for _, u := range yes {
		if !oauthGoogleConnectedAppsRedirect(u) {
			t.Errorf("%q must be accepted", u)
		}
	}
	no := []string{
		"", "http://oauth-redirect.googleusercontent.com/r/x",
		"https://oauth-redirect.googleusercontent.com/r/",
		"https://oauth-redirect.googleusercontent.com/r/..",
		"https://oauth-redirect.googleusercontent.com/r/a/b",
		"https://oauth-redirect.googleusercontent.com/r/a%2Fb",
		"https://oauth-redirect.googleusercontent.com/r/a?x=1",
		"https://oauth-redirect.googleusercontent.com/r/a?",
		"https://oauth-redirect.googleusercontent.com/r/a#f",
		"https://oauth-redirect.googleusercontent.com:443/r/a",
		"https://u@oauth-redirect.googleusercontent.com/r/a",
		"https://OAUTH-REDIRECT.googleusercontent.com/r/a",
		"https://oauth-redirect.googleusercontent.com./r/a",
		"https://evil.googleusercontent.com/r/a",
		"https://oauth-redirect.googleusercontent.com.evil.test/r/a",
		"https://oauth-redirect.googleusercontent.com/x/a",
		"https://oauth-redirect.googleusercontent.com/r/../a",
		"https://claude.ai/api/mcp/auth_callback",
		"https://oauth-redirect.googleusercontent.com/r/" + strings.Repeat("a", 600),
	}
	for _, u := range no {
		if oauthGoogleConnectedAppsRedirect(u) {
			t.Errorf("%q must be refused", u)
		}
	}
}

func registerPost(t *testing.T, url, ctype, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func newRegisterTestServer(t *testing.T, registration bool) (*Server, *httptest.Server) {
	t.Helper()
	cfg := &Config{WorkspaceRoot: "/nonexistent-oauth-test"}
	cfg.OAuth = OAuthConfig{Enabled: true, Issuer: "https://stage.example.test", Registration: registration}
	s := &Server{cfg: cfg}
	mux := http.NewServeMux()
	s.registerOAuthRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return s, ts
}

const geminiRegisterBody = `{"client_name":"Gemini","redirect_uris":[` +
	`"https://oauth-redirect.googleusercontent.com/r/gemini-connected-apps",` +
	`"https://oauth-redirect-sandbox.googleusercontent.com/r/gemini-connected-apps",` +
	`"https://oauth-redirect.googleusercontent.com/a/gemini-connected-apps"],` +
	`"grant_types":["authorization_code","refresh_token"],"response_types":["code"],` +
	`"token_endpoint_auth_method":"client_secret_post"}`

func TestOAuthRegister_OffIsNotFoundAndNotAdvertised(t *testing.T) {
	s, ts := newRegisterTestServer(t, false)
	if code, _ := registerPost(t, ts.URL+"/oauth/register", "application/json", geminiRegisterBody); code != http.StatusNotFound {
		t.Errorf("register with registration off = %d, want 404", code)
	}
	if _, ok := s.oauthASMetadata()["registration_endpoint"]; ok {
		t.Error("registration_endpoint advertised while registration is off")
	}
}

func TestOAuthRegister_RegistersOnlyCogGemini(t *testing.T) {
	s, ts := newRegisterTestServer(t, true)
	if got := s.oauthASMetadata()["registration_endpoint"]; got != "https://stage.example.test/oauth/register" {
		t.Errorf("registration_endpoint = %v", got)
	}
	for i := 0; i < 2; i++ { // idempotent: the same client both times
		code, out := registerPost(t, ts.URL+"/oauth/register", "application/json", geminiRegisterBody)
		if code != http.StatusCreated {
			t.Fatalf("register = %d %v", code, out)
		}
		if out["client_id"] != testGeminiClientID {
			t.Errorf("client_id = %v", out["client_id"])
		}
		if out["token_endpoint_auth_method"] != "none" {
			t.Errorf("auth method = %v, want none (a secret method is answered with none)", out["token_endpoint_auth_method"])
		}
		if _, has := out["client_secret"]; has {
			t.Error("a client_secret was issued")
		}
		if rs, _ := out["redirect_uris"].([]any); len(rs) != 3 {
			t.Errorf("redirect_uris = %v", out["redirect_uris"])
		}
		if out["client_name"] != "Cog Gemini" {
			t.Errorf("client_name = %v", out["client_name"])
		}
	}
}

func TestOAuthRegister_Refusals(t *testing.T) {
	_, ts := newRegisterTestServer(t, true)
	cases := []struct{ name, ctype, body, wantErr string }{
		{"form body", "application/x-www-form-urlencoded", "redirect_uris=x", "invalid_client_metadata"},
		{"malformed", "application/json", "{", "invalid_client_metadata"},
		{"no redirects", "application/json", `{"redirect_uris":[]}`, "invalid_redirect_uri"},
		{"claude callback", "application/json", `{"redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`, "invalid_redirect_uri"},
		{"one bad of many", "application/json", `{"redirect_uris":["` + testGeminiRedirect + `","https://evil.test/cb"]}`, "invalid_redirect_uri"},
		{"loopback", "application/json", `{"redirect_uris":["http://127.0.0.1:9/cb"]}`, "invalid_redirect_uri"},
		{"implicit grant", "application/json", `{"redirect_uris":["` + testGeminiRedirect + `"],"grant_types":["implicit"]}`, "invalid_client_metadata"},
		{"token response", "application/json", `{"redirect_uris":["` + testGeminiRedirect + `"],"response_types":["token"]}`, "invalid_client_metadata"},
	}
	for _, tc := range cases {
		code, out := registerPost(t, ts.URL+"/oauth/register", tc.ctype, tc.body)
		if code < 400 || code >= 500 || out["error"] != tc.wantErr {
			t.Errorf("%s: = %d %v, want 4xx %s", tc.name, code, out, tc.wantErr)
		}
	}
	many := make([]string, oauthRegisterMaxRedirects+1)
	for i := range many {
		many[i] = `"` + testGeminiRedirect + `"`
	}
	if code, _ := registerPost(t, ts.URL+"/oauth/register", "application/json", `{"redirect_uris":[`+strings.Join(many, ",")+`]}`); code != http.StatusBadRequest {
		t.Errorf("17 redirect_uris = %d, want 400", code)
	}
}

func TestOAuthRegister_SeatIsRegistered(t *testing.T) {
	if !stageOAuthRegistered(stageOAuthGeminiClient) || stageOAuthSeats[stageOAuthGeminiClient] != "cog-gemini" {
		t.Fatal("cog-gemini is not a registered connector seat")
	}
	p, ok := stageOAuthPrincipalOf(&OAuthGrant{GrantID: "og-1", Actor: oauthActor, ClientID: stageOAuthGeminiClient})
	if !ok {
		t.Fatal("a chaz grant through cog-gemini does not resolve to a principal")
	}
	if set, ok := stageOAuthToolSetFor(p, ok); !ok || set != MCPToolSetStage {
		t.Errorf("tool set = %q %v", set, ok)
	}
	if a := stageOAuthAttribution(p); a.Legacy {
		t.Error("cog-gemini attributed as the legacy claude-web client")
	}
	if _, ok := stageOAuthPrincipalOf(&OAuthGrant{GrantID: "og-2", Actor: "someone-else", ClientID: stageOAuthGeminiClient}); ok {
		t.Error("a non-owner grant through cog-gemini resolved")
	}
	if stageFrontSeats["cog-gemini"] != "Cog Gemini" {
		t.Error("cog-gemini has no front-seat display name")
	}
}

// geminiQuery is the /authorize query Gemini would send after registering.
func geminiQuery(redirect string) url.Values {
	q := validQuery()
	q.Set("client_id", testGeminiClientID)
	q.Set("redirect_uri", redirect)
	return q
}

func newGeminiAuthzEnv(t *testing.T, registration bool) *oauthAuthzEnv {
	t.Helper()
	clearOAuthClientEnv(t)
	env := newOAuthAuthzEnv(t)
	env.srv.cfg.OAuth.Registration = registration
	env.srv.cfg.OAuth.AllowedClientHosts = []string{"claude.ai", "chatgpt.com", "stage.example.test"}
	return env
}

func TestOAuthAuthorize_GeminiSignsInUnderTheRule(t *testing.T) {
	env := newGeminiAuthzEnv(t, true)
	before := env.cimd.hitCount()
	code, body, _ := env.authorize(t, geminiQuery(testGeminiRedirect), "application/json")
	if code != http.StatusOK || !strings.Contains(body, `"pending"`) {
		t.Fatalf("gemini authorize = %d %s", code, body)
	}
	if env.cimd.hitCount() != before {
		t.Error("the kernel's own cog-gemini client was fetched over the network")
	}
	env.mu.Lock()
	n := env.notices[len(env.notices)-1]
	env.mu.Unlock()
	if n.ClientName != "Cog Gemini → oauth-redirect.googleusercontent.com/r/gemini-connected-apps" || n.ClientID != testGeminiClientID {
		t.Errorf("consent notice = %+v", n)
	}

	// Outside the rule: refused, and never redirected.
	for _, bad := range []string{testRedirectURI, "https://evil.test/r/x", "https://oauth-redirect.googleusercontent.com/r/a/b"} {
		if code, body, _ := env.authorize(t, geminiQuery(bad), "application/json"); code != http.StatusBadRequest || !strings.Contains(body, "redirect_uri is not registered") {
			t.Errorf("redirect %q = %d %s, want 400", bad, code, body)
		}
	}
	// The rule is for cog-gemini only: claude.ai's client cannot use a Google callback.
	q := validQuery()
	q.Set("redirect_uri", testGeminiRedirect)
	if code, _, _ := env.authorize(t, q, "application/json"); code != http.StatusBadRequest {
		t.Errorf("claude.ai client with a Google callback = %d, want 400", code)
	}
}

func TestOAuthAuthorize_GeminiRuleNeedsRegistration(t *testing.T) {
	env := newGeminiAuthzEnv(t, false)
	if code, body, _ := env.authorize(t, geminiQuery(testGeminiRedirect), "application/json"); code != http.StatusBadRequest {
		t.Errorf("rule with registration off = %d %s, want 400", code, body)
	}
}

func TestOAuthAuthorize_GeminiPinIsExact(t *testing.T) {
	env := newGeminiAuthzEnv(t, false) // a pin works without registration, like any seat
	t.Setenv("STAGE_OAUTH_COG_GEMINI_REDIRECT_URI", testGeminiRedirect)
	if code, body, _ := env.authorize(t, geminiQuery(testGeminiRedirect), "application/json"); code != http.StatusOK {
		t.Fatalf("pinned redirect = %d %s", code, body)
	}
	env.srv.cfg.OAuth.Registration = true // the pin still wins over the rule
	other := "https://oauth-redirect.googleusercontent.com/r/another-project"
	if code, _, _ := env.authorize(t, geminiQuery(other), "application/json"); code != http.StatusBadRequest {
		t.Errorf("a different Google callback with a pin set = %d, want 400", code)
	}
}

func TestOAuthToken_GeminiRoundTrip(t *testing.T) {
	env := newGeminiAuthzEnv(t, true)
	code, body, _ := env.authorize(t, geminiQuery(testGeminiRedirect), "application/json")
	if code != 200 {
		t.Fatalf("authorize = %d %s", code, body)
	}
	var res authzResult
	_ = json.Unmarshal([]byte(body), &res)
	tok := env.consentToken(t)
	if c, b := env.post(t, "/v1/oauth/requests/"+res.RequestID+"/approve", tok,
		map[string]string{"approved_via": "paired-device", "device_hash": testDeviceHash}); c != 200 {
		t.Fatalf("approve = %d %s", c, b)
	}
	c, b := env.status(t, res, res.PollSecret)
	if c != 200 {
		t.Fatalf("status = %d %s", c, b)
	}
	var st struct {
		Redirect string `json:"redirect"`
	}
	_ = json.Unmarshal([]byte(b), &st)
	if !strings.HasPrefix(st.Redirect, testGeminiRedirect+"?") {
		t.Fatalf("redirect = %q", st.Redirect)
	}
	u, _ := url.Parse(st.Redirect)
	form := exchangeForm(u.Query().Get("code"))
	form.Set("client_id", testGeminiClientID)
	form.Set("redirect_uri", testGeminiRedirect)
	c, b = env.tokenPost(t, form)
	if c != 200 {
		t.Fatalf("token = %d %s", c, b)
	}
	if tb := tokenFields(t, b); !strings.HasPrefix(tb.AccessToken, OAuthAccessTokenPrefix) || tb.Scope != "mcp:connector" {
		t.Errorf("token = %+v", tb)
	}
}
