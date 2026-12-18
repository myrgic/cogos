// serve_oauth.go — the kernel as an OAuth 2.1 Authorization Server for the
// stage's MCP connector (Phase 3). This file is the plumbing slice (K2): the
// resolved oauth: settings, the discovery document, and route registration.
// The authorization endpoint and the consent approve/deny routes are K3
// (serve_oauth_authorize.go). /token, introspect and the grant list/revoke
// arrive in K4; until then their routes answer a clear
// 501 not_implemented rather than 404, so the route table, the grant-gate
// classification and the manifest are already the final shape.
//
// The OAuth store (serve_oauth_store.go) is built at boot and survives restart
// via RebuildOAuthStoreFromLedger. It is deliberately separate from
// IdentityGrantRegistry: an OAuth token must never satisfy VerifyAny on the
// :6932 gate.
//
// Public vs internal. The public paths (/.well-known/oauth-authorization-server,
// /oauth/*) authenticate inside their own handlers and are exempt from the
// grant gate (isGrantExemptRequest). The internal paths (/v1/oauth/*) sit
// behind the gate, are scoped (oauth:consent, oauth:introspect, admin) and are
// never mounted on the public stage_ui listener.
//
// The whole surface is opt-in (oauth.enabled in kernel.yaml): a kernel with no
// oauth: block registers none of it.
package engine

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// Route constants shared by the registrar, the gate exemption and (K5) the
// stage_ui listener's public-path predicate.
const (
	oauthWellKnownASPath     = "/.well-known/oauth-authorization-server"
	oauthWellKnownPRPath     = "/.well-known/oauth-protected-resource/mcp"
	oauthAuthorizePath       = "/oauth/authorize"
	oauthAuthorizeStatusPath = "/oauth/authorize/status/"
	oauthTokenPath           = "/oauth/token"
	oauthPublicPrefix        = "/oauth/"
	oauthInternalPrefix      = "/v1/oauth"
)

const (
	// ScopeOAuthConsent authorizes approving or denying a pending OAuth
	// authorization request. Held only by the stage's studio grant: the stage
	// decides "paired device", the kernel records it.
	ScopeOAuthConsent = "oauth:consent"

	// ScopeOAuthIntrospect authorizes POST /v1/oauth/introspect (RFC 7662),
	// the stage resource server's token check.
	ScopeOAuthIntrospect = "oauth:introspect"
)

// OAuthConfig is the resolved `oauth:` block of kernel.yaml. The zero value is
// "off".
type OAuthConfig struct {
	// Enabled turns the whole AS surface on. Default off.
	Enabled bool
	// Issuer is the public base URL of the AS, e.g. https://stage.myrgic.com.
	// No trailing slash. When empty it is derived from stage_ui.public_host
	// (https), else from the kernel's own loopback address.
	Issuer string
	// Resource is the RFC 8707 resource indicator the AS issues tokens for
	// (the stage's /mcp URL). Empty means Issuer + "/mcp".
	Resource string
	// AllowedClientHosts bounds the CIMD fetch (K3). Empty means ["claude.ai"].
	AllowedClientHosts []string
	// RedirectURIs is the exact-match allowlist of redirect URIs (K3). Empty
	// means ["https://claude.ai/api/mcp/auth_callback"].
	RedirectURIs []string
	// StageNotifyURL is where the kernel POSTs a consent request so the stage
	// can raise a pending item (K3). Empty means http://127.0.0.1:7872/local/oauth-consent.
	StageNotifyURL string
	// NativeConsent turns on the kernel-native consent step
	// (serve_oauth_consent_native.go): the consent notice is delivered
	// in-process instead of POSTed to StageNotifyURL, and the paired-device
	// answer routes under /v1/oauth/consent/ exist. Default off; off, behaviour
	// is unchanged and those routes do not exist.
	NativeConsent bool
	// ElicitationConsent lets the owner answer a pending consent request from
	// his own connector session, through an MCP elicitation form the host
	// shows to him (serve_oauth_consent_elicit.go, the review_sign_ins tool).
	// It needs NativeConsent. Default off.
	ElicitationConsent bool
	// ElicitationClients is the exact list of connector client ids whose
	// sessions may show that form. Empty means the claude.ai connector and the
	// ChatGPT connector (oauthElicitationDefaultClients). Agent seats
	// (cog-duet, cog-codex) and stage-web are never admitted, listed or not.
	ElicitationClients []string
	// ClientRedirectURIs carries, per stage-hosted CIMD client key (dsh,
	// cog-duet, cog-codex, stage-web; serve_oauth_clients.go), the redirect URI its
	// document names. It is the kernel.yaml home of the STAGE_OAUTH_*_REDIRECT_URI
	// env vars the Python Stage read (amendment two-tracks §6, A3 "redirect-URI
	// parity"): without it cog-duet, which has no built-in default, answers 404
	// once Python is gone. Precedence per client: the env var when set and
	// non-empty (unchanged behaviour), else this entry, else the built-in
	// default. An unknown key is ignored (logged at load).
	ClientRedirectURIs map[string]string
	// Registration turns on POST /oauth/register, the narrow RFC 7591
	// endpoint that registers only the cog-gemini seat, and the Google
	// callback rule that seat signs in under until a URI is pinned
	// (serve_oauth_register.go). Default off; off, the path answers 404 and
	// the discovery document names no registration_endpoint.
	Registration bool
}

// oauthConfigSection is the `oauth:` block as written in kernel.yaml.
type oauthConfigSection struct {
	Enabled            bool     `yaml:"enabled"`
	Issuer             string   `yaml:"issuer"`
	Resource           string   `yaml:"resource"`
	AllowedClientHosts []string `yaml:"allowed_client_hosts"`
	RedirectURIs       []string `yaml:"redirect_uris"`
	StageNotifyURL     string   `yaml:"stage_notify_url"`
	NativeConsent      bool     `yaml:"native_consent"`
	// ElicitationConsent, ElicitationClients: see OAuthConfig.
	ElicitationConsent bool     `yaml:"elicitation_consent"`
	ElicitationClients []string `yaml:"elicitation_clients"`
	// ClientRedirectURIs: see OAuthConfig.ClientRedirectURIs.
	ClientRedirectURIs map[string]string `yaml:"client_redirect_uris"`
	// Registration: see OAuthConfig.Registration.
	Registration bool `yaml:"registration"`
}

// applyOAuthSection overlays a kernel.yaml oauth block onto cfg.
func applyOAuthSection(cfg *Config, s *oauthConfigSection) {
	if s == nil {
		return
	}
	cfg.OAuth.Enabled = s.Enabled
	if s.Issuer != "" {
		cfg.OAuth.Issuer = s.Issuer
	}
	if s.Resource != "" {
		cfg.OAuth.Resource = s.Resource
	}
	if len(s.AllowedClientHosts) > 0 {
		cfg.OAuth.AllowedClientHosts = s.AllowedClientHosts
	}
	if len(s.RedirectURIs) > 0 {
		cfg.OAuth.RedirectURIs = s.RedirectURIs
	}
	if s.StageNotifyURL != "" {
		cfg.OAuth.StageNotifyURL = s.StageNotifyURL
	}
	cfg.OAuth.NativeConsent = s.NativeConsent
	cfg.OAuth.ElicitationConsent = s.ElicitationConsent
	cfg.OAuth.Registration = s.Registration
	if len(s.ElicitationClients) > 0 {
		cfg.OAuth.ElicitationClients = append([]string(nil), s.ElicitationClients...)
	}
	if len(s.ClientRedirectURIs) > 0 {
		m := make(map[string]string, len(s.ClientRedirectURIs))
		for k, v := range s.ClientRedirectURIs {
			if !oauthStageClientKnown(k) {
				slog.Warn("oauth: client_redirect_uris names an unknown client; ignored", "client", k)
				continue
			}
			m[k] = v
		}
		cfg.OAuth.ClientRedirectURIs = m
	}
}

// oauthSettings is OAuthConfig with every default filled in.
type oauthSettings struct {
	Issuer             string
	Resource           string
	AllowedClientHosts []string
	RedirectURIs       []string
	StageNotifyURL     string
	NativeConsent      bool
	ClientRedirectURIs map[string]string
	Registration       bool
}

// oauthSettings resolves the effective settings from the config.
func (s *Server) oauthSettings() oauthSettings {
	var c OAuthConfig
	if s.cfg != nil {
		c = s.cfg.OAuth
	}
	out := oauthSettings{
		Issuer:             strings.TrimRight(strings.TrimSpace(c.Issuer), "/"),
		Resource:           strings.TrimRight(strings.TrimSpace(c.Resource), "/"),
		AllowedClientHosts: c.AllowedClientHosts,
		RedirectURIs:       c.RedirectURIs,
		StageNotifyURL:     c.StageNotifyURL,
		NativeConsent:      c.NativeConsent,
		ClientRedirectURIs: c.ClientRedirectURIs,
		Registration:       c.Registration,
	}
	if out.Issuer == "" {
		switch {
		case s.cfg != nil && s.cfg.StageUI.PublicHost != "":
			out.Issuer = "https://" + s.cfg.StageUI.PublicHost
		case s.cfg != nil:
			host := s.cfg.BindAddr
			if host == "" {
				host = "127.0.0.1"
			}
			out.Issuer = "http://" + host + ":" + strconv.Itoa(s.cfg.Port)
		}
	}
	if out.Resource == "" {
		out.Resource = out.Issuer + "/mcp"
	}
	if len(out.AllowedClientHosts) == 0 {
		out.AllowedClientHosts = []string{"claude.ai", "chatgpt.com"}
	}
	if len(out.RedirectURIs) == 0 {
		out.RedirectURIs = []string{
			"https://claude.ai/api/mcp/auth_callback",
			"https://chatgpt.com/connector/oauth/xpkWNdN9JZkc",
		}
	}
	if out.StageNotifyURL == "" {
		out.StageNotifyURL = "http://127.0.0.1:7872/local/oauth-consent"
	}
	return out
}

// oauthASMetadata builds the RFC 8414 authorization-server metadata document.
// It is computed from config only; no request state is involved.
func (s *Server) oauthASMetadata() map[string]any {
	st := s.oauthSettings()
	m := map[string]any{
		"issuer":                   st.Issuer,
		"authorization_endpoint":   st.Issuer + oauthAuthorizePath,
		"token_endpoint":           st.Issuer + oauthTokenPath,
		"response_types_supported": []string{"code"},
		"grant_types_supported":    []string{"authorization_code", "refresh_token"},
		// S256 only: "plain" is not advertised and is refused at /authorize.
		"code_challenge_methods_supported": []string{"S256"},
		// Public clients only; the client authenticates by PKCE, not a secret.
		"token_endpoint_auth_methods_supported": []string{"none"},
		// draft-ietf-oauth-client-id-metadata-document: client_id is an https
		// URL whose document the AS fetches (SSRF-guarded, K3).
		"client_id_metadata_document_supported": true,
		"scopes_supported":                      []string{OAuthScopeMCPConnector},
	}
	if st.Registration {
		// The narrow cog-gemini registration (serve_oauth_register.go).
		m["registration_endpoint"] = st.Issuer + oauthRegisterPath
	}
	return m
}

// registerOAuthRoutes registers the OAuth AS routes on mux. No-op unless
// oauth.enabled. The metadata route is live; the rest are 501 placeholders
// until K3 (/authorize, approve/deny) and K4 (/token, introspect, grants).
func (s *Server) registerOAuthRoutes(mux *http.ServeMux) {
	if s.cfg == nil || !s.cfg.OAuth.Enabled {
		return
	}
	s.route(mux, "GET "+oauthWellKnownASPath, s.handleOAuthASMetadata)
	s.route(mux, "GET "+oauthWellKnownPRPath, s.handleOAuthPRMetadata)

	// Public, self-authenticating (K3/K4).
	s.route(mux, "GET "+oauthAuthorizePath, s.handleOAuthAuthorize)                    // K3
	s.route(mux, "GET "+oauthAuthorizeStatusPath+"{id}", s.handleOAuthAuthorizeStatus) // K3
	s.route(mux, "POST "+oauthTokenPath, s.handleOAuthToken)                           // K4
	s.route(mux, "POST "+oauthRegisterPath, s.handleOAuthRegister)                     // 404 unless oauth.registration

	// CIMD client-metadata documents, candidate only: API mux, not the public
	// listener (serve_oauth_clients.go).
	s.registerOAuthClientRoutes(mux)

	// Internal, grant-gated, never on the public listener (K3/K4).
	s.route(mux, "POST "+oauthInternalPrefix+"/requests/{id}/approve", s.handleOAuthRequestApprove) // K3
	s.route(mux, "POST "+oauthInternalPrefix+"/requests/{id}/deny", s.handleOAuthRequestDeny)       // K3
	s.route(mux, "POST "+oauthInternalPrefix+"/introspect", s.handleOAuthIntrospect)                // K4
	s.route(mux, "GET "+oauthInternalPrefix+"/grants", s.handleOAuthGrantList)                      // K4
	s.route(mux, "POST "+oauthInternalPrefix+"/grants/{id}/revoke", s.handleOAuthGrantRevoke)       // K4

	// Kernel-native consent answer surface: only when oauth.native_consent is
	// true. Off, these paths are not registered at all (404).
	s.registerOAuthNativeConsentRoutes(mux)
}

// handleOAuthASMetadata serves GET /.well-known/oauth-authorization-server.
// Not cacheable (the issuer is config and a stale doc would mislead a client),
// and readable cross-origin so browser tools (MCP Inspector) can discover.
func (s *Server) handleOAuthASMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(s.oauthASMetadata())
}

// oauthPRMetadata builds the RFC 9728 protected-resource metadata document for
// the stage's /mcp resource. Config only, no request state. "resource" is the
// same RFC 8707 value the AS issues tokens for (oauthSettings().Resource, which
// defaults to Issuer + "/mcp"), so the resource a client discovers here is the
// audience the token endpoint binds.
func (s *Server) oauthPRMetadata() map[string]any {
	st := s.oauthSettings()
	return map[string]any{
		"resource":                 st.Resource,
		"authorization_servers":    []string{st.Issuer},
		"bearer_methods_supported": []string{"header"},
	}
}

// handleOAuthPRMetadata serves GET /.well-known/oauth-protected-resource/mcp,
// the target of the /mcp 401 challenge's resource_metadata pointer. Same
// caching and CORS posture as the AS metadata route.
func (s *Server) handleOAuthPRMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(s.oauthPRMetadata())
}

// handleOAuthNotImplemented is the placeholder for routes a later slice fills.
func (s *Server) handleOAuthNotImplemented(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONError(w, http.StatusNotImplemented, "not_implemented",
		"this OAuth endpoint is registered but not implemented yet")
}

// isOAuthPublicPath reports whether path is one of the public AS paths that
// authenticate inside their own handlers: the discovery document and /oauth/*.
// /v1/oauth/* is NOT public.
func isOAuthPublicPath(path string) bool {
	return path == oauthWellKnownASPath || path == oauthWellKnownPRPath || strings.HasPrefix(path, oauthPublicPrefix)
}

// isOAuthInternalPath reports whether path is under /v1/oauth.
func isOAuthInternalPath(path string) bool {
	return path == oauthInternalPrefix || strings.HasPrefix(path, oauthInternalPrefix+"/")
}

// oauthRequiredScope maps an internal OAuth route onto its scope.
func oauthRequiredScope(path string) string {
	switch {
	case strings.HasPrefix(path, oauthInternalPrefix+"/requests/"):
		return ScopeOAuthConsent
	case path == oauthInternalPrefix+"/introspect":
		return ScopeOAuthIntrospect
	default:
		return ScopeAdmin
	}
}
