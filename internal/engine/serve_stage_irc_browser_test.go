package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

type browserIRCFixture struct {
	*oauthAuthzEnv
	a      *stageIRCBrowser
	h      http.Handler
	client *fakeStageIRC
	g      *OAuthGrant
	owner  *ShareLink
	clock  time.Time
}

func newBrowserIRCFixture(t *testing.T) *browserIRCFixture {
	t.Helper()
	s := newNativeConsentEnv(t, true)
	owner := s.importLink(t, nativeOtherToken, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/adapter-fixture", Actor: oauthActor, Role: "owner"})
	g, err := s.srv.oauth.CreateGrant(OAuthGrantInput{ClientID: stageOAuthStageWebClient, Actor: oauthActor, Delegate: oauthDelegate, Scope: []string{OAuthScopeMCPConnector}, Resource: s.srv.oauthSettings().Resource,
		Consent: OAuthConsent{RequestID: "req-0123456789abcdef", ApprovedVia: OAuthApprovedViaPairedDevice, ApproverDevice: owner.IntegrityHash}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	client := &fakeStageIRC{name: "Chaz"}
	s.srv.mcpServer = &MCPServer{stageIRC: &stageIRC{seats: map[string]stageIRCSeat{stageOAuthStageWebClient: {grantID: g.GrantID, name: "Chaz", client: client}},
		journal: ircrelay.LocalJournal{Dir: dir}}}
	cfg := StageUIConfig{Upstream: "none", NativeDoors: true, AppLanding: true, IRCBrowser: true, PublicHost: "stage.example.test"}
	cfg.appFrontDoor = s.srv.stageAppHandler(cfg)
	a, ok := cfg.appFrontDoor.(*stageIRCBrowser)
	if !ok {
		t.Fatal("not a browser app handler")
	}
	f := &browserIRCFixture{s, a, stageUIHandlerOf(t, cfg), client, g, owner, time.Now()}
	a.now = func() time.Time { return f.clock }
	return f
}
func (f *browserIRCFixture) get(path, device string) *httptest.ResponseRecorder {
	return appVisit(f.h, http.MethodGet, path, device, "")
}
func (f *browserIRCFixture) post(path, device, origin string, body map[string]any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "https://stage.example.test"+path, strings.NewReader(string(raw)))
	if device != "" {
		r.AddCookie(&http.Cookie{Name: oauthDeviceCookie, Value: device})
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

var fixtureConsentProof = regexp.MustCompile(`const proof="([A-Za-z0-9_-]+)"`)

func (f *browserIRCFixture) consentProof(t *testing.T, device string) string {
	t.Helper()
	page := f.get("/irc", device)
	m := fixtureConsentProof.FindStringSubmatch(page.Body.String())
	if page.Code != 200 || m == nil {
		t.Fatalf("no usable consent page: %d %q", page.Code, page.Body.String())
	}
	return m[1]
}

const fixtureBrowserOrigin = "https://stage.example.test"

func (f *browserIRCFixture) approve(t *testing.T, post bool) {
	t.Helper()
	if r := f.post("/irc/approve", nativeDeviceToken, fixtureBrowserOrigin, map[string]any{"proof": f.consentProof(t, nativeDeviceToken), "post": post}); r.Code != 204 {
		t.Fatalf("failed approval: %d %s", r.Code, r.Body)
	}
}
func TestStageIRCBrowserConsentIsDeviceScopedAndReadDoesNotAllowPost(t *testing.T) {
	f := newBrowserIRCFixture(t)
	if f.get("/", "").Body.String() != stageAppPublicPage || f.get("/", nativeDeviceToken).Body.String() != stageAppPublicPage {
		t.Fatal("public or unapproved home leaked app")
	}
	if f.get("/irc/sync", nativeDeviceToken).Code != 404 || f.client.reads != 0 {
		t.Fatal("pairing alone read IRC")
	}
	body := map[string]any{"proof": f.consentProof(t, nativeDeviceToken)}
	for _, x := range []struct{ device, origin string }{
		{"", fixtureBrowserOrigin}, {nativeOtherToken, fixtureBrowserOrigin}, {nativeDeviceToken, ""}, {nativeDeviceToken, "https://elsewhere.example"},
	} {
		if r := f.post("/irc/approve", x.device, x.origin, body); r.Code != 403 && r.Code != 404 {
			t.Fatalf("unexpected approval result: %d", r.Code)
		}
	}
	if r := f.post("/irc/approve", nativeDeviceToken, fixtureBrowserOrigin, body); r.Code != 204 {
		t.Fatalf("approval: %d %q", r.Code, r.Body.String())
	}
	if r := f.post("/irc/approve", nativeDeviceToken, fixtureBrowserOrigin, body); r.Code != 403 {
		t.Fatal("approval replay")
	}
	if f.get("/", nativeDeviceToken).Body.String() != stageAppPrivatePage || f.get("/", nativeOtherToken).Body.String() != stageAppPublicPage || f.get("/", "").Body.String() != stageAppPublicPage {
		t.Fatal("app discovery escaped admission")
	}
	r := f.get("/irc/sync", nativeDeviceToken)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "other-msg") || f.client.reads != 1 {
		t.Fatal("no server history")
	}
	if f.get("/irc/sync", nativeOtherToken).Code != 404 || f.get("/irc/send-proof", nativeDeviceToken).Code != 404 || f.client.sends != 0 {
		t.Fatal("read permission allowed posting or crossed device")
	}
	if f.get("/irc/anything", nativeDeviceToken).Code != 404 {
		t.Fatal("app owns a nonapplication route")
	}
	if r := f.post("/irc/revoke", nativeDeviceToken, fixtureBrowserOrigin, map[string]any{"proof": f.consentProof(t, nativeDeviceToken)}); r.Code != 204 {
		t.Fatalf("revoke: %d %q", r.Code, r.Body.String())
	}
	if f.get("/", nativeDeviceToken).Body.String() != stageAppPublicPage || f.get("/irc/sync", nativeDeviceToken).Code != 404 {
		t.Fatal("revoked access survived")
	}
}

func TestStageIRCBrowserSendIsExplicitOneUseAndUsesNativeJournal(t *testing.T) {
	f := newBrowserIRCFixture(t)
	f.approve(t, true)
	proof := func() string {
		r := f.get("/irc/send-proof", nativeDeviceToken)
		var out map[string]string
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &out) != nil || out["proof"] == "" {
			t.Fatalf("send proof: %d %q", r.Code, r.Body.String())
		}
		return out["proof"]
	}
	body := map[string]any{"proof": proof(), "request_id": "fixture-request-123456", "text": "fixture line"}
	if r := f.post("/irc/send", nativeDeviceToken, "https://elsewhere.example", body); r.Code != 403 {
		t.Fatal("cross-origin send was accepted")
	}
	first := f.post("/irc/send", nativeDeviceToken, fixtureBrowserOrigin, body)
	if first.Code != 200 || !strings.Contains(first.Body.String(), "server-id-Chaz") || f.client.sends != 1 {
		t.Fatalf("not observed: %d %q", first.Code, first.Body.String())
	}
	if r := f.post("/irc/send", nativeDeviceToken, fixtureBrowserOrigin, body); r.Code != 403 {
		t.Fatal("send proof replay")
	}
	body["proof"] = proof()
	if r := f.post("/irc/send", nativeDeviceToken, fixtureBrowserOrigin, body); r.Code != 200 || r.Body.String() != first.Body.String() || f.client.sends != 1 {
		t.Fatal("stable native receipt was not reused")
	}
}

func TestStageIRCBrowserLiveRevocationAndExpiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revoke func(*testing.T, *browserIRCFixture)
	}{
		{"admission expired", func(t *testing.T, f *browserIRCFixture) { f.clock = f.clock.Add(ircBrowserTTL) }},
		{"phone revoked", func(t *testing.T, f *browserIRCFixture) {
			if _, err := f.srv.shareLinks.Revoke(f.deviceLink.LinkID); err != nil {
				t.Fatal(err)
			}
		}},
		{"adapter approver revoked", func(t *testing.T, f *browserIRCFixture) {
			if _, err := f.srv.shareLinks.Revoke(f.owner.LinkID); err != nil {
				t.Fatal(err)
			}
		}},
		{"adapter grant revoked", func(t *testing.T, f *browserIRCFixture) {
			if _, err := f.srv.oauth.Revoke(f.g.GrantID, "test", "fixture"); err != nil {
				t.Fatal(err)
			}
		}},
		{"adapter grant expired", func(t *testing.T, f *browserIRCFixture) { f.srv.oauth.now = func() time.Time { return f.g.ExpiresAt } }},
		{"web listener restarted", func(t *testing.T, f *browserIRCFixture) {
			c := StageUIConfig{Upstream: "none", NativeDoors: true, AppLanding: true, IRCBrowser: true, PublicHost: "stage.example.test"}
			c.appFrontDoor = f.srv.stageAppHandler(c)
			f.h = stageUIHandlerOf(t, c)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrowserIRCFixture(t)
			f.approve(t, true)
			tc.revoke(t, f)
			if f.get("/", nativeDeviceToken).Body.String() != stageAppPublicPage || f.get("/irc/sync", nativeDeviceToken).Code != 404 || f.get("/irc/send-proof", nativeDeviceToken).Code != 404 || f.client.reads != 0 || f.client.sends != 0 {
				t.Fatal("permission no longer active was used")
			}
		})
	}
	f := newBrowserIRCFixture(t)
	challenge := f.consentProof(t, nativeDeviceToken)
	f.clock = f.clock.Add(ircProofTTL)
	if r := f.post("/irc/approve", nativeDeviceToken, fixtureBrowserOrigin, map[string]any{"proof": challenge}); r.Code != 403 {
		t.Fatal("expired proof used")
	}
}

func TestStageIRCBrowserRejectsUnconfiguredGrantAndWiderModes(t *testing.T) {
	f := newBrowserIRCFixture(t)
	f.approve(t, true)
	p := f.srv.mcpServer.stageIRC
	seat := p.seats[stageOAuthStageWebClient]
	p.seats[stageOAuthDotClient] = stageIRCSeat{grantID: "fixture-other", name: "CogDot", client: &fakeStageIRC{name: "CogDot"}}
	if f.get("/irc/sync", nativeDeviceToken).Code != 404 || f.get("/", nativeDeviceToken).Body.String() != stageAppPublicPage {
		t.Fatal("two-seat backend selected")
	}
	delete(p.seats, stageOAuthDotClient)

	for _, tc := range []struct{ name, client, delegate, scope, resource string }{
		{"other client", stageOAuthDotClient, oauthDelegate, OAuthScopeMCPConnector, f.g.Resource},
		{"not connector scope", stageOAuthStageWebClient, oauthDelegate, "fixture:profile", f.g.Resource},
		{"another delegate", stageOAuthStageWebClient, oauthGeminiSeat, OAuthScopeMCPConnector, f.g.Resource},
		{"another resource", stageOAuthStageWebClient, oauthDelegate, OAuthScopeMCPConnector, "https://other.example/mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := f.srv.oauth.CreateGrant(OAuthGrantInput{ClientID: tc.client, Actor: oauthActor, Delegate: tc.delegate, Scope: []string{tc.scope}, Resource: tc.resource, Consent: f.g.Consent})
			if err != nil {
				t.Fatal(err)
			}
			replacement := seat
			replacement.grantID = g.GrantID
			p.seats[stageOAuthStageWebClient] = replacement
			if r := f.get("/irc", nativeDeviceToken); r.Code != 503 || r.Body.String() != stageAppIRCUnavailable {
				t.Fatalf("invalid adapter created approval: %d", r.Code)
			}
		})
	}
	p.seats[stageOAuthStageWebClient] = seat
	cfg := StageUIConfig{Upstream: "none", NativeDoors: true, AppLanding: true, PublicHost: "stage.example.test"}
	cfg.appFrontDoor = f.srv.stageAppHandler(cfg)
	h := stageUIHandlerOf(t, cfg)
	if appVisit(h, http.MethodGet, "/irc", nativeDeviceToken, "").Code != 503 || appVisit(h, http.MethodGet, "/irc/sync", nativeDeviceToken, "").Code != 404 {
		t.Fatal("feature was available without opt-in")
	}
	if f.client.reads != 0 || f.client.sends != 0 {
		t.Fatal("invalid authority reached transport")
	}
}

func TestStageIRCBrowserExpiredSendProofCannotSurviveReapproval(t *testing.T) {
	f := newBrowserIRCFixture(t)
	f.approve(t, true)
	f.clock = f.clock.Add(ircBrowserTTL - time.Minute)
	r := f.get("/irc/send-proof", nativeDeviceToken)
	var out map[string]string
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &out) != nil || out["proof"] == "" {
		t.Fatal("missing send proof")
	}
	f.clock = f.clock.Add(time.Minute)
	f.approve(t, true)
	if r := f.post("/irc/send", nativeDeviceToken, fixtureBrowserOrigin, map[string]any{"proof": out["proof"], "request_id": "fixture-request-123456", "text": "fixture line"}); r.Code != 403 || f.client.sends != 0 {
		t.Fatal("old posting proof survived reapproval")
	}
}
