// serve_stage_ui_oauth_door_test.go — the OAuth sign-in door end to end, with
// the Python Stage gone (amendment two-tracks §5.10 B9, §6, §13).
//
// Every test runs a real kernel (NewServer) with the live oauth: values
// (issuer https://stage.myrgic.com, resource https://stage.myrgic.com/mcp),
// oauth.native_consent on, no stage_notify_url reachable, and a real
// stage_ui_listeners entry with upstream: none and native_doors, reached the
// way the tunnel reaches it (public Host, Cf-Connecting-Ip). A fresh sign-in
// runs the whole way: /oauth/authorize, the paired screen's consent page,
// the browser's status poll, /oauth/token with PKCE, then MCP initialize and
// tools/list on /mcp with the issued bearer token. The kernel-wide upstream
// counter (stage_upstream.kernel.total) must not move.
package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

const (
	doorHost        = "stage.myrgic.com"
	doorIssuer      = "https://stage.myrgic.com"
	doorResource    = "https://stage.myrgic.com/mcp"
	doorChatGPTCB   = "https://chatgpt.com/connector/oauth/xpkWNdN9JZkc"
	doorClaudeCB    = "https://claude.ai/api/mcp/auth_callback"
	doorDeviceCook  = "door-test-paired-screen-cookie"
	doorChallenge   = `Bearer resource_metadata="https://stage.myrgic.com/.well-known/oauth-protected-resource/mcp"`
	doorVerifierAlt = "Zx9-fakeVerifierForTheSecondClient_0123456789abcdef"
)

type oauthDoorEnv struct {
	t     *testing.T
	s     *Server
	addr  string
	skew  *atomic.Int64 // added to the OAuth store's clock
	hosts map[string]*fakeCIMDHost
}

// oauthDoorConfig is the config of a kernel on root whose one Stage listener,
// "stage-next", has no upstream and serves both doors natively.
func oauthDoorConfig(t *testing.T, root string) *Config {
	t.Helper()
	cfg := makeConfig(t, root)
	cfg.OAuth = OAuthConfig{
		Enabled:            true,
		Issuer:             doorIssuer,
		Resource:           doorResource,
		AllowedClientHosts: []string{"claude.ai", doorHost, "chatgpt.com"},
		RedirectURIs:       []string{doorClaudeCB, doorChatGPTCB},
		// Python is down: anything sent here would fail the flow, and the
		// shared oauth_notify count would move.
		StageNotifyURL:     "http://127.0.0.1:1/local/oauth-consent",
		NativeConsent:      true,
		ClientRedirectURIs: map[string]string{"cog-duet": doorClaudeCB},
	}
	cfg.StageUIListeners = []StageUIListenerConfig{{
		Name: "stage-next", UpstreamSet: true,
		StageUI: StageUIConfig{
			Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: doorHost,
			OwnedPrefixes: []string{"/mcp", "/mcp-connector"}, ConnectorAuth: StageUIConnectorAuthEnforce,
			NativeDoors: true, ConnectorActor: DefaultStageConnectorActor,
		},
	}}
	return cfg
}

// newOAuthDoorEnv builds the kernel. tune edits the config before NewServer.
func newOAuthDoorEnv(t *testing.T, tune func(*Config)) *oauthDoorEnv {
	t.Helper()
	cfg := oauthDoorConfig(t, makeWorkspace(t))
	if tune != nil {
		tune(cfg)
	}
	s := NewServer(cfg, makeNucleus("Test", "door-tester"), NewProcess(cfg, makeNucleus("Test", "door-tester")))
	env := &oauthDoorEnv{t: t, s: s, skew: &atomic.Int64{}, hosts: map[string]*fakeCIMDHost{}}
	s.oauth.now = func() time.Time { return time.Now().UTC().Add(time.Duration(env.skew.Load())) }
	// The paired screen, mirrored into the share-link store as Python's
	// keys_sync (and the importer) do: a device link whose hash is the
	// sha256 of its stage_dev cookie.
	door, err := s.shareLinks.Import(ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/door1",
		Actor: oauthActor, Role: "owner", Scope: []string{"stage:device"}, IntegrityHash: sha256Hex(doorDeviceCook)}, "")
	if err != nil {
		t.Fatal(err)
	}
	// It is one of the owner's own screens: a configured root (approval_device_trust.go).
	s.cfg.ApprovalRootDevices = append(s.cfg.ApprovalRootDevices, door.LinkID)
	st := s.asState()
	st.pollWait = testPollWaitFast
	// No test notify hook: the real notifyStage would dial StageNotifyURL,
	// so a notice sent at all fails the flow.
	st.notify = nil
	// claude.ai and chatgpt.com publish their own CIMD documents.
	env.hosts["claude.ai"] = newFakeCIMDHostNamed(t, "claude.ai", stageOAuthClaudeAIClient, doorClaudeCB)
	env.hosts["chatgpt.com"] = newFakeCIMDHostNamed(t, "chatgpt.com", stageOAuthDotClient, doorChatGPTCB)
	env.wireHosts(st.cimd)
	env.addr = startListenerNamed(t, s, "stage-next")
	t.Cleanup(s.stopStageUIListeners)
	return env
}

// wireHosts points the CIMD fetcher at the fake hosts: each host name resolves
// to its own public address, and the dial goes to that host's test server.
func (e *oauthDoorEnv) wireHosts(fe *oauthClientMetadataFetcher) {
	ips := map[string]string{"claude.ai": "93.184.216.34", "chatgpt.com": "93.184.216.35", oauthGeminiMetadataHost: "93.184.216.36"}
	byIP := map[string]*fakeCIMDHost{}
	pool := x509.NewCertPool()
	for h, f := range e.hosts {
		byIP[ips[h]] = f
		pool.AddCert(f.srv.Certificate())
	}
	fe.lookup = func(ctx context.Context, host string) ([]net.IP, error) {
		if ip, ok := ips[host]; ok {
			return []net.IP{net.ParseIP(ip)}, nil
		}
		return nil, fmt.Errorf("no such host %s", host)
	}
	fe.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		f := byIP[host]
		if f == nil {
			return nil, fmt.Errorf("unexpected dial %s", addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, f.srv.Listener.Addr().String())
	}
	fe.tlsConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// doorRT sends every request the way the tunnel does, plus a bearer when set.
type doorRT struct {
	bearer string
	base   http.RoundTripper
}

func (p doorRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = doorHost
	r.Header.Set("Cf-Connecting-Ip", "203.0.113.30")
	if p.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+p.bearer)
	}
	return p.base.RoundTrip(r)
}

func (e *oauthDoorEnv) client(bearer string) *http.Client {
	return &http.Client{
		Transport:     doorRT{bearer: bearer, base: &http.Transport{DisableKeepAlives: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (e *oauthDoorEnv) do(method, p string, hdr map[string]string, body string) (int, string, http.Header) {
	e.t.Helper()
	req, err := http.NewRequest(method, "http://"+e.addr+p, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.client("").Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, p, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *oauthDoorEnv) kernelTotal() int64 {
	k := e.s.stageUpstreamKernel()
	if k == nil {
		e.t.Fatal("no kernel-wide upstream reading (stage_ui_listeners not configured?)")
	}
	return k.Total
}

// signIn runs a fresh authorization-code + PKCE sign-in for clientID through
// the listener and returns the token response.
func (e *oauthDoorEnv) signIn(clientID, redirectURI, verifier string) oauthTokenBody {
	e.t.Helper()
	return e.signInWithState(clientID, redirectURI, verifier, "st-"+verifier[:6], OAuthScopeMCPConnector)
}

func (e *oauthDoorEnv) signInWithState(clientID, redirectURI, verifier, state, scope string) oauthTokenBody {
	e.t.Helper()
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"code_challenge": {OAuthPKCEChallengeS256(verifier)}, "code_challenge_method": {"S256"},
		"resource": {doorResource}, "state": {state},
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	code, body, _ := e.do("GET", oauthAuthorizePath+"?"+q.Encode(), map[string]string{"Accept": "application/json"}, "")
	if code != 200 {
		e.t.Fatalf("authorize %s = %d %s", clientID, code, body)
	}
	var az authzResult
	if err := json.Unmarshal([]byte(body), &az); err != nil {
		e.t.Fatal(err)
	}

	// The paired screen lists the request on the kernel's own consent page.
	cookie := map[string]string{"Cookie": oauthDeviceCookie + "=" + doorDeviceCook}
	code, page, _ := e.do("GET", oauthConsentPublicPath, cookie, "")
	if code != 200 || !strings.Contains(page, "Sign-in requests") {
		e.t.Fatalf("consent page = %d %.200s", code, page)
	}
	code, body, _ = e.do("GET", oauthConsentPublicPath, map[string]string{"Cookie": cookie["Cookie"], "Accept": "application/json"}, "")
	var list struct {
		Requests []oauthConsentCard `json:"requests"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil {
		e.t.Fatalf("consent list = %d %s", code, body)
	}
	var card *oauthConsentCard
	for i := range list.Requests {
		if list.Requests[i].RequestID == az.RequestID {
			card = &list.Requests[i]
		}
	}
	if card == nil || card.UserCode != az.UserCode {
		e.t.Fatalf("request %s not on the consent page: %s", az.RequestID, body)
	}
	ans, _ := json.Marshal(map[string]string{"user_code": card.UserCode, "decision": "approve"})
	code, body, _ = e.do("POST", oauthConsentPublicPrefix+az.RequestID+oauthConsentAnswerSuffix, map[string]string{
		"Cookie": cookie["Cookie"], "Content-Type": "application/json", "Origin": doorIssuer, "Sec-Fetch-Site": "same-origin",
	}, string(ans))
	if code != 200 || !strings.Contains(body, `"approved"`) {
		e.t.Fatalf("consent answer = %d %s", code, body)
	}

	// The browser's poll collects the redirect.
	code, body, _ = e.do("GET", az.StatusPath, map[string]string{oauthPollSecretHeader: az.PollSecret}, "")
	var stat struct {
		Status, Redirect string
	}
	if code != 200 || json.Unmarshal([]byte(body), &stat) != nil || stat.Status != "approved" {
		e.t.Fatalf("status = %d %s", code, body)
	}
	ru, err := url.Parse(stat.Redirect)
	if err != nil || !strings.HasPrefix(stat.Redirect, redirectURI+"?") || ru.Query().Get("state") != q.Get("state") {
		e.t.Fatalf("redirect %q", stat.Redirect)
	}

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {ru.Query().Get("code")}, "code_verifier": {verifier},
		"client_id": {clientID}, "redirect_uri": {redirectURI}, "resource": {doorResource},
	}
	code, body, _ = e.do("POST", oauthTokenPath, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, form.Encode())
	var tok oauthTokenBody
	if code != 200 || json.Unmarshal([]byte(body), &tok) != nil || !strings.HasPrefix(tok.AccessToken, OAuthAccessTokenPrefix) {
		e.t.Fatalf("token = %d %s", code, body)
	}
	return tok
}

// connect opens an MCP session on /mcp with the bearer and lists its tools.
func (e *oauthDoorEnv) connect(bearer string) (*mcp.ClientSession, []*mcp.Tool) {
	e.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "oauth-door-test", Version: "1"}, nil)
	sess, err := c.Connect(e.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + e.addr + "/mcp", HTTPClient: e.client(bearer),
	}, nil)
	if err != nil {
		e.t.Fatalf("initialize on /mcp: %v", err)
	}
	e.t.Cleanup(func() { _ = sess.Close() })
	res, err := sess.ListTools(e.t.Context(), nil)
	if err != nil {
		e.t.Fatalf("tools/list on /mcp: %v", err)
	}
	return sess, res.Tools
}

// The core proof: three fresh sign-ins (claude.ai's own client, the cog-duet
// seat whose document the kernel itself serves, and ChatGPT's Cog Dot), each
// approved on the kernel's consent page, each token opening /mcp with the
// stage tool set. Python is unreachable and nothing dials it.
func TestOAuthDoor_FreshSignInNoUpstream(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	before := e.kernelTotal()
	notifyBefore := e.s.stageUpstreamCounter().snapshot().Requests[stageUpstreamOAuthNotify]

	for _, tc := range []struct {
		name, clientID, redirect, verifier string
		fetched                            string // the fake host the document is fetched from ("" = in process)
	}{
		{"claude.ai", stageOAuthClaudeAIClient, doorClaudeCB, testVerifier, "claude.ai"},
		{"cog-duet (claude.ai seat, kernel-hosted document)", stageOAuthDuetClient, doorClaudeCB, doorVerifierAlt, ""},
		{"chatgpt.com (Cog Dot)", stageOAuthDotClient, doorChatGPTCB, "chatgptVerifier-0123456789-abcdefghijklmnopqrstu", "chatgpt.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.t = t
			hits := map[string]int{}
			for h, f := range e.hosts {
				hits[h] = f.hitCount()
			}
			tok := e.signIn(tc.clientID, tc.redirect, tc.verifier)
			for h, f := range e.hosts {
				want := hits[h]
				if h == tc.fetched {
					want++
				}
				if f.hitCount() != want {
					t.Errorf("%s document fetched %d times, want %d", h, f.hitCount()-hits[h], want-hits[h])
				}
			}
			_, tools := e.connect(tok.AccessToken)
			if !hasTool(tools, "post_message") || len(tools) != len(stageToolNames) {
				t.Errorf("tools/list = %d tools, want the stage set (%v)", len(tools), stageToolNames)
			}
			for _, tl := range tools {
				if strings.HasPrefix(tl.Name, "cog_") {
					t.Errorf("operator tool %s on the OAuth door", tl.Name)
				}
			}
		})
	}
	e.t = t
	if d := e.kernelTotal() - before; d != 0 {
		t.Errorf("stage_upstream.kernel.total moved by %d, want 0", d)
	}
	if n := e.s.stageUpstreamCounter().snapshot().Requests[stageUpstreamOAuthNotify] - notifyBefore; n != 0 {
		t.Errorf("oauth_notify moved by %d, want 0 (native consent sends no notice)", n)
	}
}

// The phone app signs in with its private-scheme callback once the node lists
// that callback, posts as its own seat acting for the owner, and is refused at
// /authorize while the node does not list it.
func TestOAuthDoor_StageAndroidSignIn(t *testing.T) {
	t.Setenv("STAGE_OAUTH_STAGE_ANDROID_REDIRECT_URI", "")
	const callback = "com.myrgic.stage:/oauth/callback"
	e := newOAuthDoorEnv(t, func(c *Config) {
		c.OAuth.RedirectURIs = append(c.OAuth.RedirectURIs, callback)
	})
	tok := e.signIn(stageOAuthAndroidClient, callback, testVerifier)
	if _, tools := e.connect(tok.AccessToken); !hasTool(tools, "post_message") || len(tools) != len(stageToolNames) {
		t.Errorf("tools/list = %d tools, want the stage set (%v)", len(tools), stageToolNames)
	}
	a := stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthAndroidClient})
	if a.Legacy || a.By != "connector" || a.Origin["actor"] != "stage-android" || a.Origin["principal"] != oauthActor {
		t.Errorf("stage-android attribution = %+v", a)
	}

	unlisted := newOAuthDoorEnv(t, nil)
	q := url.Values{
		"response_type": {"code"}, "client_id": {stageOAuthAndroidClient}, "redirect_uri": {callback},
		"code_challenge": {OAuthPKCEChallengeS256(testVerifier)}, "code_challenge_method": {"S256"},
		"resource": {doorResource}, "state": {"st"}, "scope": {OAuthScopeMCPConnector},
	}
	code, body, _ := unlisted.do("GET", oauthAuthorizePath+"?"+q.Encode(), map[string]string{"Accept": "application/json"}, "")
	if code != 400 || !strings.Contains(body, "redirect_uri is not registered") {
		t.Errorf("callback not on the node's list: %d %s, want 400", code, body)
	}
}

// Python's 401 and 403 answers, byte for byte: body, status and
// WWW-Authenticate, for every way a token can fail.
func TestOAuthDoor_RefusalsMatchPython(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	good := e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier)

	mint := func(in OAuthGrantInput) string {
		t.Helper()
		in.Actor, in.Delegate = oauthActor, oauthDelegate
		in.Consent = OAuthConsent{RequestID: "req-door", ApprovedVia: OAuthApprovedViaPairedDevice, ApproverDevice: sha256Hex(doorDeviceCook)}
		if in.Scope == nil {
			in.Scope = []string{OAuthScopeMCPConnector}
		}
		g, err := e.s.oauth.CreateGrant(in)
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.s.oauth.IssueTokens(g.GrantID)
		if err != nil {
			t.Fatal(err)
		}
		return p.AccessToken
	}
	wrongAud := mint(OAuthGrantInput{ClientID: stageOAuthDotClient, Resource: "https://stage-next.myrgic.com/mcp"})
	unregistered := mint(OAuthGrantInput{ClientID: "https://claude.ai/oauth/some-other-client", Resource: doorResource})
	otherScope := mint(OAuthGrantInput{ClientID: stageOAuthDotClient, Resource: doorResource, Scope: []string{"other:scope"}})
	revoked := mint(OAuthGrantInput{ClientID: stageOAuthDotClient, Resource: doorResource})
	if info, ok := e.s.oauth.Resolve(revoked); !ok {
		t.Fatal("fresh token does not resolve")
	} else if _, err := e.s.oauth.Revoke(info.Grant.GrantID, "test", "door test"); err != nil {
		t.Fatal(err)
	}

	bad := func(msg string) string { return string(stageOAuthRefusalBody(msg)) }
	inv := doorChallenge + `, error="invalid_token"`
	for _, tc := range []struct {
		name, auth string
		code       int
		body, www  string
	}{
		{"no token", "", 401, bad("unauthorized: bearer token required"), doorChallenge},
		{"not a bearer", "Basic dXNlcjpwdw==", 401, bad("unauthorized: bearer token required"), doorChallenge},
		{"not an access token", "Bearer cgrt_refreshtokenhere", 401, bad("unauthorized: invalid token"), inv},
		{"unknown access token", "Bearer cgat_Zq9XvK2mLw7RtB4nYc8HdP3sFg6JaE1uVo5TiN0xQzW", 401, bad("unauthorized: invalid token"), inv},
		{"revoked", "Bearer " + revoked, 401, bad("unauthorized: invalid token"), inv},
		{"wrong audience", "Bearer " + wrongAud, 401, bad("unauthorized: token not issued for this resource"), inv},
		{"unregistered client", "Bearer " + unregistered, 403, bad("forbidden: insufficient scope"), doorChallenge + `, error="insufficient_scope", scope="mcp:connector"`},
		{"no mcp:connector scope", "Bearer " + otherScope, 403, bad("forbidden: insufficient scope"), doorChallenge + `, error="insufficient_scope", scope="mcp:connector"`},
	} {
		hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
		if tc.auth != "" {
			hdr["Authorization"] = tc.auth
		}
		code, body, h := e.do("POST", "/mcp", hdr, initBody)
		if code != tc.code || body != tc.body || h.Get("WWW-Authenticate") != tc.www || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q WWW-Authenticate %q, want %d %q %q", tc.name, code, body, h.Get("WWW-Authenticate"), tc.code, tc.body, tc.www)
		}
	}

	// The good token is served; then the clock passes its expiry, and it is
	// refused like any dead token.
	e.connect(good.AccessToken)
	e.skew.Store(int64(DefaultOAuthAccessTTL + time.Minute))
	code, body, h := e.do("POST", "/mcp", map[string]string{"Authorization": "Bearer " + good.AccessToken,
		"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, initBody)
	if code != 401 || body != bad("unauthorized: invalid token") || h.Get("WWW-Authenticate") != inv {
		t.Errorf("expired: %d %q %q", code, body, h.Get("WWW-Authenticate"))
	}
}

// A session is bound to the grant that opened it: another grant's live token
// cannot drive it, and a key-door session id is not an OAuth one.
func TestOAuthDoor_SessionBoundToGrant(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	a := e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier)
	b := e.signIn(stageOAuthDuetClient, doorClaudeCB, doorVerifierAlt)
	sess, _ := e.connect(a.AccessToken)
	code, _, _ := e.do("POST", "/mcp", map[string]string{"Authorization": "Bearer " + b.AccessToken, stageMCPSessionHeader: sess.ID(),
		"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if code != 401 {
		t.Errorf("grant B's token on grant A's session = %d, want 401", code)
	}
	code, _, _ = e.do("POST", "/mcp", map[string]string{"Authorization": "Bearer " + a.AccessToken, stageMCPSessionHeader: "not-a-session",
		"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if code != 404 {
		t.Errorf("unknown session id = %d, want 404", code)
	}
}

// The principal, not the caller, picks the attribution: the legacy claude.ai
// client is claude-web; a seat is recorded as itself under chaz.
func TestOAuthDoor_AttributionFromPrincipal(t *testing.T) {
	if a := stageOAuthAttribution(stageOAuthPrincipal{Actor: "chaz", ClientID: stageOAuthClaudeAIClient}); !a.Legacy || a.By != stageClaudeWeb {
		t.Errorf("claude.ai attribution = %+v, want legacy claude-web", a)
	}
	a := stageOAuthAttribution(stageOAuthPrincipal{Actor: "chaz", ClientID: stageOAuthDotClient})
	if a.Legacy || a.By != "connector" || a.Origin["actor"] != "cog-dot" || a.Origin["principal"] != "chaz" ||
		a.Origin["label"] != "chatgpt.com" || a.ClientID != stageOAuthDotClient {
		t.Errorf("cog-dot attribution = %+v", a)
	}
	if _, ok := stageOAuthPrincipalOf(&OAuthGrant{Actor: "vroku", ClientID: stageOAuthDotClient}); ok {
		t.Error("a grant acting for someone else resolved to a principal")
	}
	if set, ok := stageOAuthToolSetFor(stageOAuthPrincipal{}, false); ok || set != "" {
		t.Error("an unresolved principal got a tool set")
	}
}

// The consent page refuses anything but the owner's paired screen, and the
// answer route refuses a cross-site write. Off (native_consent false) both
// paths are 404 and /oauth/authorize is not served on a no-upstream listener.
func TestOAuthDoor_ConsentPageAuthority(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	if code, body, _ := e.do("GET", oauthConsentPublicPath, nil, ""); code != 401 || !strings.Contains(body, "Not a paired screen") {
		t.Errorf("no cookie: %d %.80s", code, body)
	}
	if code, _, _ := e.do("GET", oauthConsentPublicPath, map[string]string{"Cookie": oauthDeviceCookie + "=wrong", "Accept": "application/json"}, ""); code != 401 {
		t.Errorf("unknown cookie: %d", code)
	}
	cookie := oauthDeviceCookie + "=" + doorDeviceCook
	p := oauthConsentPublicPrefix + "oar-0000000000000000" + oauthConsentAnswerSuffix
	for _, tc := range []struct {
		name string
		hdr  map[string]string
	}{
		{"form post", map[string]string{"Cookie": cookie, "Content-Type": "application/x-www-form-urlencoded"}},
		{"other origin", map[string]string{"Cookie": cookie, "Content-Type": "application/json", "Origin": "https://evil.example"}},
		{"cross-site fetch", map[string]string{"Cookie": cookie, "Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}},
	} {
		if code, _, _ := e.do("POST", p, tc.hdr, `{"user_code":"X","decision":"approve"}`); code != 403 {
			t.Errorf("%s: %d, want 403", tc.name, code)
		}
	}
	if code, _, _ := e.do("POST", p, map[string]string{"Cookie": cookie, "Content-Type": "application/json", "Origin": doorIssuer}, `{"user_code":"X","decision":"approve"}`); code != 404 {
		t.Errorf("unknown request: %d, want 404", code)
	}

	off := newOAuthDoorEnv(t, func(c *Config) { c.OAuth.NativeConsent = false })
	if code, _, _ := off.do("GET", oauthConsentPublicPath, map[string]string{"Cookie": cookie}, ""); code != 404 {
		t.Errorf("native consent off: consent page = %d, want 404", code)
	}
	q := url.Values{"client_id": {stageOAuthDotClient}}
	if code, _, _ := off.do("GET", oauthAuthorizePath+"?"+q.Encode(), nil, ""); code != 404 {
		t.Errorf("native consent off: authorize on a no-upstream listener = %d, want 404", code)
	}
}

// The CIMD documents on the listener: cog-duet is served from kernel.yaml's
// client_redirect_uris (it has no default, so without it 404); the env var
// still wins when set.
func TestOAuthDoor_ClientDocumentsOnTheListener(t *testing.T) {
	t.Setenv("STAGE_OAUTH_COG_DUET_REDIRECT_URI", "")
	e := newOAuthDoorEnv(t, nil)
	code, body, h := e.do("GET", "/oauth/clients/cog-duet", nil, "")
	want := `{"client_id":"https://stage.myrgic.com/oauth/clients/cog-duet","client_name":"Cog Duet","redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`
	if code != 200 || body != want || h.Get("Content-Type") != "application/json" {
		t.Errorf("cog-duet = %d %s", code, body)
	}
	if code, _, _ := e.do("GET", "/oauth/clients/cog-codex", nil, ""); code != 200 {
		t.Errorf("cog-codex = %d", code)
	}

	bare := newOAuthDoorEnv(t, func(c *Config) { c.OAuth.ClientRedirectURIs = nil })
	if code, _, _ := bare.do("GET", "/oauth/clients/cog-duet", nil, ""); code != 404 {
		t.Errorf("cog-duet with no redirect configured = %d, want 404", code)
	}

	t.Setenv("STAGE_OAUTH_COG_DUET_REDIRECT_URI", "https://claude.ai/api/mcp/other_callback")
	if _, body, _ := e.do("GET", "/oauth/clients/cog-duet", nil, ""); !strings.Contains(body, "other_callback") {
		t.Errorf("env var did not win over kernel.yaml: %s", body)
	}
}

// On a listener that still proxies to Python, the client documents and the
// consent page stay Python's unless the operator owns them.
func TestOAuthDoor_ProxiedListenerLeavesNativePathsUpstream(t *testing.T) {
	up, hits := stubUpstream(t, "python")
	for _, owned := range []bool{false, true} {
		e := newOAuthDoorEnv(t, func(c *Config) {
			c.StageUIListeners[0].StageUI.Upstream = up.URL
			c.StageUIListeners[0].StageUI.NativeDoors = false
			if owned {
				c.StageUIListeners[0].StageUI.OwnedPrefixes = []string{"/mcp", "/mcp-connector", "/oauth/clients", "/oauth/consent"}
			}
		})
		before := hits.Load()
		code, body, _ := e.do("GET", "/oauth/clients/cog-duet", nil, "")
		switch {
		case !owned && (hits.Load() != before+1 || body != "python"):
			t.Errorf("not owned: %d %q, hits +%d; want the proxy", code, body, hits.Load()-before)
		case owned && (code != 200 || hits.Load() != before):
			t.Errorf("owned: %d %q, hits +%d; want the kernel's document", code, body, hits.Load()-before)
		}
	}
}

// kernel.yaml: oauth.client_redirect_uris carries the redirect-URI parity
// (STAGE_OAUTH_COG_DUET_REDIRECT_URI) and drops a key it does not know.
func TestOAuthConfig_ClientRedirectURIs(t *testing.T) {
	var sec oauthConfigSection
	if err := yaml.Unmarshal([]byte("enabled: true\nnative_consent: true\nclient_redirect_uris:\n  cog-duet: https://claude.ai/api/mcp/auth_callback\n  nobody: https://x.example/cb\n"), &sec); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	applyOAuthSection(cfg, &sec)
	if !cfg.OAuth.NativeConsent || cfg.OAuth.ClientRedirectURIs["cog-duet"] != "https://claude.ai/api/mcp/auth_callback" {
		t.Errorf("oauth = %+v", cfg.OAuth)
	}
	if _, ok := cfg.OAuth.ClientRedirectURIs["nobody"]; ok {
		t.Error("an unknown client key was kept")
	}
}

// Every consent answer must show where it came from: neither Origin nor
// Sec-Fetch-Site is refused like a cross-site write, and a refused answer
// leaves the request pending (nothing recorded). Same-origin passes.
func TestOAuthDoor_ConsentAnswerNeedsOriginOrFetchSite(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	q := url.Values{
		"response_type": {"code"}, "client_id": {stageOAuthDotClient}, "redirect_uri": {doorChatGPTCB},
		"code_challenge": {OAuthPKCEChallengeS256(testVerifier)}, "code_challenge_method": {"S256"},
		"resource": {doorResource}, "scope": {OAuthScopeMCPConnector},
	}
	code, body, _ := e.do("GET", oauthAuthorizePath+"?"+q.Encode(), map[string]string{"Accept": "application/json"}, "")
	var az authzResult
	if code != 200 || json.Unmarshal([]byte(body), &az) != nil {
		t.Fatalf("authorize = %d %s", code, body)
	}
	p := oauthConsentPublicPrefix + az.RequestID + oauthConsentAnswerSuffix
	ans := `{"user_code":"` + az.UserCode + `","decision":"approve"}`
	base := func() map[string]string {
		return map[string]string{"Cookie": oauthDeviceCookie + "=" + doorDeviceCook, "Content-Type": "application/json"}
	}
	for _, tc := range []struct {
		name  string
		extra map[string]string
	}{
		{"neither Origin nor Sec-Fetch-Site", nil},
		{"Origin cross-site", map[string]string{"Origin": "https://evil.example"}},
		{"Sec-Fetch-Site cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"Sec-Fetch-Site same-site", map[string]string{"Sec-Fetch-Site": "same-site"}},
	} {
		h := base()
		for k, v := range tc.extra {
			h[k] = v
		}
		if code, body, _ := e.do("POST", p, h, ans); code != 403 || !strings.Contains(body, "cross_site_refused") {
			t.Errorf("%s: %d %s, want 403 cross_site_refused", tc.name, code, body)
		}
		if st := e.s.asState(); func() oauthReqState { st.mu.Lock(); defer st.mu.Unlock(); return st.reqs[az.RequestID].status }() != oauthReqPending {
			t.Fatalf("%s: the request left pending after a refused answer", tc.name)
		}
	}
	h := base()
	h["Sec-Fetch-Site"] = "same-origin"
	if code, body, _ := e.do("POST", p, h, ans); code != 200 || !strings.Contains(body, `"approved"`) {
		t.Errorf("same-origin (Sec-Fetch-Site only): %d %s, want 200 approved", code, body)
	}
}

// An unknown MCP session id gets the same answer, byte for byte, on the OAuth
// door as on the key door.
func TestOAuthDoor_UnknownSessionMatchesKeyDoor(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	tok := e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier)
	key := "DOORTESTCLAUDEWEBHOMEKEY1"
	if _, err := e.s.shareLinks.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web",
		Actor: "claude-web", Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(key)}, ""); err != nil {
		t.Fatal(err)
	}
	hdr := func(extra map[string]string) map[string]string {
		h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
			stageMCPSessionHeader: "no-such-session"}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	list := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	oc, ob, oh := e.do("POST", "/mcp", hdr(map[string]string{"Authorization": "Bearer " + tok.AccessToken}), list)
	kc, kb, kh := e.do("POST", "/mcp-connector/"+key+"/mcp", hdr(nil), list)
	if oc != 404 || ob != "session not found\n" {
		t.Errorf("OAuth door: %d %q, want 404 %q", oc, ob, "session not found\n")
	}
	if oc != kc || ob != kb || oh.Get("Content-Type") != kh.Get("Content-Type") ||
		oh.Get("X-Content-Type-Options") != kh.Get("X-Content-Type-Options") {
		t.Errorf("OAuth door %d %q %v differs from key door %d %q %v", oc, ob, oh, kc, kb, kh)
	}
}
