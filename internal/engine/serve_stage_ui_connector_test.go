package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The Stage stub for the connector doors. It admits a key only if it is in
// keys (claude-web's), and a bearer only if it is in tokens. It answers its
// own exact refusals and counts what reached it.
type connStub struct {
	srv  *httptest.Server
	hits atomic.Int64
	// challenge, when set, is the WWW-Authenticate the stub sends with a 401.
	challenge string
}

func newConnStub(keys, tokens []string) *connStub {
	k, tk := map[string]bool{}, map[string]bool{}
	for _, x := range keys {
		k[x] = true
	}
	for _, x := range tokens {
		tk[x] = true
	}
	c := &connStub{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		if r.URL.Path == "/mcp" {
			tok, _ := bearerToken(r)
			if !tk[tok] {
				if c.challenge != "" {
					w.Header().Set("WWW-Authenticate", c.challenge)
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, "mcp-ok")
			return
		}
		if seg, ok := stageConnectorKeySegment(r.URL.Path); ok {
			if seg == "guest" || seg == "enroll" {
				fmt.Fprint(w, "stage-local")
				return
			}
			if !k[seg] {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprint(w, "key-ok")
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	return c
}

const (
	ckWeb   = "CLAUDEWEBHOMEKEY00000001" // claude-web's home key
	ckOther = "OTHERPERSONHOMEKEY000001" // someone else's home key
	ckBad   = "NOTAKEY00000000000000000"
	cRes    = "https://stage.example.com/mcp"
)

type connFixture struct {
	links *ShareLinkStore
	oauth *OAuthStore
	live  string // an active access token for cRes
	other string // an active access token for another resource
	dead  string // a token whose approver device was revoked
	stub  *connStub
	h     http.Handler
	g     *stageGuard
}

func newConnFixture(t *testing.T, mode string, stage func(f *connFixture) ([]string, []string)) *connFixture {
	t.Helper()
	f := &connFixture{}
	f.links = NewShareLinkStoreWithLedger("")
	f.links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	imp := func(kind, surface, actor, tok string) *ShareLink {
		l, err := f.links.Import(ShareLinkImport{Kind: kind, Surface: surface, Actor: actor, Role: "guest",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(tok)}, "")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	imp(ShareLinkKindShare, "stage/home/claude-web", "claude-web", ckWeb)
	imp(ShareLinkKindShare, "stage/home/vroku", "vroku", ckOther)
	imp(ShareLinkKindDevice, "stage/device/d1", "chaz", "device-cookie-1")
	dev2 := imp(ShareLinkKindDevice, "stage/device/d2", "chaz", "device-cookie-2")

	f.oauth, _ = newClockedOAuthStore("")
	f.oauth.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	issue := func(resource, device string) string {
		in := oauthTestInput()
		in.Resource = resource
		in.Consent.ApproverDevice = sha256Hex(device)
		g, err := f.oauth.CreateGrant(in)
		if err != nil {
			t.Fatal(err)
		}
		p, err := f.oauth.IssueTokens(g.GrantID)
		if err != nil {
			t.Fatal(err)
		}
		return p.AccessToken
	}
	f.live = issue(cRes, "device-cookie-1")
	f.other = issue("https://elsewhere.example.com/mcp", "device-cookie-1")
	f.dead = issue(cRes, "device-cookie-2")
	if _, err := f.links.Revoke(dev2.LinkID); err != nil {
		t.Fatal(err)
	}

	keys, toks := stage(f)
	f.stub = newConnStub(keys, toks)
	cfg := StageUIConfig{Upstream: f.stub.srv.URL, PublicHost: guardTH, ConnectorAuth: mode}
	cfg.shareLinks = func() *ShareLinkStore { return f.links }
	cfg.oauth = func() *OAuthStore { return f.oauth }
	cfg.oauthResource = func() string { return cRes }
	h, g, err := newStageUIHandlerG(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.h, f.g = h, g
	t.Cleanup(f.stub.srv.Close)
	return f
}

// The Stage and the kernel agree: the Stage admits exactly what the kernel's
// stores say it should.
func agreeingStage(f *connFixture) ([]string, []string) {
	return []string{ckWeb}, []string{f.live}
}

func TestConnectorAuth_Off_NoCounters(t *testing.T) {
	f := newConnFixture(t, "", agreeingStage)
	if f.g.connector != nil {
		t.Fatal("connector_auth off must not install a checker")
	}
	if rec := shadowDo(f.h, "POST", "/mcp-connector/"+ckBad+"/mcp", "", false); rec.Code != http.StatusForbidden {
		t.Fatalf("off: bad key = %d, want the Stage's 403", rec.Code)
	}
	if f.stub.hits.Load() != 1 {
		t.Fatal("off: the request must reach the Stage")
	}
}

func TestConnectorAuth_Enforce_KeyDoor(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	cases := []struct {
		path  string
		code  int
		upstr bool
	}{
		{"/mcp-connector/" + ckWeb + "/mcp", 200, true},
		{"/mcp-connector/" + ckOther + "/mcp", 403, false}, // live key, other principal
		{"/mcp-connector/" + ckBad + "/mcp", 403, false},
		{"/mcp-connector/device-cookie-1/mcp", 403, false}, // a device link is not a key
		{"/mcp-connector/guest/mcp", 200, true},            // Stage-local door: not decided
		{"/mcp-connector/enroll/tok/mcp", 200, true},
	}
	for _, c := range cases {
		before := f.stub.hits.Load()
		rec := shadowDo(f.h, "POST", c.path, "", false)
		if rec.Code != c.code {
			t.Errorf("%s = %d, want %d", c.path, rec.Code, c.code)
		}
		reached := f.stub.hits.Load() > before
		if reached != c.upstr {
			t.Errorf("%s reached Stage=%v, want %v", c.path, reached, c.upstr)
		}
		if c.code == 403 {
			if got := rec.Body.String(); got != string(stageConnectorKeyRefusal) {
				t.Errorf("%s body %q, want the Stage's exact refusal", c.path, got)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s content-type %q", c.path, ct)
			}
		}
	}
	if s := f.g.connector.stats(); s.Refused != 3 || s.SkippedStageLocal != 2 {
		t.Errorf("stats = %+v, want 3 refused and 2 skipped", s)
	}
}

func TestConnectorAuth_Enforce_KeyRefusalDoesNotLockOut(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	for i := 0; i < 50; i++ {
		shadowDo(f.h, "POST", "/mcp-connector/"+ckBad+"/mcp", "198.51.100.7", false)
	}
	// The same client egress still reaches /mcp with a good token.
	rec := shadowDo(f.h, "POST", "/mcp", "198.51.100.7", false, "Authorization", "Bearer "+f.live)
	if rec.Code != http.StatusOK {
		t.Fatalf("after key-door refusals, /mcp from the same IP = %d; the egress was locked out", rec.Code)
	}
}

func TestConnectorAuth_Enforce_OAuthDoor(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	wantMeta := `Bearer resource_metadata="https://stage.example.com/.well-known/oauth-protected-resource/mcp"`
	cases := []struct {
		name, auth string
		code       int
		msg, www   string
	}{
		{"live", "Bearer " + f.live, 200, "", ""},
		{"no bearer", "", 401, "unauthorized: bearer token required", wantMeta},
		{"basic", "Basic abc", 401, "unauthorized: bearer token required", wantMeta},
		{"not an access token", "Bearer " + ckWeb, 401, "unauthorized: invalid token", wantMeta + `, error="invalid_token"`},
		{"unknown access token", "Bearer cgat_nope", 401, "unauthorized: invalid token", wantMeta + `, error="invalid_token"`},
		{"approver device revoked", "Bearer " + f.dead, 401, "unauthorized: invalid token", wantMeta + `, error="invalid_token"`},
		{"tab after scheme", "Bearer\t" + f.live, 200, "", ""},
	}
	for _, c := range cases {
		var hdr []string
		if c.auth != "" {
			hdr = []string{"Authorization", c.auth}
		}
		before := f.stub.hits.Load()
		rec := shadowDo(f.h, "POST", "/mcp", "", false, hdr...)
		if rec.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, rec.Code, c.code)
			continue
		}
		if c.code == 200 {
			if f.stub.hits.Load() == before {
				t.Errorf("%s: did not reach the Stage", c.name)
			}
			continue
		}
		if f.stub.hits.Load() != before {
			t.Errorf("%s: a refused token reached the Stage", c.name)
		}
		wantBody := `{"jsonrpc": "2.0", "id": null, "error": {"code": -32001, "message": "` + c.msg + `"}}`
		if got := rec.Body.String(); got != wantBody {
			t.Errorf("%s: body %q, want %q", c.name, got, wantBody)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != c.www {
			t.Errorf("%s: www-authenticate %q, want %q", c.name, got, c.www)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: cache-control %q", c.name, got)
		}
	}
}

// Audience is the Stage's call (its STAGE_OAUTH_RESOURCE may differ from the
// kernel's oauth.resource): a live token for another resource goes upstream.
func TestConnectorAuth_Enforce_AudienceLeftToStage(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, func(f *connFixture) ([]string, []string) {
		return []string{ckWeb}, []string{f.live, f.other}
	})
	before := f.stub.hits.Load()
	rec := shadowDo(f.h, "POST", "/mcp", "", false, "Authorization", "Bearer "+f.other)
	if rec.Code != http.StatusOK || f.stub.hits.Load() == before {
		t.Fatalf("token for another resource = %d, reached=%v; the Stage decides audience", rec.Code, f.stub.hits.Load() > before)
	}
}

// /mcp-connector//KEY/ is KEY to the Stage (it strips slashes); same here.
func TestConnectorAuth_Enforce_DoubleSlashKey(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	if rec := shadowDo(f.h, "POST", "/mcp-connector//"+ckWeb+"/mcp", "", false); rec.Code != http.StatusOK {
		t.Fatalf("double slash before a good key = %d, want it admitted", rec.Code)
	}
	if rec := shadowDo(f.h, "POST", "/mcp-connector//"+ckBad+"/mcp", "", false); rec.Code != http.StatusForbidden {
		t.Fatalf("double slash before a bad key = %d, want 403", rec.Code)
	}
}

// With no stage/ key for the connector actor in the mirror (keys_sync off or
// not yet run), the key door is the Stage's alone, even under enforce.
func TestConnectorAuth_Enforce_EmptyMirrorLeavesKeyDoorToStage(t *testing.T) {
	stub := newConnStub([]string{ckWeb}, nil)
	defer stub.srv.Close()
	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	cfg := StageUIConfig{Upstream: stub.srv.URL, PublicHost: guardTH, ConnectorAuth: StageUIConnectorAuthEnforce}
	cfg.shareLinks = func() *ShareLinkStore { return links }
	h, g, err := newStageUIHandlerG(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec := shadowDo(h, "POST", "/mcp-connector/"+ckWeb+"/mcp", "", false); rec.Code != http.StatusOK {
		t.Fatalf("empty mirror refused a key the Stage admits: %d", rec.Code)
	}
	if s := g.connector.stats(); s.Refused != 0 || s.SkippedNoStore != 1 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestConnectorAuth_OtherPathsUntouched(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	for _, p := range []string{"/mcpx", "/mcp/extra", "/mcp-connectorx/abc", "/"} {
		before := f.stub.hits.Load()
		shadowDo(f.h, "GET", p, "", false)
		if f.stub.hits.Load() == before {
			t.Errorf("%s did not reach the Stage; only the two doors are decided", p)
		}
	}
	// A websocket upgrade on /mcp is the Stage's to refuse.
	before := f.stub.hits.Load()
	shadowDo(f.h, "GET", "/mcp", "", true)
	if f.stub.hits.Load() == before {
		t.Error("websocket on /mcp was decided by the kernel")
	}
}

func TestConnectorAuth_Shadow_NeverAltersAndCounts(t *testing.T) {
	// A Stage that admits one key the kernel does not hold (ckBad) and
	// refuses one the kernel admits (ckWeb): two disagreements.
	disagree := func(f *connFixture) ([]string, []string) {
		return []string{ckBad}, []string{f.live}
	}
	f := newConnFixture(t, StageUIConnectorAuthShadow, disagree)
	logs := captureSlog(t)
	for _, c := range []struct {
		path string
		code int
	}{
		{"/mcp-connector/" + ckBad + "/mcp", 200},   // Stage known, kernel unknown
		{"/mcp-connector/" + ckWeb + "/mcp", 403},   // Stage unknown, kernel known
		{"/mcp-connector/" + ckOther + "/mcp", 403}, // both unknown
	} {
		if rec := shadowDo(f.h, "POST", c.path, "", false); rec.Code != c.code {
			t.Errorf("shadow %s = %d, want the Stage's %d", c.path, rec.Code, c.code)
		}
	}
	shadowDo(f.h, "POST", "/mcp", "", false, "Authorization", "Bearer "+f.live)   // both known
	shadowDo(f.h, "POST", "/mcp", "", false, "Authorization", "Bearer cgat_nope") // both unknown
	s := f.g.connector.stats()
	if s.AgreeKnown != 1 || s.AgreeUnknown != 2 || s.DisagreeKernelMiss != 1 || s.DisagreeKernelHit != 1 || s.Refused != 0 {
		t.Errorf("stats = %+v", s)
	}
	out := logs.String()
	if strings.Count(out, "connector-disagree") != 2 {
		t.Errorf("want 2 disagree lines, got:\n%s", out)
	}
	for _, secret := range []string{ckBad, ckWeb, f.live} {
		if strings.Contains(out, secret) {
			t.Error("a credential reached the log")
		}
	}
}

func TestConnectorAuth_StatsRoute(t *testing.T) {
	f := newConnFixture(t, StageUIConnectorAuthShadow, agreeingStage)
	shadowDo(f.h, "POST", "/mcp-connector/"+ckWeb+"/mcp", "", false)
	s := &Server{}
	s.stageUIGuard = f.g
	rec := httptest.NewRecorder()
	s.handleKeyShadowStats(rec, httptest.NewRequest("GET", "/v1/stage/keys/shadow", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `"connector":{"mode":"shadow"`) || !strings.Contains(body, `"agree_known":1`) {
		t.Errorf("stats body = %s", body)
	}
}

func TestConnectorAuth_ModeParsing(t *testing.T) {
	for in, want := range map[string]string{"": "off", "OFF": "off", " Shadow ": "shadow", "enforce": "enforce"} {
		if got, ok := normalizeStageUIConnectorAuthMode(in); !ok || got != want {
			t.Errorf("%q -> %q,%v", in, got, ok)
		}
	}
	if got, ok := normalizeStageUIConnectorAuthMode("yes"); ok || got != "off" {
		t.Errorf("unknown mode must be off and flagged, got %q,%v", got, ok)
	}
}

// Shadow compares the Stage's WWW-Authenticate with the one the kernel would
// send when both refuse /mcp, because a client follows it to sign in.
func TestConnectorAuth_Shadow_ComparesChallenge(t *testing.T) {
	enf := newConnFixture(t, StageUIConnectorAuthEnforce, agreeingStage)
	want := shadowDo(enf.h, "POST", "/mcp", "", false, "Authorization", "Bearer cgat_nope").Header().Get("WWW-Authenticate")
	if want == "" {
		t.Fatal("enforce refusal carried no challenge")
	}

	f := newConnFixture(t, StageUIConnectorAuthShadow, agreeingStage)
	f.stub.challenge = `Bearer resource_metadata="https://somewhere.else/.well-known/oauth-protected-resource/mcp", error="invalid_token"`
	shadowDo(f.h, "POST", "/mcp", "", false, "Authorization", "Bearer cgat_nope")
	if got := f.g.connector.stats().ChallengeMismatch; got != 1 {
		t.Fatalf("mismatched challenge: challenge_mismatch = %d, want 1", got)
	}
	f.stub.challenge = want
	shadowDo(f.h, "POST", "/mcp", "", false, "Authorization", "Bearer cgat_nope")
	if got := f.g.connector.stats().ChallengeMismatch; got != 1 {
		t.Fatalf("matching challenge counted as a mismatch: challenge_mismatch = %d, want 1", got)
	}
}
