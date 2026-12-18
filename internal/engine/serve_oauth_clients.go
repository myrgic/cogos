// serve_oauth_clients.go — the kernel serving the CIMD client-metadata
// documents (draft-ietf-oauth-client-id-metadata-document) for the OAuth
// clients whose documents the stage hosts today: dsh, cog-duet, cog-codex, stage-web,
// and the kernel-only cog-gemini.
//
// A port of stage-python oauth_clients.py. The kernel's own /authorize
// (serve_oauth_cimd.go) FETCHES these documents over SSRF-guarded https and
// requires, per document:
//
//	client_id                  == the URL it was fetched from, byte for byte
//	token_endpoint_auth_method == "none" (public client: PKCE, no secret)
//	redirect_uris              1..16 entries, and the request's redirect_uri
//	                           must also be on oauth.redirect_uris
//
// Where they are served. On the API mux (:6932, loopback) always. On a
// public stage_ui listener only when that listener has no upstream
// (upstream: none) or owns the path (owned_prefixes covering /oauth/clients):
// a listener still proxying to Python leaves https://<host>/oauth/clients/*
// to Python unless the operator moves it (serve_stage_ui_oauth_door.go). And
// /authorize resolves a client_id that names one of these documents in
// process (oauthLocalClientMetadata), so a sign-in for cog-duet or cog-codex
// no longer goes out through the tunnel to fetch it.
//
// The redirect URI may also come from kernel.yaml
// (oauth.client_redirect_uris.<key>), between the env var and the default;
// that is the redirect-URI parity step of the cutover (amendment §6, A3).
//
// Same rules as the Python module, kept deliberately:
//
//   - Derivation, not configuration, for the identity half. client_id is
//     the scheme://host of the resource the AS issues tokens for
//     (oauthSettings().Resource, which kernel.yaml keeps equal to the stage's
//     STAGE_OAUTH_RESOURCE) plus the client's fixed path, so a document can
//     never advertise an id other than the URL it is served at publicly.
//   - Only the redirect URI is configurable, by the SAME env var per client
//     the stage reads, with the same defaults and the same precedence: unset
//     or empty falls back to the default; set to whitespace means "none".
//   - A client with no redirect URI is not served (404), never served with a
//     guessed one. cog-duet has no default on purpose: claude.ai's callback
//     is an operator input.
//
// Every document is public, carries nothing private and is served unkeyed.
package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// oauthStageClient is one CIMD client registration (oauth_clients.Client).
type oauthStageClient struct {
	Key             string // short registry key
	Path            string // the path the document is served at (== the client_id's path)
	Name            string // client_name declared in the document (display only)
	RedirectEnv     string // env var holding this client's redirect URI
	DefaultRedirect string // "" = none: must be configured to be served
	// RedirectRule, when set, lets the client sign in with any redirect URI the
	// rule accepts while no exact URI is pinned for it and oauth.registration
	// is on (serve_oauth_register.go). Only cog-gemini has one.
	RedirectRule func(uri string) bool
}

// oauthStageClients mirrors oauth_clients.CLIENTS, in order, then adds
// stage-web and cog-gemini, which are kernel-only and have no Python counterpart.
var oauthStageClients = []oauthStageClient{
	{
		Key:             "dsh",
		Path:            "/oauth/clients/dsh",
		Name:            "DeepSeek Harness (stage bridge)",
		RedirectEnv:     "STAGE_OAUTH_DSH_REDIRECT_URI",
		DefaultRedirect: "https://dsh.myrgic.com/oauth/stage-bridge/callback",
	},
	{
		// Cog Duet (claude.ai seat): no default. Not served until the
		// operator sets STAGE_OAUTH_COG_DUET_REDIRECT_URI.
		Key:         "cog-duet",
		Path:        "/oauth/clients/cog-duet",
		Name:        "Cog Duet",
		RedirectEnv: "STAGE_OAUTH_COG_DUET_REDIRECT_URI",
	},
	{
		Key:         "cog-codex",
		Path:        "/oauth/clients/cog-codex",
		Name:        "Cog Codex",
		RedirectEnv: "STAGE_OAUTH_COG_CODEX_REDIRECT_URI",
		// The callback Codex generates for this MCP endpoint with mcp_oauth_callback_port=14673.
		DefaultRedirect: "http://127.0.0.1:14673/callback/yg4stctw29e7",
	},
	{
		// Stage Web (myrgic/stage-web): the web-ui chat a person runs on their own
		// machine against this connector. A loopback callback on its default port.
		Key:             "stage-web",
		Path:            "/oauth/clients/stage-web",
		Name:            "Stage Web",
		RedirectEnv:     "STAGE_OAUTH_STAGE_WEB_REDIRECT_URI",
		DefaultRedirect: "http://127.0.0.1:4300/oauth/callback",
	},
	{
		// Cog Gemini (gemini.google.com custom Connected App): no default.
		// It registers by POST /oauth/register and signs in under the Google
		// callback rule until an exact URI is pinned (serve_oauth_register.go).
		// Its document is served only once a URI is pinned.
		Key:          oauthGeminiClientKey,
		Path:         "/oauth/clients/cog-gemini",
		Name:         "Cog Gemini",
		RedirectEnv:  "STAGE_OAUTH_COG_GEMINI_REDIRECT_URI",
		RedirectRule: oauthGoogleConnectedAppsRedirect,
	},
}

// oauthClientDocument is the served document. Field order is the stage's
// dict order, so the encoded bytes match.
type oauthClientDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// redirectURIs is oauth_clients.redirect_uris:
// (os.environ.get(env) or default or "").strip(), as a 0- or 1-entry list.
// getenv is os.Getenv in production.
func (c oauthStageClient) redirectURIs(getenv func(string) string) []string {
	return c.redirectURIsWith(getenv, nil)
}

// redirectURIsWith is redirectURIs with kernel.yaml's
// oauth.client_redirect_uris between the env var and the built-in default:
// env (set and non-empty) > configured[c.Key] > DefaultRedirect. The env var
// keeps its Python meaning, so a node that still sets it is unchanged.
func (c oauthStageClient) redirectURIsWith(getenv func(string) string, configured map[string]string) []string {
	raw := getenv(c.RedirectEnv)
	if raw == "" {
		if v, ok := configured[c.Key]; ok {
			raw = v
		}
	}
	if raw == "" {
		raw = c.DefaultRedirect
	}
	raw = strings.TrimFunc(raw, pyIsSpace) // str.strip(): also trims 0x1c-0x1f
	if raw == "" {
		return nil
	}
	return []string{raw}
}

// oauthClientOrigin is oauth_clients.origin(): scheme://host of the resource.
// ok is false when the resource has no scheme or host, or carries userinfo
// (Python would keep it in netloc, but validateClientIDURL refuses a
// client_id with userinfo, so such a document could never be used), so no
// document can advertise an id that is not a usable absolute URL.
func oauthClientOrigin(resource string) (string, bool) {
	u, err := url.Parse(resource)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

// oauthClientDocumentFor builds c's document against resource. ok is false
// when the client is not served (no redirect URI, or no usable origin).
func oauthClientDocumentFor(c oauthStageClient, resource string, getenv func(string) string) (oauthClientDocument, bool) {
	return oauthClientDocumentWith(c, resource, getenv, nil)
}

// oauthClientDocumentWith is oauthClientDocumentFor with the configured
// redirect URIs (oauth.client_redirect_uris).
func oauthClientDocumentWith(c oauthStageClient, resource string, getenv func(string) string, configured map[string]string) (oauthClientDocument, bool) {
	origin, ok := oauthClientOrigin(resource)
	if !ok {
		return oauthClientDocument{}, false
	}
	redirects := c.redirectURIsWith(getenv, configured)
	if len(redirects) == 0 {
		return oauthClientDocument{}, false
	}
	return oauthClientDocument{
		ClientID:                origin + c.Path,
		ClientName:              c.Name,
		RedirectURIs:            redirects,
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
	}, true
}

// encodeOAuthClientDocument matches Starlette's JSONResponse
// (json.dumps(ensure_ascii=False, separators=(",", ":"))): compact, no HTML
// escaping (< > & stay literal), no trailing newline, and U+2028/U+2029 as
// literal characters (encoding/json always escapes those two).
func encodeOAuthClientDocument(doc oauthClientDocument) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return unescapeJSONLineSeparators(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// unescapeJSONLineSeparators turns encoding/json's \u2028 and \u2029 escapes
// back into the literal characters. An escape is one only when the backslash
// before "u2028" is itself unescaped (an even run of backslashes precedes
// it), so an input holding the six characters `\u2028` (encoded `\\u2028`)
// is left alone.
func unescapeJSONLineSeparators(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u202`)) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			out = append(out, b[i])
			continue
		}
		if i+5 < len(b) && b[i+1] == 'u' && b[i+2] == '2' && b[i+3] == '0' && b[i+4] == '2' && (b[i+5] == '8' || b[i+5] == '9') {
			if b[i+5] == '8' {
				out = append(out, "\u2028"...)
			} else {
				out = append(out, "\u2029"...)
			}
			i += 5
			continue
		}
		// Any other escape: copy the backslash and the escaped byte as a pair.
		out = append(out, b[i])
		if i+1 < len(b) {
			i++
			out = append(out, b[i])
		}
	}
	return out
}

// handleOAuthClientMetadata serves one client's document (GET and HEAD; the
// method-prefixed mux pattern answers anything else with 405 Allow: GET, HEAD).
// 404 when the client has no redirect URI configured, as the stage does.
func (s *Server) handleOAuthClientMetadata(c oauthStageClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		set := s.oauthSettings()
		doc, ok := oauthClientDocumentWith(c, set.Resource, os.Getenv, set.ClientRedirectURIs)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := encodeOAuthClientDocument(doc)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

// oauthStageClientKnown reports whether key names a stage-hosted client.
func oauthStageClientKnown(key string) bool {
	for _, c := range oauthStageClients {
		if c.Key == key {
			return true
		}
	}
	return false
}

// isOAuthClientDocumentPath reports whether p (as received, never cleaned) is
// exactly one client's document path.
func isOAuthClientDocumentPath(p string) bool {
	for _, c := range oauthStageClients {
		if c.Path == p {
			return true
		}
	}
	return false
}

// oauthLocalClientMetadata resolves a client_id that names one of the
// kernel's OWN client documents (origin of oauth.resource + a client path) in
// process, without the outward https fetch. /authorize used to fetch these
// from https://<issuer>/oauth/clients/..., which went out through the tunnel
// and back into the stage_ui listener, and so to the Python Stage while that
// path was not kernel-owned: a sign-in for cog-duet or cog-codex depended on
// Python even though the kernel builds the very same document. The rules the
// fetch path applies still hold: the client_id must pass validateClientIDURL
// (https, default port, host on oauth.allowed_client_hosts), and the document
// is the one handleOAuthClientMetadata serves (same builder, same redirect
// precedence), validated by the same parseClientMetadata. ok is false for any
// other client_id, which then goes through the guarded fetch as before.
func (s *Server) oauthLocalClientMetadata(clientID string, set oauthSettings) (*oauthClientMetadata, bool, error) {
	origin, ok := oauthClientOrigin(set.Resource)
	if !ok {
		return nil, false, nil
	}
	for _, c := range oauthStageClients {
		if origin+c.Path != clientID {
			continue
		}
		if _, err := validateClientIDURL(clientID, set.AllowedClientHosts); err != nil {
			return nil, true, err
		}
		doc, served := oauthClientDocumentWith(c, set.Resource, os.Getenv, set.ClientRedirectURIs)
		if !served {
			// The public route answers 404 for this client: so does the
			// in-process lookup.
			return nil, true, fmt.Errorf("%w: client %s has no redirect URI configured", ErrOAuthClientMetadata, c.Key)
		}
		body, err := encodeOAuthClientDocument(doc)
		if err != nil {
			return nil, true, fmt.Errorf("%w: %v", ErrOAuthClientMetadata, err)
		}
		m, err := parseClientMetadata(clientID, body)
		return m, true, err
	}
	return nil, false, nil
}

// registerOAuthClientRoutes mounts the documents on the API mux. Caller
// (registerOAuthRoutes) has already checked oauth.enabled. /oauth/* is
// grant-exempt there (isOAuthPublicPath), as a public document must be.
func (s *Server) registerOAuthClientRoutes(mux *http.ServeMux) {
	for _, c := range oauthStageClients {
		s.route(mux, "GET "+c.Path, s.handleOAuthClientMetadata(c))
	}
}
