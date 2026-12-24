package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/approval"
)

// H1: a grant with pairing:approve can no longer mint an owner device (or an
// approval:answer device), and only a device paired from the owner's own
// screen answers approvals or OAuth consent.

type trustEnv struct {
	*approvalEnv
	grant string
}

func newTrustEnv(t *testing.T) *trustEnv {
	t.Helper()
	e := newApprovalEnvCfg(t, true, nil, func(c *Config) {
		c.OAuth = OAuthConfig{Enabled: true, Issuer: "https://stage.example.test", Resource: testResource, NativeConsent: true}
	})
	return &trustEnv{approvalEnv: e, grant: mintScopedTestGrant(t, e.srv, "trust-pairing", ScopePairingApprove)}
}

// pair runs a device pairing approved by approverCred with body, and returns
// the new device's raw token (or "" with the refusal status and code).
func (e *trustEnv) pair(t *testing.T, approverCred string, body map[string]any) (string, int, string) {
	t.Helper()
	_, cr := e.call(t, "POST", "/v1/pairing/requests", "", map[string]any{"kind": "device", "name": "screen"})
	code, _ := cr["code"].(string)
	id, _ := cr["id"].(string)
	secret, _ := cr["secret"].(string)
	st, out := e.call(t, "POST", "/v1/pairing/requests/"+code+"/approve", approverCred, body)
	if st != http.StatusOK {
		return "", st, errCode(out)
	}
	_, poll := e.call(t, "GET", "/v1/pairing/requests/"+id+"?secret="+secret, "", nil)
	tok, _ := poll["token"].(string)
	if tok == "" {
		t.Fatalf("approved pairing delivered no token: %v", poll)
	}
	return tok, http.StatusOK, ""
}

func (e *trustEnv) canSeeApprovals(t *testing.T, cred string) (int, string) {
	t.Helper()
	code, out := e.call(t, "GET", "/v1/approvals/pending", cred, nil)
	return code, errCode(out)
}

func (e *trustEnv) canSeeConsent(t *testing.T, cred string) (int, string) {
	t.Helper()
	code, out := e.call(t, "GET", "/v1/oauth/consent/pending", cred, nil)
	return code, errCode(out)
}

func TestDeviceTrust_GrantCannotMintOwnerDevice(t *testing.T) {
	e := newTrustEnv(t)
	for name, body := range map[string]map[string]any{
		"owner role":            {"actor": "chaz", "role": "owner"},
		"owner role, approval":  {"actor": "chaz", "role": "owner", "scope": []string{"stage:device", ScopeApprovalAnswer}},
		"collaborator+approval": {"actor": "chaz", "role": "collaborator", "scope": []string{"stage:device", ScopeApprovalAnswer}},
	} {
		if _, code, ec := e.pair(t, e.grant, body); code != http.StatusForbidden ||
			(ec != "owner_device_needs_owner_device" && ec != "approval_scope_needs_owner_device") {
			t.Errorf("grant approving %s = %d %s, want 403", name, code, ec)
		}
	}
	// A grant still approves a lesser device, which can neither answer
	// approvals nor consent.
	tok, code, ec := e.pair(t, e.grant, map[string]any{"actor": "chaz", "role": "collaborator"})
	if code != http.StatusOK {
		t.Fatalf("grant approving a collaborator device = %d %s", code, ec)
	}
	if c, ec := e.canSeeApprovals(t, tok); c != http.StatusForbidden || ec != "device_not_approval_capable" {
		t.Errorf("grant-approved device on approvals = %d %s", c, ec)
	}
	if c, ec := e.canSeeConsent(t, tok); c != http.StatusForbidden {
		t.Errorf("grant-approved device on consent = %d %s", c, ec)
	}
}

func TestDeviceTrust_OwnerDeviceApprovesOwnerDevice(t *testing.T) {
	e := newTrustEnv(t)
	// The root (the owner's configured screen) pairs a second screen for
	// approvals: it can answer approvals and consent.
	tok, code, ec := e.pair(t, approvalOwnerToken, map[string]any{"scope": []string{"stage:device", ScopeApprovalAnswer}})
	if code != http.StatusOK {
		t.Fatalf("root approving an approval screen = %d %s", code, ec)
	}
	l, _ := e.srv.shareLinks.Resolve(tok)
	if l == nil || l.Parent != e.owner.LinkID || l.Role != "owner" || l.Actor != oauthActor {
		t.Fatalf("new link = %+v", l)
	}
	if c, ec := e.canSeeApprovals(t, tok); c != http.StatusOK {
		t.Errorf("owner-link-approved approval screen on approvals = %d %s", c, ec)
	}
	if c, ec := e.canSeeConsent(t, tok); c != http.StatusOK {
		t.Errorf("owner-link-approved screen on consent = %d %s", c, ec)
	}
	// Without the approval scope: a trusted owner screen (consent yes),
	// not an approval screen.
	plain, code, ec := e.pair(t, approvalOwnerToken, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("root approving a plain screen = %d %s", code, ec)
	}
	if c, ec := e.canSeeApprovals(t, plain); c != http.StatusForbidden || ec != "device_not_approval_capable" {
		t.Errorf("plain owner screen on approvals = %d %s", c, ec)
	}
	if c, ec := e.canSeeConsent(t, plain); c != http.StatusOK {
		t.Errorf("plain owner screen on consent = %d %s", c, ec)
	}
	// The plain screen cannot hand out the approval scope.
	if _, code, ec := e.pair(t, plain, map[string]any{"scope": []string{"stage:device", ScopeApprovalAnswer}}); code != http.StatusForbidden || ec != "approval_scope_needs_owner_device" {
		t.Errorf("plain screen granting approval scope = %d %s", code, ec)
	}
	// An owner-shaped device imported under a grant (the Stage mirror) is not
	// trusted: no approvals, no consent, and it cannot pair an approval screen.
	if c, ec := e.canSeeApprovals(t, approvalMirrorToken); c != http.StatusForbidden {
		t.Errorf("grant-imported owner device on approvals = %d %s", c, ec)
	}
	if c, ec := e.canSeeConsent(t, approvalMirrorToken); c != http.StatusForbidden || ec != "untrusted_owner_device" {
		t.Errorf("grant-imported owner device on consent = %d %s", c, ec)
	}
	if _, code, _ := e.pair(t, approvalMirrorToken, map[string]any{"scope": []string{"stage:device", ScopeApprovalAnswer}}); code != http.StatusForbidden {
		t.Errorf("grant-imported device granting approval scope = %d", code)
	}
	// Revoking the root removes trust from what it approved.
	if _, err := e.srv.shareLinks.Revoke(e.owner.LinkID); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.canSeeApprovals(t, tok); c != http.StatusForbidden {
		t.Errorf("approval screen after its root was revoked = %d", c)
	}
}

// M2: the page itself.
func TestApprovalNative_HTMLPage(t *testing.T) {
	e := newApprovalEnv(t, true)
	h := e.raise(t)
	req, _ := http.NewRequest("GET", e.ts.URL+"/v1/approvals/"+string(h.ID), nil)
	req.Header.Set("Accept", "text/html")
	req.AddCookie(&http.Cookie{Name: oauthDeviceCookie, Value: approvalOwnerToken})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	page := b.String()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("page = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, want := range []string{h.ContentHash, "write file", `data-option="allow"`, `data-option="deny"`, "toolCallId", `data-csrf="`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'nonce-") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q", csp)
	}
	// A title with markup is escaped.
	raw := strings.Replace(approvalSampleParam, "write file", "<script>alert(1)</script>", 1)
	h2, err := e.srv.ApprovalBroker().Raise(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequest("GET", e.ts.URL+"/v1/approvals/"+string(h2.ID), nil)
	req2.Header.Set("Accept", "text/html")
	req2.Header.Set(GrantHeaderName, approvalOwnerToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var b2 strings.Builder
	for {
		n, err := resp2.Body.Read(buf)
		b2.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if strings.Contains(b2.String(), "<script>alert(1)") {
		t.Fatal("agent-supplied markup reached the page unescaped")
	}
	// The cookie also authenticates the answer, from the page's own origin.
	tok := e.csrfFor(h.ID, h.ContentHash, e.owner)
	body, _ := json.Marshal(map[string]string{"content_hash": h.ContentHash, "option_id": "allow", "csrf": tok})
	post, _ := http.NewRequest("POST", e.ts.URL+"/v1/approvals/"+string(h.ID)+"/answer", strings.NewReader(string(body)))
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Origin", e.ts.URL)
	post.AddCookie(&http.Cookie{Name: oauthDeviceCookie, Value: approvalOwnerToken})
	pr, err := http.DefaultClient.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	pr.Body.Close()
	if pr.StatusCode != http.StatusOK {
		t.Fatalf("answer from the page = %d", pr.StatusCode)
	}
}

// M3: a mode that would act without asking is refused, before the agent.
func TestHermesACPDriver_SetModeRefusesPermissionBypass(t *testing.T) {
	d := fakeHermesDriver(t, nil)
	s, err := d.Create(context.Background(), HermesACPOpts{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"dont_ask", "accept_edits", "bypassPermissions", "yolo", "auto_approve", "acceptEdits", "Default", "", "default "} {
		err := s.SetMode(context.Background(), m)
		var me *ModeRefusedError
		if !errors.Is(err, ErrModeBypassesApproval) || !errors.As(err, &me) || me.Mode != m {
			t.Errorf("SetMode(%q) = %v, want refused", m, err)
		}
		if st, _ := managedSessionStatus(err); st != http.StatusForbidden {
			t.Errorf("SetMode(%q) maps to %d", m, st)
		}
	}
	if s.Info().Mode != "" {
		t.Fatalf("a refused mode was recorded: %q", s.Info().Mode)
	}
	for _, m := range []string{"default", "plan"} {
		if err := s.SetMode(context.Background(), m); err != nil {
			t.Errorf("SetMode(%q) = %v", m, err)
		}
	}
	// A bypass mode recorded before the allowlist is not put back on restart.
	s.mu.Lock()
	s.mode = "dont_ask"
	s.mu.Unlock()
	s.reapplySettings(context.Background(), s.proc.currentConn())
	if s.Info().Mode != "" {
		t.Fatalf("a recorded bypass mode survived re-apply: %q", s.Info().Mode)
	}
	if !strings.Contains(agentEventsText(t, s), "re-apply mode") {
		t.Fatal("the dropped mode left no event")
	}
}

func agentEventsText(t *testing.T, s *HermesACPSession) string {
	t.Helper()
	sub := s.Events().Subscribe(0, 4096)
	defer s.Events().Unsubscribe(sub)
	var b strings.Builder
	for _, ev := range sub.Replay {
		b.Write(ev.Data)
		b.WriteByte('\n')
	}
	return b.String()
}

// N6: every way the agent process goes away cancels the session's parked
// requests and ends their holds: a terminal crash, a restart, a delete.
func TestHermesACPDriver_DeadAgentCancelsHolds(t *testing.T) {
	kill := func(s *HermesACPSession) {
		s.proc.mu.Lock()
		cmd := s.proc.cmd
		s.proc.mu.Unlock()
		_ = cmd.Process.Kill()
	}
	for _, tc := range []struct {
		name string
		mut  func(*HermesACPDriverConfig)
		end  func(*HermesACPDriver, *HermesACPSession)
	}{
		{"terminal crash", nil, func(_ *HermesACPDriver, s *HermesACPSession) { kill(s) }},
		{"crash then restart", func(c *HermesACPDriverConfig) { c.CrashWindow = time.Nanosecond }, func(_ *HermesACPDriver, s *HermesACPSession) { kill(s) }},
		{"delete", nil, func(d *HermesACPDriver, s *HermesACPSession) { _ = d.Delete(s.ID()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := approval.NewBroker(approval.Config{Owner: approvalTestOwner})
			d := fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
				c.Approvals = b
				if tc.mut != nil {
					tc.mut(c)
				}
			})
			s, req, p := promptForPermission(t, d)
			tc.end(d, s)
			waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
				return ev.Kind == MSEventPermissionResolved && strings.Contains(string(ev.Data), `"outcome":"cancelled"`)
			})
			deadline := time.Now().Add(5 * time.Second)
			for {
				if h, _ := b.Get(approval.HoldID(p.HoldID)); h.State == approval.StateCancelled {
					break
				}
				if time.Now().After(deadline) {
					h, _ := b.Get(approval.HoldID(p.HoldID))
					t.Fatalf("hold of a dead agent is %s", h.State)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if len(b.Pending()) != 0 || len(s.Info().PendingPermissions) != 0 {
				t.Fatal("a dead agent's request is still answerable")
			}
		})
	}
}
