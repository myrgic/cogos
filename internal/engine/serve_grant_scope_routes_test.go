package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Everything here is in-process and synthetic: grants minted on the test
// server's own registry, share links imported by hash, loopback only. No
// request body here is valid JSON ("{"), so a handler that decodes its body
// first refuses with 400 and nothing is spawned, dispatched or forwarded even
// when the gate lets the grant through.

// newScopeRoutesTestServer is newGrantAuthTestServer with mod3 pointed at a
// loopback port nothing listens on, so a channel-session route that does
// forward fails locally.
func newScopeRoutesTestServer(t *testing.T) *Server {
	t.Helper()
	srv := newGrantAuthTestServer(t)
	srv.cfg.Mod3URL = "http://127.0.0.1:1"
	return srv
}

// newlyScopedRoutes are the mutating routes that took any live grant before
// the gate failed closed, with the scope they now need.
var newlyScopedRoutes = []struct {
	method, path, scope string
}{
	{http.MethodPost, "/v1/claude-code/spawn", ScopeWrite},
	{http.MethodPost, "/v1/agents/x/dispatch", ScopeWrite},
	{http.MethodPost, "/v1/agent/trigger", ScopeWrite},
	{http.MethodPost, "/v1/agents/x/tick", ScopeWrite},
	{http.MethodPost, "/v1/skills/x/exec", ScopeWrite},
	{http.MethodPost, "/v1/bus/send", ScopeWrite},
	{http.MethodPost, "/v1/bus/open", ScopeWrite},
	{http.MethodDelete, "/v1/bus/consumers/x", ScopeWrite},
	{http.MethodPost, "/v1/attention", ScopeWrite},
	{http.MethodPost, "/v1/handoffs/offer", ScopeWrite},
	{http.MethodPost, "/v1/handoffs/x/claim", ScopeWrite},
	{http.MethodPost, "/v1/handoffs/x/complete", ScopeWrite},
	{http.MethodPost, "/v1/channel-sessions/register", ScopeWrite},
	{http.MethodPost, "/v1/channel-sessions/x/deregister", ScopeWrite},
	{http.MethodPost, "/v1/sessions/x/fork", ScopeWrite},
	{http.MethodPost, "/v1/reconcile/x/resume", ScopeWrite},
}

// gateRefusal returns the grant gate's error type when w is one of its
// refusals, or "" when the request got past the gate (whatever the handler
// then answered).
func gateRefusal(w *httptest.ResponseRecorder) string {
	if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
		return ""
	}
	for _, typ := range []string{"insufficient_scope", "inference_only_grant", "share_link_not_grant",
		"oauth_token_not_grant", "missing_grant", "invalid_grant", "member_grant_required"} {
		if strings.Contains(w.Body.String(), `"`+typ+`"`) {
			return typ
		}
	}
	return ""
}

// grantShape is one credential shape the live system presents.
type grantShape struct {
	name  string
	token string
	// write is true when the shape holds ScopeWrite authority (write, or
	// node-root), so it passes the newly scoped routes.
	write bool
	// refusal is the gate's error type when the shape is refused.
	refusal string
}

func liveGrantShapes(t *testing.T, srv *Server) []grantShape {
	t.Helper()
	seat, err := srv.identityGrants.MintOrReuse("seat-fake", []string{ScopeInference}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv.cfg.SeatGrantIDs = []string{seat.GrantID}
	shapes := []grantShape{
		{name: "hook", token: mintScopedTestGrant(t, srv, "hook-fake", "hook"), refusal: "insufficient_scope"},
		{name: "relay:send", token: mintScopedTestGrant(t, srv, "relay-fake", ScopeRelaySend), refusal: "insufficient_scope"},
		{name: "inference seat (listed)", token: seat.Token, refusal: "inference_only_grant"},
		{name: "inference+relay:send", token: mintScopedTestGrant(t, srv, "mixed-fake", ScopeInference, ScopeRelaySend), refusal: "insufficient_scope"},
		{name: "inference+admin", token: mintScopedTestGrant(t, srv, "admin-fake", ScopeInference, ScopeAdmin), refusal: "insufficient_scope"},
		{name: "managed-sessions", token: mintScopedTestGrant(t, srv, "ms-fake", ScopeManagedSessions), refusal: "insufficient_scope"},
		{name: "managed-sessions:class:chat", token: mintScopedTestGrant(t, srv, "msc-fake", ScopeManagedSessionsClassPrefix+"chat"), refusal: "insufficient_scope"},
		{name: "rooms:write", token: mintScopedTestGrant(t, srv, "rooms-fake", ScopeRoomsWrite), refusal: "insufficient_scope"},
		{name: "runs:write", token: mintScopedTestGrant(t, srv, "runs-fake", ScopeRunsWrite), refusal: "insufficient_scope"},
		{name: "ledger:append", token: mintScopedTestGrant(t, srv, "ledger-fake", ScopeLedgerAppend), refusal: "insufficient_scope"},
		{name: "blocks:read", token: mintScopedTestGrant(t, srv, "blocks-fake", ScopeBlocksRead), refusal: "insufficient_scope"},
		{name: "oauth:introspect", token: mintScopedTestGrant(t, srv, "oauth-i-fake", ScopeOAuthIntrospect), refusal: "insufficient_scope"},
		{name: "oauth:consent", token: mintScopedTestGrant(t, srv, "oauth-c-fake", ScopeOAuthConsent), refusal: "insufficient_scope"},
		{name: "stage:keys", token: mintScopedTestGrant(t, srv, "stage-keys-fake", ScopeStageKeys), refusal: "insufficient_scope"},
		{name: "write (stage-studio)", token: mintScopedTestGrant(t, srv, "studio-fake", ScopeWrite), write: true},
		{name: "node-root", token: mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...), write: true},
	}
	// The Stage keys are share links, not grants: refused by name on every
	// gated route, before any scope is looked at (unchanged).
	links := []ShareLinkImport{
		{Kind: ShareLinkKindShare, Surface: "stage/home/p-fake", Actor: "p-fake", Role: "owner", Scope: []string{"stage:home"}},
		{Kind: ShareLinkKindDevice, Surface: "stage/device/d-fake", Actor: "p-fake", Role: "owner", Scope: []string{"stage:device", "stage:packs", "stage:screens"}},
		{Kind: ShareLinkKindConnector, Surface: "stage/guest/g-fake", Actor: "g-fake", Role: "guest", Scope: []string{"stage:connector"}},
	}
	for _, in := range links {
		_, tok, err := srv.shareLinks.Mint(in, "")
		if err != nil {
			t.Fatalf("mint share link %s: %v", in.Surface, err)
		}
		shapes = append(shapes, grantShape{name: "share link " + in.Scope[0], token: tok, refusal: "share_link_not_grant"})
	}
	return shapes
}

// Every live grant shape against every newly scoped route: a shape without
// write authority is refused by the gate (403, and the handler never runs);
// write and node-root get past the gate.
func TestGrantShapes_NewlyScopedRoutes(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	for _, shape := range liveGrantShapes(t, srv) {
		for _, rt := range newlyScopedRoutes {
			w := sendWithGrant(srv, rt.method, rt.path, shape.token, "{")
			got := gateRefusal(w)
			if shape.write {
				if got != "" {
					t.Errorf("%s: %s %s refused by the gate (%s, %d); want it through", shape.name, rt.method, rt.path, got, w.Code)
				}
				continue
			}
			if got != shape.refusal {
				t.Errorf("%s: %s %s = %d %q (body %s); want the gate's 403 %s", shape.name, rt.method, rt.path, w.Code, got, w.Body.String(), shape.refusal)
			}
			if got == "insufficient_scope" && !strings.Contains(w.Body.String(), "'"+rt.scope+"'") {
				t.Errorf("%s: %s %s refusal does not name scope %q: %s", shape.name, rt.method, rt.path, rt.scope, w.Body.String())
			}
		}
	}
}

// The any-live-grant writes stay open to every grant shape that is not
// confined elsewhere (an inference-only grant keeps its model-route
// allowlist; a share link is never a grant).
func TestGrantShapes_AnyLiveGrantRoutesStayOpen(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	for _, shape := range liveGrantShapes(t, srv) {
		for _, rt := range anyLiveGrantWriteRoutes {
			method, path := splitRoutePattern(rt.Pattern)
			w := sendWithGrant(srv, method, concreteRoutePath(path), shape.token, "{")
			got := gateRefusal(w)
			switch shape.refusal {
			case "inference_only_grant", "share_link_not_grant":
				if got != shape.refusal {
					t.Errorf("%s: %s = %d %q; want %s (unchanged)", shape.name, rt.Pattern, w.Code, got, shape.refusal)
				}
			default:
				if got != "" {
					t.Errorf("%s: %s refused by the gate (%s); an any-live-grant route must take it", shape.name, rt.Pattern, got)
				}
			}
		}
	}
}

// The hook grant keeps the session-presence calls the in-repo hook script
// makes (scripts/hooks/cogos_session_awareness.py), end to end with valid
// bodies, and is refused on the execution routes.
func TestHookGrant_SessionPresenceWorks(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := mintScopedTestGrant(t, srv, "hook-fake", "hook")
	reg := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", tok,
		`{"session_id":"hook-sess-fake","workspace":"/tmp/ws-fake","role":"claude-code"}`)
	if reg.Code/100 != 2 {
		t.Fatalf("register: status = %d body=%s; want 2xx", reg.Code, reg.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/hook-sess-fake/heartbeat", tok, `{"status":"active"}`); w.Code/100 != 2 {
		t.Errorf("heartbeat: status = %d body=%s; want 2xx", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/hook-sess-fake/end", tok, `{"reason":"done"}`); w.Code/100 != 2 {
		t.Errorf("end: status = %d body=%s; want 2xx", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/claude-code/spawn", tok, "{"); gateRefusal(w) != "insufficient_scope" {
		t.Errorf("hook grant on spawn: status = %d body=%s; want 403 insufficient_scope", w.Code, w.Body.String())
	}
}

// The relay grant keeps its own routes' gate decision (relay:send) and loses
// the unmapped writes, POST /v1/bus/send among them.
func TestRelayGrant_RelayRouteGateUnchanged(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/v1/relay/slack/post", "/v1/relay/mail/send"} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		if got := requiredScopeForRequest(r); got != ScopeRelaySend {
			t.Errorf("%s: scope %q; want %q", path, got, ScopeRelaySend)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/bus/send", nil)
	if grantHasScope(&IdentityGrant{Scope: []string{ScopeRelaySend}}, requiredScopeForRequest(r)) {
		t.Error("a relay:send grant still reaches POST /v1/bus/send")
	}
}

// The routes registered outside this package (the relay providers and the
// Stage import operator routes, both through RegisterHTTPExtensions) keep
// their scopes.
func TestRequiredScope_ExtensionRoutes(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"POST /v1/relay/slack/post":                              ScopeRelaySend,
		"POST /v1/relay/mail/send":                               ScopeRelaySend,
		"POST " + StageImportRoutePrefix:                         ScopeAdmin,
		"POST " + StageImportRoutePrefix + "/x/publish-room-map": ScopeAdmin,
		"POST " + StageImportRoutePrefix + "/x/rollback":         ScopeAdmin,
		"GET " + StageImportRoutePrefix + "/x":                   ScopeAdmin,
		"POST /v1/oauth/introspect":                              ScopeOAuthIntrospect,
		"POST /v1/oauth/requests/x/approve":                      ScopeOAuthConsent,
		"POST /v1/oauth/grants/x/revoke":                         ScopeAdmin,
		"PATCH /v1/some-route-nobody-registered":                 ScopeWrite,
		"GET /v1/some-route-nobody-registered":                   "",
		"POST /v1/agents":                                        ScopeWrite,
		"POST /v1/sessions/register/extra":                       ScopeWrite,
		"PUT /v1/blocks/" + strings.Repeat("a", 64):              "",
		"PUT /v1/blocks/" + strings.Repeat("a", 64) + "/extra":   ScopeWrite,
		"POST /v1/blocks/verify":                                 ScopeBlocksRead,
		"POST /v1/sessions/x/heartbeat":                          ScopeHook,
		"POST /v1/sessions/register":                             ScopeHook,
		"POST /v1/sessions/x/end":                                ScopeHook,
		"POST /v1/sessions/a%3Ab/heartbeat":                      ScopeWrite,
		"GET /v1/sessions/x":                                     "",
		"DELETE /v1/sessions/x":                                  ScopeWrite,
	}
	for pat, want := range cases {
		m, p := splitRoutePattern(pat)
		r := httptest.NewRequest(m, p, nil)
		if got := requiredScopeForRequest(r); got != want {
			t.Errorf("%s: scope %q; want %q", pat, got, want)
		}
	}
}

// selfAuthenticatingMutatingRoutes are the mutating routes the gate exempts
// because their handlers authenticate the caller themselves (the pairing
// flow, the verification authority, the paired-device consent and approval
// answers). A new exempt mutating route must be added here on purpose.
var selfAuthenticatingMutatingRoutes = map[string]bool{
	"POST /v1/identity/verify":                 true,
	"POST /v1/pairing/requests":                true,
	"POST /v1/pairing/requests/{code}/approve": true,
	"POST /v1/pairing/requests/{code}/deny":    true,
	"POST /oauth/token":                        true,
	"POST /v1/oauth/consent/{id}/answer":       true,
	"POST /v1/approvals/{id}/answer":           true,
	"POST /v1/approvals/autonomy":              true,
}

// TestRequiredScope_EveryMutatingRouteIsMapped walks every route registered
// on the kernel mux (the OAuth and approval switches on, so their routes are
// registered too) and fails when a mutating one is reached by no explicit
// rule: it must be mapped in classifyRequestScope, listed in
// anyLiveGrantWriteRoutes, or exempt as self-authenticating. A route that
// only the fail-closed default covers fails here, so adding one is a
// decision, not an accident.
func TestRequiredScope_EveryMutatingRouteIsMapped(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.WriteRouteGrantAuthDisabled = false
	cfg.OAuth = OAuthConfig{Enabled: true, Issuer: "https://stage.example.test", Resource: testResource, NativeConsent: true}
	cfg.ApprovalNative = true
	srv := NewServer(cfg, makeNucleus("Test", "unit-tester"), NewProcess(cfg, makeNucleus("Test", "unit-tester")))

	if len(srv.httpRoutes) < 150 {
		t.Fatalf("only %d registered routes; route enumeration is broken", len(srv.httpRoutes))
	}
	registered := map[string]bool{}
	mutating := 0
	for _, rt := range srv.httpRoutes {
		methods := []string{rt.Method}
		if rt.Method == "" {
			methods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
		}
		for _, m := range methods {
			if isReadMethod(m) {
				continue
			}
			pattern := m + " " + rt.Path
			registered[pattern] = true
			mutating++
			concrete := concreteRoutePath(rt.Path)
			if strings.HasPrefix(rt.Path, approvalPrefix) {
				// The approval answer route is exempt only for a well-formed
				// hold id (approvalHoldIDRe).
				concrete = strings.Replace(rt.Path, "{id}", "ap-000000", 1)
			}
			r := httptest.NewRequest(m, concrete, nil)
			if isGrantExemptRequest(r) || srv.isOAuthNativeConsentRequest(r) || srv.isApprovalNativeRequest(r) {
				if !selfAuthenticatingMutatingRoutes[pattern] {
					t.Errorf("%s is exempt from the grant gate but not listed as self-authenticating", pattern)
				}
				continue
			}
			scope, mapped := classifyRequestScope(r)
			if !mapped {
				t.Errorf("%s has no explicit scope rule; map it in classifyRequestScope or list it in anyLiveGrantWriteRoutes", pattern)
				continue
			}
			if scope == "" && !isAnyLiveGrantWriteRoute(r) {
				t.Errorf("%s takes any live grant but is not listed in anyLiveGrantWriteRoutes", pattern)
			}
		}
	}
	if mutating < 60 {
		t.Fatalf("only %d mutating routes; enumeration is broken", mutating)
	}
	for _, rt := range anyLiveGrantWriteRoutes {
		if !registered[rt.Pattern] {
			t.Errorf("anyLiveGrantWriteRoutes lists %s, which is not registered", rt.Pattern)
		}
		if rt.Why == "" {
			t.Errorf("anyLiveGrantWriteRoutes entry %s has no reason", rt.Pattern)
		}
	}
	for pattern := range selfAuthenticatingMutatingRoutes {
		if !registered[pattern] {
			t.Errorf("selfAuthenticatingMutatingRoutes lists %s, which is not registered", pattern)
		}
	}
}

// grantsCurrent calls POST /v1/identity/grants/current?surface=... with tok.
func grantsCurrent(srv *Server, tok, surface string) *httptest.ResponseRecorder {
	return sendWithGrant(srv, http.MethodPost, "/v1/identity/grants/current?surface="+surface, tok, "")
}

// An admin grant may not read node-root's raw token (or any other surface's);
// it reads its own. Node-root reads any. Admin still mints for its own
// surface and attenuates, as before.
func TestGrantCurrent_AdminCannotReadOtherSurfaces(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)
	adminTok := mintScopedTestGrant(t, srv, "admin-fake", ScopeInference, ScopeAdmin)
	otherTok := mintScopedTestGrant(t, srv, "other-fake", ScopeWrite)

	for _, target := range []string{nodeRootSurface, "other-fake", "no-such-surface"} {
		w := grantsCurrent(srv, adminTok, target)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "surface_mismatch") {
			t.Errorf("admin reading %s: status = %d body=%s; want 403 surface_mismatch", target, w.Code, w.Body.String())
		}
		for _, secret := range []string{rootTok, otherTok} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatalf("admin reading %s received another surface's raw token", target)
			}
		}
	}

	w := grantsCurrent(srv, adminTok, "admin-fake")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), adminTok) {
		t.Errorf("admin reading its own surface: status = %d; want 200 with its own token", w.Code)
	}
	w = grantsCurrent(srv, rootTok, "other-fake")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), otherTok) {
		t.Errorf("node-root reading other-fake: status = %d; want 200 with that surface's token", w.Code)
	}
	if w := grantsCurrent(srv, rootTok, nodeRootSurface); w.Code != http.StatusOK {
		t.Errorf("node-root reading itself: status = %d; want 200", w.Code)
	}
	// A body-carried surface is held to the same rule.
	b := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants/current", adminTok, `{"surface":"node-root"}`)
	if b.Code != http.StatusForbidden || strings.Contains(b.Body.String(), rootTok) {
		t.Errorf("admin reading node-root via body: status = %d; want 403 and no token", b.Code)
	}

	// Mint and attenuation are unchanged: own surface with a held subset is
	// fine; another surface is refused; a scope it lacks is refused.
	if m := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", adminTok, `{"surface":"admin-fake","scope":["admin"]}`); m.Code != http.StatusOK {
		t.Errorf("admin attenuating its own grant: status = %d body=%s; want 200", m.Code, m.Body.String())
	}
	adminTok2 := mintScopedTestGrant(t, srv, "admin2-fake", ScopeAdmin)
	if m := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", adminTok2, `{"surface":"node-root","scope":["admin"]}`); m.Code != http.StatusForbidden {
		t.Errorf("admin minting for node-root: status = %d; want 403", m.Code)
	}
	if m := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", adminTok2, `{"surface":"admin2-fake","scope":["admin","write"]}`); m.Code != http.StatusForbidden {
		t.Errorf("admin escalating to write: status = %d; want 403", m.Code)
	}
}

// With the gate disabled the zero-paste primitive is unchanged (no grant is
// verified, so there is no presented surface to compare), as for mint.
func TestGrantCurrent_GateDisabledUnchanged(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t) // WriteRouteGrantAuthDisabled = true
	rootTok := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)
	w := grantsCurrent(srv, "", nodeRootSurface)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), rootTok) {
		t.Errorf("gate disabled: status = %d; want 200 (unchanged)", w.Code)
	}
}

// A model list reached by an escaped spelling (GET /v1/m%6Fdels, which the
// mux routes to the list but isModelsListRequest does not match) still shows
// a mixed grant only what chat would serve it.
func TestModelsList_EscapedPathFiltersMixedGrant(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("lmstudio", "local answer")
	local.model = "primary-fake"
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "lmstudio"})
	for _, p := range []Provider{local, newCLIStub("claude-code", "cli"), newCloudStub("claude-oauth", "oauth")} {
		router.RegisterProvider(p)
	}
	srv.SetRouter(router)
	mixedTok := mintScopedTestGrant(t, srv, "mixed-relay", ScopeInference, ScopeRelaySend)

	list := func(path string) []string {
		t.Helper()
		w := sendWithGrant(srv, http.MethodGet, path, mixedTok, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d body=%s", path, w.Code, w.Body.String())
		}
		var body compatModelsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s: decode: %v (body %s)", path, err, w.Body.String())
		}
		var ids []string
		for _, m := range body.Data {
			ids = append(ids, m.ID)
		}
		return ids
	}
	canonical := list("/v1/models")
	escaped := list("/v1/m%6Fdels")
	if strings.Join(escaped, ",") != strings.Join(canonical, ",") {
		t.Errorf("escaped path list %v differs from the canonical %v", escaped, canonical)
	}
	for _, id := range escaped {
		if strings.Contains(id, "claude") {
			t.Errorf("escaped path lists %q to a mixed grant", id)
		}
	}
}

// The pure model list names every ModelsAvailable entry chat would serve,
// and no cloud-hosted one.
func TestPureModelsList_ListsAllowedModelsAvailable(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("lmstudio", "x")
	local.model = "primary-fake"
	local.capabilities.ModelsAvailable = []string{"primary-fake", "secondary-fake", "big-fake:cloud", "other-fake-cloud"}
	router := NewSimpleRouter(RoutingConfig{Default: "lmstudio", DefaultLocal: "lmstudio"})
	router.RegisterProvider(local)
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "pure-fake", ScopeInference)

	w := sendWithGrant(srv, http.MethodGet, "/v1/models", pureTok, "")
	var body compatModelsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[string]bool{}
	for _, m := range body.Data {
		got[m.ID] = true
	}
	for _, want := range []string{"local", "lmstudio", "primary-fake", "secondary-fake"} {
		if !got[want] {
			t.Errorf("pure list missing %q: %v", want, got)
		}
	}
	for _, never := range []string{"big-fake:cloud", "other-fake-cloud"} {
		if got[never] {
			t.Errorf("pure list offers cloud-hosted %q", never)
		}
	}
	for id := range got {
		if id == "local" || id == "lmstudio" {
			continue
		}
		local.lastRequest = nil
		c := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", pureTok,
			`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		if c.Code != http.StatusOK || local.lastRequest == nil {
			t.Errorf("listed %q: chat status = %d body=%s; want 200 from the local provider", id, c.Code, c.Body.String())
		}
	}
}

// A grant without kernel authority is handed down to the model list only:
// the middleware gives no other exempt GET (/health, /v1/card, an escaped
// spelling of the list) a grant in its context.
func TestGrantAuth_MixedGrantNotHandedToOtherExemptGETs(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	mixedTok := mintScopedTestGrant(t, srv, "mixed-relay", ScopeInference, ScopeRelaySend)
	var sawGrant bool
	probe := srv.grantAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawGrant = grantFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	cases := map[string]bool{
		"/v1/models":     true,
		"/health":        false,
		"/v1/card":       false,
		"/v1/agents":     false,
		"/v1/m%6Fdels":   false,
		"/v1%2Fmodels":   false,
		"/v1/models/":    false,
		"/v1/models?x=1": true,
	}
	for path, want := range cases {
		sawGrant = false
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(context.Background())
		req.Header.Set("Authorization", "Bearer "+mixedTok)
		w := httptest.NewRecorder()
		probe.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Errorf("GET %s: status = %d; want the exempt GET to reach the handler", path, w.Code)
			continue
		}
		if sawGrant != want {
			t.Errorf("GET %s: handler saw a grant = %v; want %v", path, sawGrant, want)
		}
	}
}
