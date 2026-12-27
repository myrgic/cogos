package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/acprpc"
	"github.com/myrgic/cogos/internal/acprpc/acpfake"
	"github.com/myrgic/cogos/internal/approval"
)

// The owner's approval page on the public stage_ui listener: the door test's
// listener (native_doors, upstream: none, public_host stage.myrgic.com) with
// approval.native on. Its paired screen (doorDeviceCook) is a configured root
// carrying only stage:device: a root needs no approval scope.

const doorOrigin = "https://" + doorHost

func newApprovalDoorEnv(t *testing.T) *oauthDoorEnv {
	t.Helper()
	e := newOAuthDoorEnv(t, func(c *Config) { c.ApprovalNative = true })
	e.s.approvalState().lim = newOAuthConsentLimiter(10000, time.Minute)
	return e
}

func doorCookie(tok string) map[string]string {
	return map[string]string{"Cookie": oauthDeviceCookie + "=" + tok}
}

func withHdr(base map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func doorErrType(t *testing.T, body string) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	return errCode(m)
}

var (
	pageCSRFRe = regexp.MustCompile(`data-csrf="([^"]*)"`)
	pageHashRe = regexp.MustCompile(`data-hash="([^"]*)"`)
)

// parkFakePermission connects an in-process acpfake agent to the kernel's
// broker and starts a turn that asks permission. It returns the agent's
// update log and the turn's result channel.
func parkFakePermission(t *testing.T, b *approval.Broker) (*approvalRecorder, <-chan error) {
	t.Helper()
	ups := &approvalRecorder{}
	toAgentR, toAgentW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	acpfake.Serve(toAgentR, toClientW, false)
	conn := acprpc.NewConn(toClientR, toAgentW, &approval.ACPHandler{Broker: b, Next: ups})
	t.Cleanup(func() { _ = toAgentW.Close(); _ = toClientW.Close() })
	var ns struct {
		SessionID string `json:"sessionId"`
	}
	if err := conn.Call(context.Background(), "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}}, &ns); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- conn.Call(context.Background(), "session/prompt", map[string]any{
			"sessionId": ns.SessionID, "prompt": []map[string]any{{"type": "text", "text": "permission please"}}}, nil)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(b.Pending()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the agent's request was never held")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return ups, done
}

func TestApprovalPublic_RootScreenAnswersAFakeAgentEndToEnd(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	ups, done := parkFakePermission(t, b)
	h := b.Pending()[0]
	cookie := doorCookie(doorDeviceCook)

	// The list page links the hold.
	code, page, hdr := e.do("GET", "/approvals", cookie, "")
	if code != http.StatusOK || !strings.Contains(page, `href="/approvals/`+string(h.ID)+`"`) || !strings.Contains(page, "write file") {
		t.Fatalf("list page = %d %s", code, page)
	}
	if hdr.Get("Cache-Control") != "no-store" || hdr.Get("X-Frame-Options") != "DENY" || !strings.Contains(hdr.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("list headers = %v", hdr)
	}
	// The card: the request, its options and its content hash.
	code, card, hdr := e.do("GET", "/approvals/"+string(h.ID), cookie, "")
	if code != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/html") {
		t.Fatalf("card = %d %s", code, card)
	}
	for _, want := range []string{h.ContentHash, `data-option="allow"`, `data-option="deny"`, "toolCallId", `data-answer="/approvals/"`} {
		if !strings.Contains(card, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	if csp := hdr.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'nonce-") || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("card headers = %v", hdr)
	}
	csrf := pageCSRFRe.FindStringSubmatch(card)[1]
	hash := pageHashRe.FindStringSubmatch(card)[1]

	// The answer, as the page's own fetch sends it.
	body := `{"content_hash":"` + hash + `","option_id":"allow","csrf":"` + csrf + `"}`
	code, out, _ := e.do("POST", "/approvals/"+string(h.ID)+"/answer",
		withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin), body)
	if code != http.StatusOK || !strings.Contains(out, `"outcome":"selected"`) {
		t.Fatalf("answer = %d %s", code, out)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := ups.joined(); !strings.Contains(got, "permission:selected:allow") {
		t.Fatalf("agent saw %q, want permission:selected:allow", got)
	}
	// Single use, on this surface too.
	if code, out, _ := e.do("POST", "/approvals/"+string(h.ID)+"/answer",
		withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin), body); code != http.StatusConflict {
		t.Fatalf("second answer = %d %s", code, out)
	}
	// The kernel ledger has it, from the same source as the loopback route.
	ledger := (&approvalEnv{root: e.s.cfg.WorkspaceRoot}).ledgerEvents(t)
	var sel map[string]any
	for _, ev := range ledger {
		if ev["outcome"] == approval.OutcomeSelected {
			sel = ev
		}
	}
	if sel == nil || sel["hold_id"] != string(h.ID) || sel["source"] != string(approval.SourcePairedDevicePage) || sel["principal"] != "person:chaz/owner" {
		t.Fatalf("ledger = %v", sel)
	}
}

func TestApprovalPublic_Refusals(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	h, err := b.Raise(json.RawMessage(approvalSampleParam))
	if err != nil {
		t.Fatal(err)
	}
	cookie := doorCookie(doorDeviceCook)
	_, card, _ := e.do("GET", "/approvals/"+string(h.ID), cookie, "")
	csrf := pageCSRFRe.FindStringSubmatch(card)[1]
	answer := func(hdr map[string]string, body string) (int, string) {
		code, out, _ := e.do("POST", "/approvals/"+string(h.ID)+"/answer", hdr, body)
		return code, out
	}
	good := `{"content_hash":"` + h.ContentHash + `","option_id":"allow","csrf":"` + csrf + `"}`
	jsonSameOrigin := withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin)

	// An owner-shaped device imported under a grant (not paired from a root),
	// even carrying the approval scope: refused on every path.
	const mirror = "public-page-grant-imported-owner-device"
	if _, err := e.s.shareLinks.Import(ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/mirror", Actor: oauthActor, Role: "owner",
		Scope: []string{"stage:device", ScopeApprovalAnswer}, IntegrityHash: sha256Hex(mirror)}, "grant-stage-mirror"); err != nil {
		t.Fatal(err)
	}
	if code, page, _ := e.do("GET", "/approvals", doorCookie(mirror), ""); code != http.StatusForbidden || !strings.Contains(page, "Not your approval screen") {
		t.Errorf("untrusted device list = %d %s", code, page)
	}
	if code, out := answer(withHdr(doorCookie(mirror), "Content-Type", "application/json", "Origin", doorOrigin), good); code != http.StatusForbidden ||
		doorErrType(t, out) != "device_not_approval_capable" {
		t.Errorf("untrusted device answer = %d %s", code, out)
	}
	// No credential.
	if code, out := answer(withHdr(nil, "Content-Type", "application/json", "Origin", doorOrigin), good); code != http.StatusUnauthorized {
		t.Errorf("no credential = %d %s", code, out)
	}

	// Cross-site: refused before the credential is read.
	for name, hdr := range map[string]map[string]string{
		"no Origin, no Sec-Fetch-Site": withHdr(cookie, "Content-Type", "application/json"),
		"foreign Origin":               withHdr(cookie, "Content-Type", "application/json", "Origin", "https://evil.example"),
		"cross-site fetch":             withHdr(cookie, "Content-Type", "application/json", "Sec-Fetch-Site", "cross-site"),
		"form body":                    withHdr(cookie, "Content-Type", "application/x-www-form-urlencoded", "Origin", doorOrigin),
	} {
		if code, out := answer(hdr, good); code != http.StatusForbidden || doorErrType(t, out) != "cross_site_refused" {
			t.Errorf("%s = %d %s", name, code, out)
		}
	}
	// CSRF: wrong, for another hold, expired.
	st := e.s.approvalState()
	links := e.s.shareLinks.Snapshot()
	var door *ShareLink
	for _, l := range links {
		if l.IntegrityHash == sha256Hex(doorDeviceCook) {
			door = l
		}
	}
	for name, tok := range map[string]string{
		"missing":    "",
		"garbage":    "123.abc",
		"other hold": st.csrf("ap-ffffff", h.ContentHash, door.LinkID, time.Now().Add(time.Minute)),
		"expired":    st.csrf(h.ID, h.ContentHash, door.LinkID, time.Now().Add(-time.Second)),
	} {
		body := `{"content_hash":"` + h.ContentHash + `","option_id":"allow","csrf":"` + tok + `"}`
		if code, out := answer(jsonSameOrigin, body); code != http.StatusForbidden || doorErrType(t, out) != "csrf_mismatch" {
			t.Errorf("csrf %s = %d %s", name, code, out)
		}
	}
	// A grant or a bearer is never accepted here, whatever it is.
	grant := mintScopedTestGrant(t, e.s, "approval-public-grant", ScopeAdmin)
	for name, hdr := range map[string]map[string]string{
		"bearer device credential": {"Authorization": "Bearer " + doorDeviceCook},
		"bearer grant":             {"Authorization": "Bearer " + grant},
		"x-api-key":                {"x-api-key": doorDeviceCook},
		"grant header":             {GrantHeaderName: grant},
	} {
		want := map[string]string{"bearer device credential": "bearer_not_accepted", "bearer grant": "bearer_not_accepted",
			"x-api-key": "api_key_not_accepted", "grant header": "grant_not_accepted"}[name]
		if code, out, _ := e.do("GET", "/approvals", withHdr(hdr, "Accept", "application/json"), ""); code != http.StatusUnauthorized || doorErrType(t, out) != want {
			t.Errorf("GET with %s = %d %s, want 401 %s", name, code, out, want)
		}
		if code, out := answer(withHdr(hdr, "Content-Type", "application/json", "Origin", doorOrigin), good); code != http.StatusUnauthorized || doorErrType(t, out) != want {
			t.Errorf("answer with %s = %d %s, want 401 %s", name, code, out, want)
		}
	}
	// The device credential in its header form is accepted.
	if code, out, _ := e.do("GET", "/approvals", map[string]string{GrantHeaderName: doorDeviceCook, "Accept": "application/json"}, ""); code != http.StatusOK {
		t.Errorf("header-form device credential = %d %s", code, out)
	}
	if g, _ := b.Get(h.ID); g.State != approval.StateHeld {
		t.Fatalf("a refusal changed the hold: %s", g.State)
	}
	// A device revoked after it loaded the card cannot answer.
	if _, err := e.s.shareLinks.Revoke(door.LinkID); err != nil {
		t.Fatal(err)
	}
	if code, out := answer(jsonSameOrigin, good); code != http.StatusUnauthorized {
		t.Errorf("revoked device = %d %s", code, out)
	}
	if g, _ := b.Get(h.ID); g.State != approval.StateHeld {
		t.Fatalf("a revoked device changed the hold: %s", g.State)
	}
}

// approval.native off: the public paths do not exist (the listener's own
// "not found"), and the loopback routes are unchanged.
func TestApprovalPublic_OffWhenApprovalNativeOff(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	if e.s.ApprovalBroker() != nil || e.s.approvalPublicHandler() != nil {
		t.Fatal("approval surface exists with approval.native off")
	}
	cookie := doorCookie(doorDeviceCook)
	for _, c := range []struct{ method, path string }{
		{"GET", "/approvals"}, {"GET", "/approvals/ap-0a1b2c"}, {"POST", "/approvals/ap-0a1b2c/answer"},
	} {
		code, body, _ := e.do(c.method, c.path, withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin), "{}")
		if code != http.StatusNotFound || body != "not found" {
			t.Errorf("%s %s with approval.native off = %d %q, want the listener's 404", c.method, c.path, code, body)
		}
	}
}

// The loopback routes still answer, on the same broker and the same device
// rule, while the public page is on.
func TestApprovalPublic_LoopbackRoutesUnchanged(t *testing.T) {
	e := newApprovalDoorEnv(t)
	h, err := e.s.ApprovalBroker().Raise(json.RawMessage(approvalSampleParam))
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(e.s.Handler())
	t.Cleanup(api.Close)
	req, _ := http.NewRequest("GET", api.URL+"/v1/approvals/"+string(h.ID), nil)
	req.Header.Set(GrantHeaderName, doorDeviceCook)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	if resp.StatusCode != http.StatusOK || c["hold_id"] != string(h.ID) || c["csrf"] == "" {
		t.Fatalf("loopback card = %d %s", resp.StatusCode, raw)
	}
	body := `{"content_hash":"` + h.ContentHash + `","option_id":"deny","csrf":"` + c["csrf"].(string) + `"}`
	req, _ = http.NewRequest("POST", api.URL+"/v1/approvals/"+string(h.ID)+"/answer", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(GrantHeaderName, doorDeviceCook)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback answer = %d", resp.StatusCode)
	}
	if !isApprovalPublicPath("/approvals") || !isApprovalPublicPath("/approvals/ap-0a1b2c") || !isApprovalPublicPath("/approvals/ap-0a1b2c/answer") ||
		isApprovalPublicPath("/approvals/") || isApprovalPublicPath("/approvals/ap-0A1B2C") || isApprovalPublicPath("/approvals/ap-0a1b2c/answer/x") ||
		isApprovalPublicPath("/approvals/../v1/approvals/pending") {
		t.Fatal("isApprovalPublicPath allowlist")
	}
}
