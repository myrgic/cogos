package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func appVisit(h http.Handler, method, path, cookie, header string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://stage.example.test"+path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: oauthDeviceCookie, Value: cookie})
	}
	if header != "" {
		req.Header.Set(GrantHeaderName, header)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStageAppFrontDoor_RecognizesOwnerButNeverGrantsIRC(t *testing.T) {
	e := newNativeConsentEnv(t, true)
	c := StageUIConfig{NativeDoors: true, AppLanding: true, Upstream: "none", PublicHost: "stage.example.test", appFrontDoor: http.HandlerFunc(e.srv.serveStageAppFrontDoor)}
	h := stageUIHandlerOf(t, c)
	other := "fixture-other-device"
	e.importLink(t, other, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/other", Actor: "other", Role: "owner"})
	for _, tc := range []struct {
		path, cookie, header string
		code                 int
		body                 string
	}{
		{"/", "", "", 200, stageAppPublicPage},
		{"/", nativeDeviceToken, "", 200, stageAppPublicPage},
		{"/irc", "", "", 404, stageAppPublicPage},
		{"/irc", other, "", 404, stageAppPublicPage},
		{"/irc", "", nativeDeviceToken, 404, stageAppPublicPage},
		{"/irc?device=" + nativeDeviceToken, "", "", 404, stageAppPublicPage},
		{"/irc", nativeDeviceToken, "", 503, stageAppIRCUnavailable},
	} {
		rec := appVisit(h, "GET", tc.path, tc.cookie, tc.header)
		if rec.Code != tc.code || rec.Body.String() != tc.body {
			t.Fatalf("GET %s: code=%d body=%s", strings.Split(tc.path, "?")[0], rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "private, no-store" || rec.Header().Get("Set-Cookie") != "" || rec.Header().Get("Location") != "" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatal("unexpected cache, session, redirect or frame behavior")
		}
	}
	if _, err := e.srv.shareLinks.Revoke(e.deviceLink.LinkID); err != nil {
		t.Fatal(err)
	}
	if rec := appVisit(h, "GET", "/irc", nativeDeviceToken, ""); rec.Code != 404 || rec.Body.String() != stageAppPublicPage {
		t.Fatal("revoked device was recognized")
	}
	for _, path := range []string{"/", "/irc"} {
		if rec := appVisit(h, "HEAD", path, "", ""); rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s returned a body", path)
		}
		if rec := appVisit(h, "POST", path, "", ""); rec.Code != 405 || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST %s not refused", path)
		}
	}
}

func TestStageAppFrontDoor_ListenerOwnership(t *testing.T) {
	fake := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })
	cfg := StageUIConfig{Upstream: "none", PublicHost: "stage.example.test", NativeDoors: true, appFrontDoor: fake}
	probe := func(c StageUIConfig, path string) int {
		return appVisit(stageUIHandlerOf(t, c), "GET", path, "", "").Code
	}
	if probe(cfg, "/") != 404 {
		t.Fatal("changed the default root")
	}
	cfg.AppLanding = true
	if probe(cfg, "/") != 202 || probe(cfg, "/irc") != 202 {
		t.Fatal("native listener did not own exact paths")
	}
	for _, p := range []string{"/irc/", "/irc/sub", "/ir%63", "/random"} {
		if probe(cfg, p) != 404 {
			t.Fatalf("claimed %s", p)
		}
	}
	cfg.NativeDoors = false
	if probe(cfg, "/") != 404 {
		t.Fatal("non-native listener claimed root")
	}
	cfg.NativeDoors = true
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201) }))
	defer up.Close()
	cfg.Upstream = up.URL
	if probe(cfg, "/") != 201 || probe(cfg, "/irc") != 201 {
		t.Fatal("changed the proxy listener")
	}
	var global Config
	on, off := true, false
	applyStageUISection(&global, &stageUISection{AppLanding: &on})
	if !global.StageUI.AppLanding {
		t.Fatal("config did not opt in")
	}
	applyStageUISection(&global, &stageUISection{AppLanding: &off})
	if global.StageUI.AppLanding {
		t.Fatal("config could not opt out")
	}
}
