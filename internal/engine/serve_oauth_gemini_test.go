package engine

import (
	"net/http"
	"strings"
	"testing"
)

var syntheticGemini = OAuthGeminiConfig{
	ClientID:    oauthGeminiClientPrefix + "synthetic-cimd-fixture",
	RedirectURI: oauthGeminiCallbackPrefix + "synthetic-cimd-fixture",
}

func TestPersonalGeminiExactPair(t *testing.T) {
	e := newOAuthAuthzEnv(t)
	c := &e.srv.cfg.OAuth
	c.AllowedClientHosts = append(c.AllowedClientHosts, testCIMDHost, oauthGeminiMetadataHost)
	c.RedirectURIs = append(c.RedirectURIs, testRedirectURI, syntheticGemini.RedirectURI)
	q := validQuery()
	q.Set("client_id", syntheticGemini.ClientID)
	q.Set("redirect_uri", syntheticGemini.RedirectURI)
	reject := func(name, client, redirect, state, method string) {
		t.Helper()
		q.Set("client_id", client)
		q.Set("redirect_uri", redirect)
		q.Set("state", state)
		q.Set("code_challenge_method", method)
		if code, _, _ := e.authorize(t, q, "application/json"); code != http.StatusBadRequest {
			t.Errorf("%s: status=%d, want 400", name, code)
		}
	}
	reject("disabled despite generic lists", syntheticGemini.ClientID, syntheticGemini.RedirectURI, "short", "S256")
	c.PersonalGemini = syntheticGemini
	reject("wrong metadata ID", syntheticGemini.ClientID+"-other", syntheticGemini.RedirectURI, "short", "S256")
	reject("Google callback with legacy client", testClientID, syntheticGemini.RedirectURI, "short", "S256")
	reject("Google client with legacy callback", syntheticGemini.ClientID, testRedirectURI, "short", "S256")
	reject("metadata alias", syntheticGemini.ClientID+"?alias=1", syntheticGemini.RedirectURI, "short", "S256")
	reject("oversize matched state", syntheticGemini.ClientID, syntheticGemini.RedirectURI, strings.Repeat("s", oauthGeminiStateMax+1), "S256")
	reject("malformed state", syntheticGemini.ClientID, syntheticGemini.RedirectURI, "s\r\n", "S256")
	reject("plain PKCE", syntheticGemini.ClientID, syntheticGemini.RedirectURI, "short", "plain")
	reject("legacy state cap unchanged", testClientID, testRedirectURI, strings.Repeat("s", oauthStateMax+1), "S256")
	if hits := e.cimd.hitCount(); hits != 0 {
		t.Errorf("cheap rejections fetched %d CIMD documents", hits)
	}
	c.PersonalGemini.RedirectURI += "-wrong-id"
	reject("invalid pin fails closed", syntheticGemini.ClientID, c.PersonalGemini.RedirectURI, "short", "S256")
}

func TestPersonalGeminiNativeDoor(t *testing.T) {
	e := newOAuthDoorEnv(t, func(c *Config) { c.OAuth.PersonalGemini = syntheticGemini })
	f := newFakeCIMDHostNamed(t, oauthGeminiMetadataHost, syntheticGemini.ClientID, syntheticGemini.RedirectURI)
	e.hosts[oauthGeminiMetadataHost] = f
	e.wireHosts(e.s.asState().cimd)

	dot := e.signIn(stageOAuthDotClient, doorChatGPTCB, doorVerifierAlt)
	tok := e.signInWithState(syntheticGemini.ClientID, syntheticGemini.RedirectURI, testVerifier, strings.Repeat("s", oauthStateMax+100), "")
	if f.hitCount() != 1 {
		t.Errorf("Google metadata fetched %d times; want 1", f.hitCount())
	}
	g, ok := e.s.oauth.Resolve(tok.AccessToken)
	if !ok || g.Grant.Actor != oauthActor || g.Grant.Delegate != oauthGeminiSeat {
		t.Fatal("expected independent Gemini-labelled grant under the existing owner")
	}
	p, ok := stageOAuthPrincipalOf(g.Grant, syntheticGemini)
	att := stageOAuthAttribution(p)
	if !ok || att.Origin["actor"] != oauthGeminiSeat || att.Origin["principal"] != oauthActor {
		t.Fatal("missing Gemini seat attribution")
	}
	if _, ok := stageOAuthPrincipalOf(g.Grant, OAuthGeminiConfig{}); ok {
		t.Fatal("disabled configuration still admits old grant")
	}
	legacy := *g.Grant
	legacy.Delegate = oauthDelegate
	if _, ok := stageOAuthPrincipalOf(&legacy, syntheticGemini); ok {
		t.Fatal("unverified historical generic grant took Gemini seat")
	}
	_, tools := e.connect(tok.AccessToken)
	if !hasTool(tools, "post_message") || len(tools) != len(stageToolNames) {
		t.Fatal("Gemini did not receive exactly the Stage tool tier")
	}
	for _, tl := range tools {
		if strings.HasPrefix(tl.Name, "cog_") {
			t.Errorf("operator tool %s exposed", tl.Name)
		}
	}
	if _, err := e.s.oauth.Revoke(g.Grant.GrantID, "test", "revoke Gemini only"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.s.oauth.Resolve(tok.AccessToken); ok {
		t.Fatal("revoked Gemini grant still resolves")
	}
	e.connect(dot.AccessToken)
}
