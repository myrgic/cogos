package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Everything here is synthetic and in-process: httptest servers, a fake CIMD
// host behind the production fetcher's own dial hook, and device credentials
// imported into the share-link store. No real endpoint, no real client.

const (
	nativeDeviceToken = "paired-device-cookie" // raw credential whose hash is testDeviceHash
	nativeOtherToken  = "second-paired-device-cookie"
)

// newNativeConsentEnv is newOAuthAuthzEnv with oauth.native_consent on (or off)
// and NO fake notify seam: the delivery under test is the real code path.
func newNativeConsentEnv(t *testing.T, native bool) *oauthAuthzEnv {
	t.Helper()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.WriteRouteGrantAuthDisabled = false
	cfg.OAuth = OAuthConfig{Enabled: true, Issuer: "https://stage.example.test", Resource: testResource, NativeConsent: native}
	srv := NewServer(cfg, makeNucleus("Test", "unit-tester"), NewProcess(cfg, makeNucleus("Test", "unit-tester")))
	env := &oauthAuthzEnv{srv: srv, cimd: newFakeCIMDHost(t)}
	env.deviceLink = env.pairDevice(t, testDeviceHash)
	env.state = srv.asState()
	env.state.pollWait = testPollWaitFast
	env.cimd.wire(t, env.state.cimd)
	env.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(env.ts.Close)
	return env
}

func (e *oauthAuthzEnv) consentCall(t *testing.T, method, path, cred string, body any) (int, string, http.Header) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if cred != "" {
		req.Header.Set(GrantHeaderName, cred)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *oauthAuthzEnv) pendingList(t *testing.T, cred string) (int, []oauthConsentCard, string) {
	t.Helper()
	code, body, _ := e.consentCall(t, "GET", "/v1/oauth/consent/pending", cred, nil)
	var out struct {
		Requests []oauthConsentCard `json:"requests"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return code, out.Requests, body
}

func (e *oauthAuthzEnv) answer(t *testing.T, cred, id, userCode, decision string) (int, string) {
	t.Helper()
	code, body, _ := e.consentCall(t, "POST", "/v1/oauth/consent/"+id+"/answer", cred,
		map[string]string{"user_code": userCode, "decision": decision})
	return code, body
}

// importLink mirrors one more credential into the share-link store.
func (e *oauthAuthzEnv) importLink(t *testing.T, token string, in ShareLinkImport) *ShareLink {
	t.Helper()
	in.IntegrityHash = sha256Hex(token)
	if len(in.Scope) == 0 {
		in.Scope = []string{"stage:device"}
	}
	l, err := e.srv.shareLinks.Import(in, "")
	if err != nil {
		t.Fatalf("import %s link: %v", in.Kind, err)
	}
	return l
}

func (e *oauthAuthzEnv) reqStatus(id string) oauthReqState {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	return e.state.reqs[id].status
}

func tokenGrantErr(t *testing.T, body string) string { return errorType(t, body) }

// ─── off by default ──────────────────────────────────────────────────────────

func TestOAuthNativeConsent_OffByDefault(t *testing.T) {
	// The zero config is off, and a kernel.yaml oauth block that does not say
	// native_consent leaves it off.
	if (OAuthConfig{}).NativeConsent {
		t.Fatal("OAuthConfig zero value has native consent on")
	}
	var cfg Config
	applyOAuthSection(&cfg, &oauthConfigSection{Enabled: true})
	if cfg.OAuth.NativeConsent {
		t.Fatal("an oauth block without native_consent turned it on")
	}
	applyOAuthSection(&cfg, &oauthConfigSection{Enabled: true, NativeConsent: true})
	if !cfg.OAuth.NativeConsent {
		t.Fatal("native_consent: true did not reach the config")
	}

	env := newNativeConsentEnv(t, false)
	if env.srv.oauthSettings().NativeConsent {
		t.Fatal("settings report native consent on by default")
	}
	// The notice goes to stage_notify_url as an HTTP POST, exactly as before.
	var hits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/local/oauth-consent" {
			t.Errorf("notice went to %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer stub.Close()
	env.srv.cfg.OAuth.StageNotifyURL = stub.URL + "/local/oauth-consent"
	res := env.startFlow(t)
	if hits.Load() != 1 {
		t.Fatalf("stage_notify_url saw %d notices, want 1", hits.Load())
	}
	if n := env.srv.stageUpstreamCounter().snapshot().Requests[stageUpstreamOAuthNotify]; n != 1 {
		t.Fatalf("oauth_notify counter = %d, want 1 on the default path", n)
	}
	// An unreachable stage still drops the request and says so (503), and the
	// counter still moves: the default path is untouched.
	env.srv.cfg.OAuth.StageNotifyURL = deadUpstream(t) + "/local/oauth-consent"
	if code, body, _ := env.authorize(t, validQuery(), "application/json"); code != http.StatusServiceUnavailable || !strings.Contains(body, "stage unreachable") {
		t.Fatalf("default path with a dead stage = %d %s, want 503 stage unreachable", code, body)
	}
	if n := env.srv.stageUpstreamCounter().snapshot().Requests[stageUpstreamOAuthNotify]; n != 2 {
		t.Fatalf("oauth_notify counter = %d after the dead-stage notice, want 2", n)
	}

	// None of the new routes exist. Behind the gate with a real admin grant the
	// mux answers 404; with no credential the gate answers as it always did.
	admin := mintScopedTestGrant(t, env.srv, "native-off-admin", ScopeAdmin)
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/oauth/consent/pending"},
		{"POST", "/v1/oauth/consent/" + res.RequestID + "/answer"},
	} {
		// "Does not exist" means the mux answers exactly as it does for a path
		// that never existed (404 for the GET; the POST shares the mux's
		// method-mismatch answer with any unknown /v1 POST path).
		ctrl := strings.Replace(c.path, "/consent/", "/never-existed/", 1)
		wantCode, _, _ := env.consentCall(t, c.method, ctrl, admin, map[string]string{"user_code": res.UserCode, "decision": "approve"})
		if code, body, _ := env.consentCall(t, c.method, c.path, admin, map[string]string{"user_code": res.UserCode, "decision": "approve"}); code != wantCode {
			t.Errorf("%s %s with an admin grant = %d %s, want %d like a path that never existed", c.method, c.path, code, body, wantCode)
		}
		if c.method == "GET" && wantCode != http.StatusNotFound {
			t.Errorf("control GET answered %d, want 404", wantCode)
		}
		code, body, _ := env.consentCall(t, c.method, c.path, "", nil)
		if code != http.StatusUnauthorized || tokenGrantErr(t, body) != "missing_grant" {
			t.Errorf("%s %s with no credential = %d %s, want the gate's 401 missing_grant", c.method, c.path, code, body)
		}
		// A device credential is still refused by the gate by name, as today.
		code, body, _ = env.consentCall(t, c.method, c.path, nativeDeviceToken, nil)
		if code != http.StatusForbidden || tokenGrantErr(t, body) != "share_link_not_grant" {
			t.Errorf("%s %s with a device credential = %d %s, want the gate's 403 share_link_not_grant", c.method, c.path, code, body)
		}
	}
	// The request is untouched.
	if env.reqStatus(res.RequestID) != oauthReqPending {
		t.Fatal("a probe of the absent routes changed the request")
	}
	// The grant-gated approve route still works, as ever.
	tok := env.consentToken(t)
	if code, body := env.post(t, "/v1/oauth/requests/"+res.RequestID+"/approve", tok,
		map[string]string{"approved_via": "paired-device", "device_hash": testDeviceHash}); code != 200 {
		t.Fatalf("grant-gated approve = %d %s", code, body)
	}
}

// ─── in-process delivery ─────────────────────────────────────────────────────

func TestOAuthNativeConsent_InProcessDeliveryNoUpstreamDial(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	// A closed port: the default path would answer 503 "stage unreachable".
	env.srv.cfg.OAuth.StageNotifyURL = deadUpstream(t) + "/local/oauth-consent"
	res := env.startFlow(t) // startFlow fails the test on anything but 200
	if res.Status != "pending" {
		t.Fatalf("authorize with native consent and a dead stage = %+v, want pending", res)
	}
	snap := env.srv.stageUpstreamCounter().snapshot()
	if snap.Total != 0 || snap.Requests[stageUpstreamOAuthNotify] != 0 {
		t.Fatalf("native delivery moved the upstream counter: %+v", snap)
	}
	// And a LIVE notify target never hears of it either.
	var hits atomic.Int32
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer live.Close()
	env.srv.cfg.OAuth.StageNotifyURL = live.URL + "/local/oauth-consent"
	env.startFlow(t)
	if hits.Load() != 0 {
		t.Fatalf("native delivery made %d HTTP request(s) to stage_notify_url", hits.Load())
	}
	if env.srv.stageUpstreamCounter().snapshot().Total != 0 {
		t.Fatal("counter moved on the second flow")
	}
	// Both requests are pending and visible to a paired device.
	if code, cards, body := env.pendingList(t, nativeDeviceToken); code != 200 || len(cards) != 2 {
		t.Fatalf("pending = %d %s, want 2 cards", code, body)
	}
}

// ─── the full flow ───────────────────────────────────────────────────────────

func TestOAuthNativeConsent_FullFlowToTokenExchange(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)

	code, cards, raw := env.pendingList(t, nativeDeviceToken)
	if code != 200 || len(cards) != 1 {
		t.Fatalf("pending = %d %s", code, raw)
	}
	c := cards[0]
	if c.RequestID != res.RequestID || c.UserCode != res.UserCode || c.ClientHost != "claude.ai" ||
		c.ClientNameClaim != "Claude" || c.Resource != testResource || len(c.Scope) != 1 || c.Scope[0] != "mcp:connector" || c.ExpiresAt == "" {
		t.Errorf("card = %+v", c)
	}
	if !strings.Contains(c.ClientNameNote, "not verified") {
		t.Errorf("the name is not marked as a claim: %+v", c)
	}
	for _, secret := range []string{res.PollSecret, OAuthAuthCodePrefix} {
		if strings.Contains(raw, secret) {
			t.Errorf("pending list leaked %q", secret)
		}
	}
	// Still pending before the answer.
	if sc, body := env.status(t, res, res.PollSecret); sc != http.StatusAccepted {
		t.Fatalf("status before the answer = %d %s", sc, body)
	}

	sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, "approve")
	if sc != 200 {
		t.Fatalf("answer = %d %s", sc, body)
	}
	if strings.Contains(body, OAuthAuthCodePrefix) || strings.Contains(body, testDeviceHash) {
		t.Errorf("answer response leaks a code or the device hash: %s", body)
	}
	var ap struct {
		Status     string `json:"status"`
		GrantID    string `json:"grant_id"`
		DeviceLive bool   `json:"device_live"`
		Via        string `json:"approved_via"`
	}
	_ = json.Unmarshal([]byte(body), &ap)
	if ap.Status != "approved" || !ap.DeviceLive || ap.Via != "paired-device" {
		t.Errorf("answer = %s", body)
	}
	g, ok := env.srv.oauth.Grant(ap.GrantID)
	if !ok {
		t.Fatal("no grant after approve")
	}
	if !g.ApprovedByDevice(testDeviceHash) || !g.ApproverDeviceLive(env.srv.shareLinks) || g.Consent.ApprovedVia != OAuthApprovedViaPairedDevice {
		t.Errorf("grant consent = %+v", g.Consent)
	}
	// The card is gone from the list once decided.
	if _, cards, _ := env.pendingList(t, nativeDeviceToken); len(cards) != 0 {
		t.Errorf("decided request still listed: %+v", cards)
	}

	// The browser's poll gets the redirect exactly once.
	sc, body = env.status(t, res, res.PollSecret)
	if sc != 200 {
		t.Fatalf("status after approve = %d %s", sc, body)
	}
	var st struct{ Redirect string }
	_ = json.Unmarshal([]byte(body), &st)
	u, err := url.Parse(st.Redirect)
	if err != nil || u.Query().Get("state") != "st-123" {
		t.Fatalf("redirect = %q (%v)", st.Redirect, err)
	}
	authCode := u.Query().Get("code")
	if !strings.HasPrefix(authCode, OAuthAuthCodePrefix) {
		t.Fatalf("no authorization code in %q", st.Redirect)
	}
	if sc, _ := env.status(t, res, res.PollSecret); sc != http.StatusGone {
		t.Errorf("second status poll = %d, want 410", sc)
	}

	// The code redeems, and the access token introspects active, which runs the
	// D3 cross-check against the device the kernel recorded.
	tc, tb := env.tokenPost(t, exchangeForm(authCode))
	if tc != 200 {
		t.Fatalf("token exchange = %d %s", tc, tb)
	}
	tok := tokenFields(t, tb)
	if in := env.introspect(t, tok.AccessToken); !in.Active {
		t.Fatalf("access token inactive after a native approval: %s", in.Raw)
	}
	// Revoking the device kills the grant's tokens (the D3 check is live).
	if _, err := env.srv.shareLinks.Revoke(env.deviceLink.LinkID); err != nil {
		t.Fatal(err)
	}
	if in := env.introspect(t, tok.AccessToken); in.Active {
		t.Error("token stayed active after the approving device was revoked")
	}
}

// ─── F3: the user code ───────────────────────────────────────────────────────

func TestOAuthNativeConsent_WrongOrMissingCodeIsADeny(t *testing.T) {
	cases := []struct {
		name string
		code func(real string) string
	}{
		{"wrong code", func(real string) string { return "ZZZZZZ" }},
		{"off by one char", func(real string) string { return real[:5] + string(rune('B'+(real[5]-'B'+1)%10)) }},
		{"empty code", func(string) string { return "" }},
		{"a prefix of the code", func(real string) string { return real[:3] }},
		{"the code plus a tail", func(real string) string { return real + "B" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newNativeConsentEnv(t, true)
			res := env.startFlow(t)
			guess := tc.code(res.UserCode)
			if guess == res.UserCode {
				t.Fatal("test bug: the guess is the real code")
			}
			sc, body := env.answer(t, nativeDeviceToken, res.RequestID, guess, "approve")
			if sc != 200 || !strings.Contains(body, `"status":"denied"`) || !strings.Contains(body, "code_mismatch") {
				t.Fatalf("approve with %q = %d %s, want a recorded deny that says why", guess, sc, body)
			}
			if env.reqStatus(res.RequestID) != oauthReqDenied {
				t.Fatal("request not denied")
			}
			if env.srv.oauth.Len() != 0 {
				t.Fatal("a grant was created for a wrong code")
			}
			// The browser is told "not approved" at once, never given a code.
			psc, pbody := env.status(t, res, res.PollSecret)
			if psc != 200 || !strings.Contains(pbody, "access_denied") || strings.Contains(pbody, "code=cgac") {
				t.Fatalf("poll = %d %s", psc, pbody)
			}
			// And the request cannot be retried with the right code.
			if sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, "approve"); sc != http.StatusConflict {
				t.Fatalf("retry after the mismatch deny = %d %s, want 409", sc, body)
			}
		})
	}
	// A missing user_code field is the same as an empty one.
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)
	sc, body, _ := env.consentCall(t, "POST", "/v1/oauth/consent/"+res.RequestID+"/answer", nativeDeviceToken, map[string]string{"decision": "approve"})
	if sc != 200 || !strings.Contains(body, "code_mismatch") || env.srv.oauth.Len() != 0 {
		t.Fatalf("approve with no user_code field = %d %s", sc, body)
	}
}

func TestOAuthNativeConsent_DenyDenies(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)
	// Even with the right code, decision deny is a deny.
	sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, "deny")
	if sc != 200 || !strings.Contains(body, `"status":"denied"`) || strings.Contains(body, "code_mismatch") {
		t.Fatalf("deny = %d %s", sc, body)
	}
	if env.srv.oauth.Len() != 0 || env.reqStatus(res.RequestID) != oauthReqDenied {
		t.Fatal("deny left state behind")
	}
	if psc, pbody := env.status(t, res, res.PollSecret); psc != 200 || !strings.Contains(pbody, "access_denied") {
		t.Fatalf("poll after deny = %d %s", psc, pbody)
	}
}

func TestOAuthNativeConsent_CodeCaseAndSpacingFolded(t *testing.T) {
	// The code is drawn from an upper-case alphabet and shown upper-case; a
	// phone keyboard may lower-case it or split it, as the Python card allows.
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)
	typed := strings.ToLower(res.UserCode[:3]) + " " + res.UserCode[3:] + " "
	if sc, body := env.answer(t, nativeDeviceToken, res.RequestID, typed, "approve"); sc != 200 || !strings.Contains(body, `"status":"approved"`) {
		t.Fatalf("approve with %q = %d %s", typed, sc, body)
	}
}

func TestOAuthNativeConsent_BadDecisionAndBody(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)
	for _, c := range []struct {
		name string
		body any
	}{
		{"unknown decision", map[string]string{"user_code": res.UserCode, "decision": "maybe"}},
		{"no decision", map[string]string{"user_code": res.UserCode}},
		{"a device_hash in the body", map[string]string{"user_code": res.UserCode, "decision": "approve", "device_hash": sha256Hex("x")}},
		{"an approver in the body", map[string]string{"user_code": res.UserCode, "decision": "approve", "approved_via": "paired-device"}},
	} {
		sc, body, _ := env.consentCall(t, "POST", "/v1/oauth/consent/"+res.RequestID+"/answer", nativeDeviceToken, c.body)
		if sc != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", c.name, sc, body)
		}
	}
	sc, _, _ := env.consentCall(t, "POST", "/v1/oauth/consent/"+res.RequestID+"/answer", nativeDeviceToken, nil)
	if sc != http.StatusBadRequest {
		t.Errorf("empty body = %d, want 400", sc)
	}
	if env.reqStatus(res.RequestID) != oauthReqPending || env.srv.oauth.Len() != 0 {
		t.Fatal("a malformed answer changed state")
	}
}

// ─── credentials ─────────────────────────────────────────────────────────────

func TestOAuthNativeConsent_RefusedCredentials(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)

	const (
		shareTok     = "a-room-share-key"
		connTok      = "gk_a-guest-connector-key"
		guestDevTok  = "a-guest-role-device"
		otherActTok  = "a-device-of-someone-else"
		revokedTok   = "a-revoked-device"
		expiredTok   = "an-expired-device"
		collabDevTok = "a-collaborator-device"
	)
	env.importLink(t, shareTok, ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/r1", Actor: oauthActor, Role: "owner", Room: "r1"})
	env.importLink(t, connTok, ShareLinkImport{Kind: ShareLinkKindConnector, Surface: "stage/guest/bob", Actor: "bob", Role: "guest"})
	env.importLink(t, guestDevTok, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/dev-guest", Actor: oauthActor, Role: "guest"})
	env.importLink(t, collabDevTok, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/dev-collab", Actor: oauthActor, Role: "collaborator"})
	env.importLink(t, otherActTok, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/dev-other", Actor: "someone", Role: "owner"})
	rev := env.importLink(t, revokedTok, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/dev-rev", Actor: oauthActor, Role: "owner"})
	if _, err := env.srv.shareLinks.Revoke(rev.LinkID); err != nil {
		t.Fatal(err)
	}
	env.importLink(t, expiredTok, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/dev-exp", Actor: oauthActor, Role: "owner", TTLHours: 0.00002})
	time.Sleep(150 * time.Millisecond)

	consent := env.consentToken(t)
	admin := mintScopedTestGrant(t, env.srv, "native-admin", ScopeAdmin)

	creds := []struct {
		name string
		tok  string
		want int
	}{
		{"no credential", "", 401},
		{"garbage", "not-a-credential", 401},
		{"a room share key", shareTok, 403},
		{"a connector key", connTok, 403},
		{"a guest-role device", guestDevTok, 403},
		{"a collaborator-role device", collabDevTok, 403},
		{"a device of another actor", otherActTok, 403},
		{"a revoked device", revokedTok, 401},
		{"an expired device", expiredTok, 401},
		{"the stage's oauth:consent grant", consent, 401},
		{"an admin grant", admin, 401},
		{"a body-less echo of the poll secret", res.PollSecret, 401},
	}
	for _, c := range creds {
		t.Run(c.name, func(t *testing.T) {
			if sc, body, _ := env.consentCall(t, "GET", "/v1/oauth/consent/pending", c.tok, nil); sc != c.want {
				t.Errorf("GET pending = %d %s, want %d", sc, body, c.want)
			}
			sc, body := env.answer(t, c.tok, res.RequestID, res.UserCode, "approve")
			if sc != c.want {
				t.Errorf("POST answer = %d %s, want %d", sc, body, c.want)
			}
		})
	}
	// None of that touched the request.
	if env.reqStatus(res.RequestID) != oauthReqPending || env.srv.oauth.Len() != 0 {
		t.Fatal("a refused credential changed state")
	}
	// The device that IS live still works afterwards.
	if sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, "approve"); sc != 200 {
		t.Fatalf("live device after the refusals = %d %s", sc, body)
	}
}

func TestOAuthNativeConsent_DeviceHashComesFromTheCredentialNotTheBody(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	otherHash := sha256Hex(nativeOtherToken)
	env.pairDevice(t, otherHash) // a second live owner device
	res := env.startFlow(t)

	sc, body := env.answer(t, nativeOtherToken, res.RequestID, res.UserCode, "approve")
	if sc != 200 {
		t.Fatalf("answer = %d %s", sc, body)
	}
	var ap struct {
		GrantID string `json:"grant_id"`
	}
	_ = json.Unmarshal([]byte(body), &ap)
	g, ok := env.srv.oauth.Grant(ap.GrantID)
	if !ok {
		t.Fatal("no grant")
	}
	if g.Consent.ApproverDevice != otherHash || g.ApprovedByDevice(testDeviceHash) {
		t.Errorf("grant device = %q, want the presenting device %q", g.Consent.ApproverDevice, otherHash)
	}
	if !g.ApproverDeviceLive(env.srv.shareLinks) {
		t.Error("ApproverDeviceLive false for a device verified a moment ago")
	}
	// A request that tries to name a different device is refused outright.
	res2 := env.startFlow(t)
	sc, _, _ = env.consentCall(t, "POST", "/v1/oauth/consent/"+res2.RequestID+"/answer", nativeOtherToken,
		map[string]string{"user_code": res2.UserCode, "decision": "approve", "device_hash": testDeviceHash})
	if sc != http.StatusBadRequest || env.reqStatus(res2.RequestID) != oauthReqPending {
		t.Fatalf("a body-supplied device_hash was not refused (%d)", sc)
	}
	// A share key presented as the credential does not approve either.
	env.importLink(t, "share-key-2", ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/r2", Actor: oauthActor, Role: "owner", Room: "r2"})
	if sc, _ := env.answer(t, "share-key-2", res2.RequestID, res2.UserCode, "approve"); sc != http.StatusForbidden {
		t.Fatalf("share key answer = %d, want 403", sc)
	}
	if env.srv.oauth.Len() != 1 {
		t.Fatalf("grants = %d, want only the one from the live device", env.srv.oauth.Len())
	}
}

// ─── lifecycle ───────────────────────────────────────────────────────────────

func TestOAuthNativeConsent_ExpiredUnknownAndReplay(t *testing.T) {
	env := newNativeConsentEnv(t, true)

	// Unknown id.
	if sc, body := env.answer(t, nativeDeviceToken, "oar-0000000000000000", "ABCDEF", "approve"); sc != http.StatusNotFound {
		t.Fatalf("unknown = %d %s, want 404", sc, body)
	}

	// Replay of an approve.
	res := env.startFlow(t)
	if sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, "approve"); sc != 200 {
		t.Fatalf("first answer = %d %s", sc, body)
	}
	for _, d := range []string{"approve", "deny"} {
		if sc, body := env.answer(t, nativeDeviceToken, res.RequestID, res.UserCode, d); sc != http.StatusConflict || !strings.Contains(body, "not_pending") {
			t.Errorf("replayed %s = %d %s, want 409 not_pending", d, sc, body)
		}
	}
	if env.srv.oauth.Len() != 1 {
		t.Fatalf("replay minted another grant: %d", env.srv.oauth.Len())
	}

	// Expiry: the clock passes the request's 10 minutes.
	res2 := env.startFlow(t)
	later := time.Now().UTC().Add(oauthRequestLifetime + time.Minute)
	env.state.now = func() time.Time { return later }
	if sc, body := env.answer(t, nativeDeviceToken, res2.RequestID, res2.UserCode, "approve"); sc != http.StatusGone || !strings.Contains(body, "expired") {
		t.Fatalf("expired answer = %d %s, want 410", sc, body)
	}
	if _, cards, _ := env.pendingList(t, nativeDeviceToken); len(cards) != 0 {
		t.Errorf("an expired request is still listed: %+v", cards)
	}
	// (The first request's unredeemed code also lapsed with the clock, so grants
	// are counted by the expired request's own state, not the store's length.)
	if env.reqStatus(res2.RequestID) != oauthReqExpired {
		t.Fatal("the expired request is not marked expired")
	}
	if env.state.reqs[res2.RequestID].grantID != "" {
		t.Fatal("an expired request produced a grant")
	}
}

func TestOAuthNativeConsent_RateLimitPerDevice(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	env.pairDevice(t, sha256Hex(nativeOtherToken))
	env.state.consentLim = newOAuthConsentLimiter(3, time.Minute)

	// Unauthenticated and refused-credential calls do not spend a device's budget.
	for i := 0; i < 10; i++ {
		env.answer(t, "", "oar-x", "A", "deny")
		env.answer(t, "garbage", "oar-x", "A", "deny")
	}
	for i := 0; i < 3; i++ {
		if sc, body := env.answer(t, nativeDeviceToken, "oar-0000000000000000", "ABCDEF", "deny"); sc != http.StatusNotFound {
			t.Fatalf("answer %d = %d %s, want 404 within the limit", i, sc, body)
		}
	}
	sc, body, hdr := env.consentCall(t, "POST", "/v1/oauth/consent/oar-0000000000000000/answer", nativeDeviceToken,
		map[string]string{"user_code": "ABCDEF", "decision": "deny"})
	if sc != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || !strings.Contains(body, "rate_limited") {
		t.Fatalf("over the limit = %d %s retry-after=%q", sc, body, hdr.Get("Retry-After"))
	}
	// A different device has its own budget.
	if sc, body := env.answer(t, nativeOtherToken, "oar-0000000000000000", "ABCDEF", "deny"); sc != http.StatusNotFound {
		t.Fatalf("second device = %d %s, want 404 (its own budget)", sc, body)
	}
	// And the window slides.
	l := newOAuthConsentLimiter(1, time.Minute)
	base := time.Now()
	l.now = func() time.Time { return base }
	if !l.allow("k") || l.allow("k") {
		t.Fatal("limiter did not allow exactly one")
	}
	l.now = func() time.Time { return base.Add(61 * time.Second) }
	if !l.allow("k") {
		t.Fatal("limiter did not recover after the window")
	}
}

// ─── what the card shows ─────────────────────────────────────────────────────

func TestOAuthNativeConsent_ClientNameIsSanitisedAndMarkedAClaim(t *testing.T) {
	env := newNativeConsentEnv(t, true)
	evil := "Cl‮aude​\x00\x1b[31m \"Official\"\n“Approve”    Anthropic " + strings.Repeat("x", 200)
	env.cimd.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{
			"client_id": testClientID, "client_name": evil, "redirect_uris": []string{testRedirectURI},
			"grant_types": []string{"authorization_code"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none",
		})
		_, _ = w.Write(b)
	})
	env.startFlow(t)
	_, cards, raw := env.pendingList(t, nativeDeviceToken)
	if len(cards) != 1 {
		t.Fatalf("cards = %s", raw)
	}
	name := cards[0].ClientNameClaim
	if len([]rune(name)) > oauthConsentTextMax {
		t.Errorf("name not capped: %d runes", len([]rune(name)))
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == 0x202e || r == 0x200b || r == 0xa0 || r == '"' || r == '\'' || r == 0x201c || r == 0x201d {
			t.Errorf("name %q keeps %U", name, r)
		}
	}
	if !strings.HasPrefix(name, "Claude") || strings.Contains(name, "  ") {
		t.Errorf("name = %q", name)
	}
	if cards[0].ClientHost != "claude.ai" || !strings.Contains(cards[0].ClientNameNote, "not verified") {
		t.Errorf("card = %+v", cards[0])
	}
}

func TestOAuthCleanText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Claude", "Claude"},
		{"  a \t b\n c  ", "a b c"}, // tab and newline are control: dropped, not spaced
		{"x‮y​z", "xyz"},
		{"“quoted” \"too\" 'and' `this`", "quoted too and this"},
		{"a b", "ab"},
		{"", ""},
		{strings.Repeat("é", 50), strings.Repeat("é", 40)},
	}
	for _, c := range cases {
		if got := oauthCleanText(c.in, oauthConsentTextMax); got != c.want {
			t.Errorf("oauthCleanText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ─── where the routes are not ────────────────────────────────────────────────

func TestOAuthNativeConsent_NotOnThePublicListenerAndGrantRoutesUnchanged(t *testing.T) {
	for _, p := range []string{
		"/v1/oauth/consent/pending", "/v1/oauth/consent/oar-1/answer",
		"/v1/oauth/requests/oar-1/approve", "/oauth/consent/pending",
	} {
		if isOAuthListenerPath(p) {
			t.Errorf("%s is on the public listener allowlist", p)
		}
	}
	env := newNativeConsentEnv(t, true)
	res := env.startFlow(t)
	// The gate exemption is exact: neighbouring internal paths stay gated.
	for _, p := range []string{"/v1/oauth/consent", "/v1/oauth/consent/", "/v1/oauth/consent/a/b/answer", "/v1/oauth/grants"} {
		sc, body, _ := env.consentCall(t, "GET", p, "", nil)
		if sc != http.StatusUnauthorized || errorType(t, body) != "missing_grant" {
			t.Errorf("GET %s = %d %s, want the gate's 401 missing_grant", p, sc, body)
		}
	}
	// A device credential does not open the grant-gated approve route.
	if sc, body := env.post(t, "/v1/oauth/requests/"+res.RequestID+"/approve", nativeDeviceToken,
		map[string]string{"approved_via": "paired-device", "device_hash": testDeviceHash}); sc != http.StatusForbidden {
		t.Errorf("approve route with a device credential = %d %s, want 403", sc, body)
	}
	// And the grant-gated routes still work beside the native ones.
	if sc, body := env.post(t, "/v1/oauth/requests/"+res.RequestID+"/deny", env.consentToken(t), map[string]string{}); sc != 200 {
		t.Errorf("grant-gated deny = %d %s", sc, body)
	}
}

// The notify seam stays what it was: when native consent is OFF and a test (or
// a caller) sets st.notify, it is still the delivery.
func TestOAuthNativeConsent_OffKeepsTheNotifySeam(t *testing.T) {
	env := newNativeConsentEnv(t, false)
	var got []oauthConsentNotice
	env.state.notify = func(ctx context.Context, target string, p oauthConsentNotice) error {
		got = append(got, p)
		return nil
	}
	res := env.startFlow(t)
	if len(got) != 1 || got[0].RequestID != res.RequestID {
		t.Fatalf("seam saw %+v", got)
	}
}
