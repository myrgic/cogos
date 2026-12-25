// serve_stage_ui_oauth_door.go — the OAuth sign-in door: /mcp served by the
// kernel for a bearer access token its own authorization server issued
// (amendment two-tracks §13 "the OAuth door on /mcp", §6 "OAuth seats", §7
// "the tool set is chosen from the resolved principal").
//
// Where. On a stage_ui listener with native_doors and upstream: none (the
// same condition as the key door, serve_stage_ui_native_doors.go). A listener
// that proxies to the Python Stage never serves it.
//
// The decision, in the Python resource server's order (stage-python
// oauth_gate.McpBearerGate, which this replaces), with its exact bodies and
// challenges:
//
//	no bearer                       401 "unauthorized: bearer token required",
//	                                    WWW-Authenticate: Bearer resource_metadata="<R>"
//	not cgat_                       401 "unauthorized: invalid token", ..., error="invalid_token"
//	unknown, expired, rotated,
//	revoked, or approver device
//	not live                        401 "unauthorized: invalid token", ..., error="invalid_token"
//	audience != oauth.resource      401 "unauthorized: token not issued for this resource", ..., error="invalid_token"
//	scope lacks mcp:connector, or
//	no principal (actor is not
//	chaz, client not registered)    403 "forbidden: insufficient scope",
//	                                    ..., error="insufficient_scope", scope="mcp:connector"
//	no OAuth store                  503 "authorization server unavailable, retry", Retry-After: 2
//	otherwise                       served by the kernel MCP handler
//
// <R> is the RFC 9728 path-suffixed metadata URL built from oauth.resource
// (connectorAuth.metadataURL): with the live resource
// https://stage.myrgic.com/mcp it is
// https://stage.myrgic.com/.well-known/oauth-protected-resource/mcp, byte for
// byte the header Python sent. The kernel checks the token in process (the
// same OAuthStore.Resolve and ApproverDeviceLive that introspection answers
// from), so there is no introspection cache and a revocation is seen on the
// next request, where Python's cache allowed 15 s.
//
// The principal and its tool set. The principal is resolved from the GRANT
// the token belongs to, never from anything the caller sent: its actor
// (act.sub) must be chaz and its client_id must be a registered connector
// client (connector_seats.registered_clients(): the legacy claude.ai
// registration and one per seat). The tool set is then the stage set
// (MCPToolSetStage), with the page of stage_ui.app for the clients it lists
// (MCPToolSetStageApp); a principal that does not resolve gets no tool set at
// all (it is refused before the MCP handler, and scopedLocked would give an
// unknown set zero tools anyway). Attribution follows mcp_connector._attribution:
// the legacy claude.ai client is claude-web; a seat (cog-dot, cog-duet,
// cog-codex, stage-web, stage-android) is recorded as the seat under the principal, owner-attributed with
// the client as a non-authoritative origin tag. The client never grants
// authority.
//
// Sessions. As on the key door, the SDK runs a session's tools with the
// context of its initialize request, so a session is bound to the GRANT that
// opened it (stageSessionTable, keyed by the grant): a later request on that
// session must carry a live token of the same grant (a refreshed access token
// is the same grant), or it is refused. A session id minted on the key door
// is refused here, and the reverse.
package engine

import (
	"net/http"
	"strconv"
	"strings"
)

// Python's connector_seats client ids, byte for byte. The seat paths under
// stage.myrgic.com are the documents the kernel itself serves
// (serve_oauth_clients.go); Python hard-codes the host, and so does this list.
const (
	stageOAuthClaudeAIClient = "https://claude.ai/oauth/mcp-client-metadata.json"
	stageOAuthDotClient      = "https://chatgpt.com/oauth/xpkWNdN9JZkc/client.json"
	stageOAuthDuetClient     = "https://stage.myrgic.com/oauth/clients/cog-duet"
	stageOAuthCodexClient    = "https://stage.myrgic.com/oauth/clients/cog-codex"
	stageOAuthStageWebClient = "https://stage.myrgic.com/oauth/clients/stage-web"
	stageOAuthAndroidClient  = "https://stage.myrgic.com/oauth/clients/stage-android"
)

// stageOAuthSeats is connector_seats.SEATS plus the kernel-only stage-web
// and stage-android seats: client_id -> the seat's actor id.
var stageOAuthSeats = map[string]string{
	stageOAuthDotClient:      "cog-dot",
	stageOAuthDuetClient:     "cog-duet",
	stageOAuthCodexClient:    "cog-codex",
	stageOAuthStageWebClient: "stage-web",
	stageOAuthAndroidClient:  "stage-android",
}

// stageOAuthRegistered reports whether clientID is a registered connector
// client (connector_seats.registered_clients()).
func stageOAuthRegistered(clientID string) bool {
	if clientID == stageOAuthClaudeAIClient {
		return true
	}
	_, ok := stageOAuthSeats[clientID]
	return ok
}

// stageOAuthPrincipal is who an admitted token acts as (oauth_gate.principal_of).
type stageOAuthPrincipal struct {
	Actor    string   // the grant's actor (act.sub): always oauthActor
	ClientID string   // the registered client the grant was issued to (origin tag)
	GrantID  string   // the grant: what an MCP session is bound to
	Gemini   bool     // exact currently configured client, verified at authorization
	Scope    []string // the grant's scopes, as the store holds them
}

// stageOAuthPrincipalOf is principal_of on a resolved grant: the principal, or
// false. Only the grant's own fields are read.
func stageOAuthPrincipalOf(g *OAuthGrant, pairs ...OAuthGeminiConfig) (stageOAuthPrincipal, bool) {
	if g == nil || g.Actor != oauthActor {
		return stageOAuthPrincipal{}, false
	}
	gemini := len(pairs) == 1 && pairs[0].valid() && g.ClientID == pairs[0].ClientID && g.Delegate == oauthGeminiSeat
	if !gemini && !stageOAuthRegistered(g.ClientID) {
		return stageOAuthPrincipal{}, false
	}
	return stageOAuthPrincipal{Actor: g.Actor, ClientID: g.ClientID, GrantID: g.GrantID, Gemini: gemini,
		Scope: append([]string(nil), g.Scope...)}, true
}

// stageOAuthToolSetFor is the one place an OAuth principal becomes a tool set.
func stageOAuthToolSetFor(p stageOAuthPrincipal, ok bool) (MCPToolSet, bool) {
	if !ok || p.Actor != oauthActor || (!p.Gemini && !stageOAuthRegistered(p.ClientID)) {
		return "", false
	}
	return MCPToolSetStage, true
}

// stageOAuthAttribution is mcp_connector._attribution for an OAuth principal.
func stageOAuthAttribution(p stageOAuthPrincipal) StageAttribution {
	if p.ClientID == stageOAuthClaudeAIClient {
		return StageAttribution{Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb,
			Principal: p.Actor, SignIn: stageSignIn(p.GrantID)}
	}
	host := p.ClientID
	if i := strings.Index(host, "//"); i >= 0 {
		host = host[i+2:]
	}
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	if len(host) > 60 {
		host = host[:60]
	}
	cid := p.ClientID
	if len(cid) > 300 {
		cid = cid[:300]
	}
	origin := map[string]any{"kind": "oauth-client", "client_id": cid, "label": host}
	seat := stageOAuthSeats[p.ClientID]
	if p.Gemini {
		// Identify the seat without publishing its user-bound Google identifier.
		seat, cid = oauthGeminiSeat, oauthGeminiSeat
		origin["client_id"] = cid
	}
	if seat != "" {
		origin["actor"] = seat
		origin["principal"] = p.Actor
	}
	return StageAttribution{By: "connector", Source: "connector", Origin: origin, ClientID: p.ClientID,
		Principal: p.Actor, Seat: seat, SignIn: stageSignIn(p.GrantID)}
}

// isOAuthNativeListenerPath is the exact list of OAuth paths a listener serves
// only where it serves the OAuth door natively: the CIMD client documents and
// the paired screen's consent page. Matched on the path as received.
func isOAuthNativeListenerPath(p string) bool {
	return isOAuthClientDocumentPath(p) || isOAuthConsentPublicPath(p)
}

// stageOAuthDoorRefusal is a refused /mcp request: status, Stage message and
// WWW-Authenticate error code ("" for a missing bearer).
type stageOAuthDoorRefusal struct {
	status  int
	message string
	errCode string
	reason  string
}

// stageOAuthDecide runs the decision of the file header for one request.
// store nil is the 503 case (decided=false).
func stageOAuthDecide(r *http.Request, store *OAuthStore, links *ShareLinkStore, resource string, pairs ...OAuthGeminiConfig) (p stageOAuthPrincipal, refusal *stageOAuthDoorRefusal, decided bool) {
	tok, ok := bearerToken(r)
	if !ok {
		return p, &stageOAuthDoorRefusal{http.StatusUnauthorized, "unauthorized: bearer token required", "", "no-bearer"}, true
	}
	if !strings.HasPrefix(tok, OAuthAccessTokenPrefix) {
		return p, &stageOAuthDoorRefusal{http.StatusUnauthorized, "unauthorized: invalid token", "invalid_token", "not-access-token"}, true
	}
	if store == nil {
		return p, nil, false
	}
	info, found := store.Resolve(tok)
	if !found || !info.Grant.ApproverDeviceLive(links) {
		return p, &stageOAuthDoorRefusal{http.StatusUnauthorized, "unauthorized: invalid token", "invalid_token", "inactive"}, true
	}
	if strings.TrimRight(info.Grant.Resource, "/") != strings.TrimRight(strings.TrimSpace(resource), "/") || resource == "" {
		return p, &stageOAuthDoorRefusal{http.StatusUnauthorized, "unauthorized: token not issued for this resource", "invalid_token", "audience"}, true
	}
	p, ok = stageOAuthPrincipalOf(info.Grant, pairs...)
	if !info.Grant.HasScope(OAuthScopeMCPConnector) || !ok {
		return stageOAuthPrincipal{}, &stageOAuthDoorRefusal{http.StatusForbidden, "forbidden: insufficient scope", "insufficient_scope", "scope-or-principal"}, true
	}
	return p, nil, true
}

// writeOAuthDoorRefusal answers a refused /mcp the way oauth_gate._respond did.
func (d *stageNativeDoors) writeOAuthDoorRefusal(w http.ResponseWriter, r *http.Request, rf *stageOAuthDoorRefusal) {
	d.challenge.refused.Add(1)
	www := `Bearer resource_metadata="` + d.challenge.metadataURL(r) + `"`
	if rf.errCode != "" {
		www += `, error="` + rf.errCode + `"`
	}
	if rf.status == http.StatusForbidden {
		www += `, scope="` + OAuthScopeMCPConnector + `"`
	}
	body := stageOAuthRefusalBody(rf.message)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("WWW-Authenticate", www)
	w.WriteHeader(rf.status)
	_, _ = w.Write(body)
}

// serveOAuthDoor answers /mcp (see the file header).
func (d *stageNativeDoors) serveOAuthDoor(w http.ResponseWriter, r *http.Request) {
	d.tally.noteKernel("/mcp")
	var store *OAuthStore
	if d.challenge.oauth != nil {
		store = d.challenge.oauth()
	}
	var gemini OAuthGeminiConfig
	if d.gemini != nil {
		gemini = d.gemini()
	}
	p, rf, decided := stageOAuthDecide(r, store, d.links(), d.challenge.resourceURL(), gemini)
	if !decided {
		body := stageOAuthRefusalBody("authorization server unavailable, retry")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(body)
		return
	}
	if rf != nil {
		d.writeOAuthDoorRefusal(w, r, rf)
		return
	}
	set, ok := stageOAuthToolSetFor(p, true)
	if !ok {
		d.writeOAuthDoorRefusal(w, r, &stageOAuthDoorRefusal{http.StatusForbidden, "forbidden: insufficient scope", "insufficient_scope", "no-tool-set"})
		return
	}
	var m *MCPServer
	if d.mcp != nil {
		m = d.mcp()
	}
	if m == nil {
		d.tally.noteNoUpstream("/mcp")
		writeStageKeyRefusal(w, false)
		return
	}
	if set == MCPToolSetStage {
		set = m.stageSetForClient(p.ClientID)
	}
	// The session binding key: the grant, under a prefix no share-link hash
	// can take (a link's IntegrityHash is 64 hex), so a key-door session can
	// never match an OAuth one or the reverse.
	bindKey := "oauth-grant:" + p.GrantID
	sid := r.Header.Get(stageMCPSessionHeader)
	if sid != "" {
		switch d.sessions.checkLinkID(sid, bindKey, p.GrantID) {
		case stageSessionMismatch, stageSessionStaleLink:
			d.writeOAuthDoorRefusal(w, r, &stageOAuthDoorRefusal{http.StatusUnauthorized, "unauthorized: invalid token", "invalid_token", "session-other-grant"})
			return
		case stageSessionUnknown:
			writeStageUnknownSession(w)
			return
		}
	}
	ctx := WithMCPToolSet(r.Context(), set)
	ctx = withStageAttribution(ctx, stageOAuthAttribution(p))
	ctx = withStageOAuthGrant(ctx, p)
	if sid == "" && r.Method == http.MethodPost {
		w = &stageSessionBinder{ResponseWriter: w, bind: func(newSID string) {
			if evicted := d.sessions.bindLink(newSID, bindKey, p.GrantID); evicted != "" {
				closeStageSession(m, evicted)
			}
			d.watchStageSession(m, newSID)
		}}
	}
	var ev *stageMCPEvents
	if d.events != nil {
		ev = d.events()
	}
	// MCP Events: events/* is answered here, initialize gets
	// capabilities.events, everything else reaches the SDK untouched.
	ev.serve(w, r.WithContext(ctx), p, m.Handler())
	if sid != "" && r.Method == http.MethodDelete {
		d.sessions.drop(sid)
	}
}
