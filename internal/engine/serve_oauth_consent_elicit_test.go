package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Synthetic and in-process: the consent env of serve_oauth_consent_native_test
// plus connector grants created straight in the OAuth store.

func newElicitConsentEnv(t *testing.T, on bool) *oauthAuthzEnv {
	t.Helper()
	env := newNativeConsentEnv(t, true)
	env.srv.cfg.OAuth.ElicitationConsent = on
	return env
}

// connectorGrant creates a live grant for clientID, approved via via on the
// env's paired device.
func connectorGrant(t *testing.T, env *oauthAuthzEnv, clientID, via string) *OAuthGrant {
	t.Helper()
	g, err := env.srv.oauth.CreateGrant(OAuthGrantInput{
		ClientID: clientID, Actor: oauthActor, Delegate: oauthDelegate,
		Scope: []string{OAuthScopeMCPConnector}, Resource: testResource,
		Consent: OAuthConsent{RequestID: "req-" + strings.ReplaceAll(via, "-", ""), ApprovedVia: via, ApproverDevice: testDeviceHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestOAuthElicitConsent_OffByDefault(t *testing.T) {
	env := newElicitConsentEnv(t, false)
	g := connectorGrant(t, env, stageOAuthClaudeAIClient, OAuthApprovedViaPairedDevice)
	res := env.startFlow(t)
	if _, err := env.srv.oauthConsentAnswerByGrant(g.GrantID, res.RequestID, "approve", res.UserCode); err != errOAuthElicitNotAllowed {
		t.Fatalf("answer with the switch off = %v, want not allowed", err)
	}
	if env.reqStatus(res.RequestID) != oauthReqPending {
		t.Error("request changed with the switch off")
	}
	if (stageServerSignIns{s: env.srv}).MayAnswer(g.GrantID) {
		t.Error("MayAnswer true with the switch off")
	}
}

func TestOAuthElicitConsent_ApproveWithCode(t *testing.T) {
	env := newElicitConsentEnv(t, true)
	approver := connectorGrant(t, env, stageOAuthClaudeAIClient, OAuthApprovedViaPairedDevice)
	res := env.startFlow(t)

	cards := env.srv.oauthSignInCards()
	if len(cards) != 1 || cards[0].RequestID != res.RequestID {
		t.Fatalf("cards = %+v", cards)
	}
	out, err := env.srv.oauthConsentAnswerByGrant(approver.GrantID, res.RequestID, "approve", " "+strings.ToLower(res.UserCode)+" ")
	if err != nil || out != OAuthSignInApproved {
		t.Fatalf("answer = %q %v", out, err)
	}
	env.state.mu.Lock()
	grantID := env.state.reqs[res.RequestID].grantID
	env.state.mu.Unlock()
	g, ok := env.srv.oauth.Grant(grantID)
	if !ok {
		t.Fatal("no grant after the elicited approve")
	}
	if g.Consent.ApprovedVia != OAuthApprovedViaConnectorElicitation || g.Consent.ApproverGrant != approver.GrantID ||
		g.Consent.ApproverDevice != testDeviceHash || !g.ApproverDeviceLive(env.srv.shareLinks) {
		t.Errorf("consent = %+v", g.Consent)
	}
	// No chaining: the new grant may not answer by elicitation itself.
	if _, ok := env.srv.oauthElicitationApprover(g.GrantID); ok {
		t.Error("an elicitation-approved grant may approve")
	}
	// The root device still ends both grants.
	if _, err := env.srv.shareLinks.Revoke(env.deviceLink.LinkID); err != nil {
		t.Fatal(err)
	}
	if g.ApproverDeviceLive(env.srv.shareLinks) {
		t.Error("elicited grant live after its root device was revoked")
	}
	if _, ok := env.srv.oauthElicitationApprover(approver.GrantID); ok {
		t.Error("approver still admitted after its device was revoked")
	}
}

// grantOnDevice is connectorGrant with a device of its own, paired with the
// given role and, if root, listed in approval.root_devices.
func grantOnDevice(t *testing.T, env *oauthAuthzEnv, hash, role string, root bool) *OAuthGrant {
	t.Helper()
	l, err := env.srv.shareLinks.Import(ShareLinkImport{
		Kind: ShareLinkKindDevice, Surface: "stage/device/" + hash[:8], Actor: oauthActor, Role: role,
		Scope: []string{"stage:device"}, IntegrityHash: hash,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if root {
		env.srv.cfg.ApprovalRootDevices = append(env.srv.cfg.ApprovalRootDevices, l.LinkID)
	}
	g, err := env.srv.oauth.CreateGrant(OAuthGrantInput{
		ClientID: stageOAuthClaudeAIClient, Actor: oauthActor, Delegate: oauthDelegate,
		Scope: []string{OAuthScopeMCPConnector}, Resource: testResource,
		Consent: OAuthConsent{RequestID: "req-" + hash[:8], ApprovedVia: OAuthApprovedViaPairedDevice, ApproverDevice: hash},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// The paired-device label is not enough: the approving device must pass the
// paired page's own rule (owner role, pairing reaching a root).
func TestOAuthElicitConsent_ApproverDeviceMustBeTrustedOwner(t *testing.T) {
	env := newElicitConsentEnv(t, true)
	guest := grantOnDevice(t, env, strings.Repeat("b", 64), "guest", true)
	notRoot := grantOnDevice(t, env, strings.Repeat("c", 64), "owner", false)
	res := env.startFlow(t)
	for name, g := range map[string]*OAuthGrant{"guest device": guest, "owner device off the roots": notRoot} {
		if _, ok := env.srv.oauthElicitationApprover(g.GrantID); ok {
			t.Errorf("%s admitted as an approver", name)
		}
		if _, err := env.srv.oauthConsentAnswerByGrant(g.GrantID, res.RequestID, "approve", res.UserCode); err != errOAuthElicitNotAllowed {
			t.Errorf("%s answer = %v, want not allowed", name, err)
		}
	}
	if env.reqStatus(res.RequestID) != oauthReqPending {
		t.Error("an untrusted approver changed the request")
	}
	trusted := grantOnDevice(t, env, strings.Repeat("d", 64), "owner", true)
	if _, ok := env.srv.oauthElicitationApprover(trusted.GrantID); !ok {
		t.Error("a root owner device's grant refused")
	}
}

// Revoking the approving connector grant ends the grants it approved, live
// and after a ledger replay.
func TestOAuthElicitConsent_RevokingApproverEndsWhatItApproved(t *testing.T) {
	env := newElicitConsentEnv(t, true)
	approver := connectorGrant(t, env, stageOAuthClaudeAIClient, OAuthApprovedViaPairedDevice)
	bystander := connectorGrant(t, env, stageOAuthDotClient, OAuthApprovedViaPairedDevice)
	res := env.startFlow(t)
	if out, err := env.srv.oauthConsentAnswerByGrant(approver.GrantID, res.RequestID, "approve", res.UserCode); err != nil || out != OAuthSignInApproved {
		t.Fatalf("answer = %q %v", out, err)
	}
	env.state.mu.Lock()
	child := env.state.reqs[res.RequestID].grantID
	env.state.mu.Unlock()
	if _, ok := env.srv.oauth.Grant(child); !ok {
		t.Fatal("no grant after the elicited approve")
	}
	if _, err := env.srv.oauth.Revoke(approver.GrantID, "test", "compromised"); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.srv.oauth.Grant(child); ok {
		t.Error("grant approved by a revoked connector grant is still live")
	}
	if _, ok := env.srv.oauth.Grant(bystander.GrantID); !ok {
		t.Error("an unrelated grant was dropped")
	}
	re, err := RebuildOAuthStoreFromLedger(env.srv.cfg.WorkspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := re.Grant(child); ok {
		t.Error("replay brought back a grant whose approver was revoked")
	}
	if _, ok := re.Grant(bystander.GrantID); !ok {
		t.Error("replay dropped an unrelated grant")
	}
}

func TestOAuthElicitConsent_WrongCodeAndDecline(t *testing.T) {
	env := newElicitConsentEnv(t, true)
	approver := connectorGrant(t, env, stageOAuthDotClient, OAuthApprovedViaPairedDevice)

	res := env.startFlow(t)
	out, err := env.srv.oauthConsentAnswerByGrant(approver.GrantID, res.RequestID, "approve", "WRONG1")
	if err != nil || out != OAuthSignInCodeMismatch || env.reqStatus(res.RequestID) != oauthReqDenied {
		t.Fatalf("wrong code = %q %v status %v", out, err, env.reqStatus(res.RequestID))
	}
	if _, err := env.srv.oauthConsentAnswerByGrant(approver.GrantID, res.RequestID, "approve", res.UserCode); err != errOAuthElicitGone {
		t.Errorf("second answer = %v, want gone", err)
	}

	res2 := env.startFlow(t)
	out, err = env.srv.oauthConsentAnswerByGrant(approver.GrantID, res2.RequestID, "deny", "")
	if err != nil || out != OAuthSignInDenied || env.reqStatus(res2.RequestID) != oauthReqDenied {
		t.Fatalf("deny = %q %v", out, err)
	}
	if _, err := env.srv.oauthConsentAnswerByGrant(approver.GrantID, res2.RequestID, "maybe", ""); err == nil {
		t.Error("a bad decision was accepted")
	}
}

func TestOAuthElicitConsent_RefusedApprovers(t *testing.T) {
	env := newElicitConsentEnv(t, true)
	res := env.startFlow(t)
	cases := map[string]string{
		"agent seat duet":  connectorGrant(t, env, stageOAuthDuetClient, OAuthApprovedViaPairedDevice).GrantID,
		"agent seat codex": connectorGrant(t, env, stageOAuthCodexClient, OAuthApprovedViaPairedDevice).GrantID,
		"stage-web":        connectorGrant(t, env, stageOAuthStageWebClient, OAuthApprovedViaPairedDevice).GrantID,
		"chained":          connectorGrant(t, env, stageOAuthClaudeAIClient, OAuthApprovedViaConnectorElicitation).GrantID,
		"unknown grant":    "oag-0000000000000000",
		"malformed":        "not-a-grant",
	}
	for name, gid := range cases {
		if _, err := env.srv.oauthConsentAnswerByGrant(gid, res.RequestID, "approve", res.UserCode); err != errOAuthElicitNotAllowed {
			t.Errorf("%s: err = %v, want not allowed", name, err)
		}
	}
	// Listing a seat in the config does not admit it.
	env.srv.cfg.OAuth.ElicitationClients = []string{stageOAuthDuetClient}
	if _, err := env.srv.oauthConsentAnswerByGrant(cases["agent seat duet"], res.RequestID, "approve", res.UserCode); err != errOAuthElicitNotAllowed {
		t.Errorf("configured seat admitted: %v", err)
	}
	// A configured list replaces the default.
	claude := connectorGrant(t, env, stageOAuthClaudeAIClient, OAuthApprovedViaPairedDevice)
	if _, ok := env.srv.oauthElicitationApprover(claude.GrantID); ok {
		t.Error("claude.ai admitted though the configured list leaves it out")
	}
	if env.reqStatus(res.RequestID) != oauthReqPending {
		t.Error("a refused approver changed the request")
	}
}

func TestOAuthElicitConsent_ApproverGrantSurvivesLedgerReplay(t *testing.T) {
	root := t.TempDir()
	st := NewOAuthStoreWithLedger(root)
	in := oauthTestInput()
	in.Consent.ApprovedVia = OAuthApprovedViaConnectorElicitation
	in.Consent.ApproverGrant = "oag-0123456789abcdef"
	g, err := st.CreateGrant(in)
	if err != nil {
		t.Fatal(err)
	}
	re, err := RebuildOAuthStoreFromLedger(root)
	if err != nil {
		t.Fatal(err)
	}
	rg, ok := re.Grant(g.GrantID)
	if !ok || rg.Consent.ApproverGrant != "oag-0123456789abcdef" || rg.Consent.ApprovedVia != OAuthApprovedViaConnectorElicitation {
		t.Fatalf("replayed consent = %+v (found %v)", rg, ok)
	}
	bad := oauthTestInput()
	bad.Consent.ApproverGrant = "oag-../../x"
	if _, err := st.CreateGrant(bad); err == nil {
		t.Error("a malformed approver_grant was accepted")
	}
}

// ─── review_sign_ins over a real MCP session ─────────────────────────────────

type fakeSignIns struct {
	mu       sync.Mutex
	may      bool
	pending  []StageSignIn
	answered []string // "id decision code"
}

func (f *fakeSignIns) MayAnswer(string) bool { return f.may }
func (f *fakeSignIns) Pending() []StageSignIn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]StageSignIn(nil), f.pending...)
}
func (f *fakeSignIns) Answer(_, id, decision, code string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answered = append(f.answered, id+" "+decision+" "+code)
	if decision == "deny" {
		return OAuthSignInDenied, nil
	}
	if code != "ABCD12" {
		return OAuthSignInCodeMismatch, nil
	}
	return OAuthSignInApproved, nil
}

// callReviewSignIns runs review_sign_ins on a fresh in-memory session whose
// client answers forms with answer (nil: the client declares no elicitation).
func callReviewSignIns(t *testing.T, src StageSignInSource, onDoor bool, answer func(*mcp.ElicitRequest) *mcp.ElicitResult) (string, []string) {
	t.Helper()
	f := newSyncFixture(t)
	w := f.m.stageWiring().Load()
	b := *w.b
	b.SignIns = src
	f.m.SetStageBackend(&b)

	srv := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "review_sign_ins", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if onDoor {
				ctx = withStageOAuthGrant(ctx, stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthClaudeAIClient, GrantID: "oag-0123456789abcdef"})
			}
			return f.m.stageReviewSignIns(ctx, req)
		})
	var seen []string
	var mu sync.Mutex
	opts := &mcp.ClientOptions{}
	if answer != nil {
		opts.ElicitationHandler = func(_ context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			mu.Lock()
			seen = append(seen, r.Params.Message)
			mu.Unlock()
			return answer(r), nil
		}
	}
	ctx := t.Context()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, opts).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "review_sign_ins", Arguments: map[string]any{"decision": "approve", "code": "ABCD12"}})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return text, seen
}

func oneSignIn() *fakeSignIns {
	return &fakeSignIns{may: true, pending: []StageSignIn{{ID: "r1", ClientHost: "stage.myrgic.com", ClientName: "Stage Web", Scope: []string{"mcp:connector"}, ExpiresAt: time.Now().Add(time.Minute)}}}
}

func TestReviewSignIns_FormAnswerIsTheOnlyAnswer(t *testing.T) {
	src := oneSignIn()
	text, seen := callReviewSignIns(t, src, true, func(*mcp.ElicitRequest) *mcp.ElicitResult {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "approve", "code": "ABCD12"}}
	})
	if !strings.Contains(text, "approved") || len(seen) != 1 || len(src.answered) != 1 || src.answered[0] != "r1 approve ABCD12" {
		t.Fatalf("text %q seen %v answered %v", text, seen, src.answered)
	}
	if strings.Contains(text, "ABCD12") || strings.Contains(seen[0], "ABCD12") {
		t.Error("the code was echoed")
	}
}

func TestReviewSignIns_ToolArgumentsNeverAnswer(t *testing.T) {
	// The call passes decision/code arguments; with the form dismissed nothing
	// is decided.
	src := oneSignIn()
	text, _ := callReviewSignIns(t, src, true, func(*mcp.ElicitRequest) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "cancel"} })
	if len(src.answered) != 0 || !strings.Contains(text, "still pending") {
		t.Fatalf("cancel decided something: %q %v", text, src.answered)
	}
}

func TestReviewSignIns_DeclineDenies(t *testing.T) {
	src := oneSignIn()
	text, _ := callReviewSignIns(t, src, true, func(*mcp.ElicitRequest) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "decline"} })
	if len(src.answered) != 1 || src.answered[0] != "r1 deny " || !strings.Contains(text, "denied") {
		t.Fatalf("decline: %q %v", text, src.answered)
	}
}

func TestReviewSignIns_RefusedWithoutFormsOrOffDoor(t *testing.T) {
	src := oneSignIn()
	if text, seen := callReviewSignIns(t, src, true, nil); len(seen) != 0 || !strings.Contains(text, "can't show approval forms") {
		t.Errorf("no elicitation: %q", text)
	}
	if text, seen := callReviewSignIns(t, src, false, func(*mcp.ElicitRequest) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "accept"} }); len(seen) != 0 || !strings.Contains(text, "can't be answered") {
		t.Errorf("off the OAuth door: %q", text)
	}
	src.may = false
	if text, seen := callReviewSignIns(t, src, true, func(*mcp.ElicitRequest) *mcp.ElicitResult { return &mcp.ElicitResult{Action: "accept"} }); len(seen) != 0 || !strings.Contains(text, "can't be answered") {
		t.Errorf("not allowed: %q", text)
	}
	if len(src.answered) != 0 {
		t.Errorf("answered: %v", src.answered)
	}
}
