// serve_oauth_register.go — a narrow RFC 7591 registration endpoint for the
// Cog Gemini seat, and the redirect rule that seat signs in under.
//
// Why. Gemini's custom Connected Apps (gemini.google.com, Settings → Connected
// Apps → Add a custom app) sign in to an MCP server's authorization server by
// dynamic client registration, or else by a client id typed into the form. It
// does not use CIMD. This AS only knows CIMD clients and a fixed seat list, so
// Gemini had no way in.
//
// What. POST /oauth/register exists only when oauth.registration is on. It is
// not a general registration endpoint: it registers exactly one client, the
// cog-gemini seat, and nothing else.
//
//   - Every redirect_uri in the request must be a Google Connected Apps
//     callback (oauthGoogleConnectedAppsRedirect): https, no userinfo, port,
//     query or fragment, host oauth-redirect{,-sandbox,-test}.googleusercontent.com,
//     path /r/<id> or /a/<id>. One bad entry refuses the whole request.
//   - The answer is always the same client: client_id is the stage's own
//     cog-gemini URL (origin of oauth.resource + /oauth/clients/cog-gemini),
//     token_endpoint_auth_method none (public client, PKCE, no secret), the
//     redirect_uris echoed back. Registering twice is harmless: nothing is
//     stored, so there is nothing to leak, fill or clean up.
//   - The same client id can be typed into Gemini's manual "Advanced" form
//     with no secret, so the seat works whichever route Gemini takes.
//
// Registration grants nothing. A token still needs the owner's approval on a
// paired screen at /authorize, exactly as for claude.ai and ChatGPT, and the
// door still admits only the chaz actor through a registered client
// (serve_stage_ui_oauth_door.go). What this adds is a way to ASK.
//
// The redirect rule. At /authorize, a cog-gemini request does not use the
// global exact list (oauth.redirect_uris). If an exact URI is pinned for the
// seat (STAGE_OAUTH_COG_GEMINI_REDIRECT_URI, else
// oauth.client_redirect_uris.cog-gemini), only that URI is accepted, byte for
// byte. If none is pinned, the Google callback rule above is the check, and
// only while oauth.registration is on. Google's callback path carries an id we
// can only learn from Gemini's first request, so the rule is what lets the
// first sign-in through; pinning the observed URI afterwards narrows it back to
// an exact match.
package engine

import (
	"encoding/json"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oauthRegisterPath = "/oauth/register"

	// oauthRegisterMaxBody bounds the registration request body.
	oauthRegisterMaxBody = 16 << 10
	// oauthRegisterMaxRedirects bounds redirect_uris (the CIMD document rule).
	oauthRegisterMaxRedirects = 16
	// oauthGeminiClientKey is the seat's stage-client key.
	oauthGeminiClientKey = "cog-gemini"
)

// oauthGoogleRedirectHosts are the callback hosts Google's Connected Apps
// platform documents for OAuth sign-in to an MCP server.
var oauthGoogleRedirectHosts = map[string]bool{
	"oauth-redirect.googleusercontent.com":         true,
	"oauth-redirect-sandbox.googleusercontent.com": true,
	"oauth-redirect-test.googleusercontent.com":    true,
}

// oauthGoogleConnectedAppsRedirect reports whether uri is a Google Connected
// Apps callback: https://<host>/r/<id> or https://<host>/a/<id>, host one of
// oauthGoogleRedirectHosts, id one non-empty segment of [A-Za-z0-9._-].
// Checked on the string as received: it must parse and re-serialise to itself,
// so no escaping, dot segment or case trick gets a different URI past it.
func oauthGoogleConnectedAppsRedirect(uri string) bool {
	if len(uri) > 512 {
		return false
	}
	u, err := url.Parse(uri)
	if err != nil || u.String() != uri {
		return false
	}
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return false
	}
	if !oauthGoogleRedirectHosts[u.Host] {
		return false
	}
	var id string
	switch {
	case strings.HasPrefix(u.Path, "/r/"):
		id = u.Path[len("/r/"):]
	case strings.HasPrefix(u.Path, "/a/"):
		id = u.Path[len("/a/"):]
	default:
		return false
	}
	if id == "" || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false // includes '/', '%' and anything else
		}
	}
	return true
}

// oauthRuleClientFor returns the stage client a client_id names when that
// client signs in under a redirect rule (cog-gemini), else false.
func oauthRuleClientFor(clientID string, set oauthSettings) (oauthStageClient, bool) {
	origin, ok := oauthClientOrigin(set.Resource)
	if !ok {
		return oauthStageClient{}, false
	}
	for _, c := range oauthStageClients {
		if c.RedirectRule != nil && origin+c.Path == clientID {
			return c, true
		}
	}
	return oauthStageClient{}, false
}

// redirectAcceptable is the rule client's redirect check at /authorize: a
// pinned URI is matched exactly; with none pinned the rule decides, and only
// while registration is on.
func (c oauthStageClient) redirectAcceptable(uri string, set oauthSettings, getenv func(string) string) bool {
	if pinned := c.redirectURIsWith(getenv, set.ClientRedirectURIs); len(pinned) > 0 {
		return oauthRedirectAllowed(pinned, uri)
	}
	return set.Registration && c.RedirectRule != nil && c.RedirectRule(uri)
}

// oauthRegisterRequest is the subset of RFC 7591 client metadata read here.
type oauthRegisterRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
}

// oauthRegisterError answers an RFC 7591 §3.2.2 error.
func oauthRegisterError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

// handleOAuthRegister serves POST /oauth/register.
func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	set := s.oauthSettings()
	if !set.Registration {
		// Off: the path behaves as if it were not there.
		http.NotFound(w, r)
		return
	}
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		oauthRegisterError(w, http.StatusUnsupportedMediaType, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthRegisterMaxBody)
	var req oauthRegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		oauthRegisterError(w, http.StatusBadRequest, "invalid_client_metadata", "malformed registration request")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > oauthRegisterMaxRedirects {
		oauthRegisterError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must list 1 to 16 URIs")
		return
	}
	for _, u := range req.RedirectURIs {
		if !oauthGoogleConnectedAppsRedirect(u) {
			if len(u) > 200 { // unauthenticated input: bound what reaches the log
				u = u[:200] + "…"
			}
			slog.Warn("oauth: registration refused: redirect_uri is not a Google Connected Apps callback", "redirect_uri", u)
			oauthRegisterError(w, http.StatusBadRequest, "invalid_redirect_uri",
				"this server registers only Google Connected Apps callbacks")
			return
		}
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			oauthRegisterError(w, http.StatusBadRequest, "invalid_client_metadata", "grant_types may only be authorization_code and refresh_token")
			return
		}
	}
	for _, rt := range req.ResponseTypes {
		if rt != "code" {
			oauthRegisterError(w, http.StatusBadRequest, "invalid_client_metadata", "response_types may only be code")
			return
		}
	}
	origin, ok := oauthClientOrigin(set.Resource)
	if !ok {
		oauthRegisterError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the server has no usable resource origin")
		return
	}
	var gemini oauthStageClient
	for _, c := range oauthStageClients {
		if c.Key == oauthGeminiClientKey {
			gemini = c
		}
	}
	// A request for a secret-based method is answered with "none" (RFC 7591
	// §3.2.1 lets the server replace a requested value); logged so a client
	// that insists on a secret is visible.
	if m := req.TokenEndpointAuthMethod; m != "" && m != "none" {
		slog.Info("oauth: registration asked for a secret auth method; answered with none", "requested", m)
	}
	redirects := append([]string(nil), req.RedirectURIs...)
	slog.Info("oauth: cog-gemini registration", "redirect_uris", strings.Join(redirects, " "))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id":                  origin + gemini.Path,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                gemini.Name,
		"redirect_uris":              redirects,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"scope":                      OAuthScopeMCPConnector,
	})
}
