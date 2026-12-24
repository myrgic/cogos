package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/acprpc"
	"github.com/myrgic/cogos/internal/acprpc/acpfake"
	"github.com/myrgic/cogos/internal/approval"
)

// Synthetic and in-process: an httptest kernel, device credentials imported
// into the share-link store, and an in-process acpfake agent.

const (
	approvalOwnerToken  = "approval-owner-device"
	approvalOtherToken  = "approval-other-person-device"
	approvalGuestToken  = "approval-owner-guest-role-device"
	approvalShareToken  = "approval-room-share-link"
	approvalMirrorToken = "approval-owner-device-imported-under-a-grant"
	approvalSampleParam = `{"sessionId":"sess-1","toolCall":{"toolCallId":"tc-1","title":"write file"},` +
		`"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]}`
)

type approvalEnv struct {
	srv    *Server
	ts     *httptest.Server
	root   string
	owner  *ShareLink // a configured root (approval.root_devices)
	other  *ShareLink
	guest  *ShareLink
	mirror *ShareLink // owner-shaped, imported under a grant: not trusted
}

func newApprovalEnv(t *testing.T, on bool) *approvalEnv {
	t.Helper()
	return newApprovalEnvWith(t, on, nil)
}

// newApprovalEnvWith runs pre on the workspace root before the server boots.
func newApprovalEnvWith(t *testing.T, on bool, pre func(root string)) *approvalEnv {
	t.Helper()
	return newApprovalEnvCfg(t, on, pre, nil)
}

// newApprovalEnvCfg also lets the caller change the config before boot.
func newApprovalEnvCfg(t *testing.T, on bool, pre func(root string), mut func(*Config)) *approvalEnv {
	t.Helper()
	root := makeWorkspace(t)
	if pre != nil {
		pre(root)
	}
	cfg := makeConfig(t, root)
	cfg.WriteRouteGrantAuthDisabled = false
	cfg.ApprovalNative = on
	if mut != nil {
		mut(cfg)
	}
	srv := NewServer(cfg, makeNucleus("Test", "unit-tester"), NewProcess(cfg, makeNucleus("Test", "unit-tester")))
	e := &approvalEnv{srv: srv, root: root}
	imp := func(token string, in ShareLinkImport) *ShareLink {
		in.IntegrityHash = sha256Hex(token)
		if len(in.Scope) == 0 {
			in.Scope = []string{"stage:device"}
		}
		l, err := srv.shareLinks.Import(in, "")
		if err != nil {
			t.Fatalf("import %s: %v", token, err)
		}
		return l
	}
	e.owner = imp(approvalOwnerToken, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/owner", Actor: oauthActor, Role: "owner",
		Scope: append([]string(nil), defaultDeviceLinkScope...)})
	e.other = imp(approvalOtherToken, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/other", Actor: "vroku", Role: "owner"})
	e.guest = imp(approvalGuestToken, ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/guest", Actor: oauthActor, Role: "guest"})
	imp(approvalShareToken, ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/r1", Actor: oauthActor, Role: "owner", Room: "r1", Scope: []string{"stage:room"}})
	in := ShareLinkImport{Kind: ShareLinkKindDevice, Surface: "stage/device/mirror", Actor: oauthActor, Role: "owner",
		Scope: []string{"stage:device", ScopePairingApprove, ScopeApprovalAnswer}, IntegrityHash: sha256Hex(approvalMirrorToken)}
	var err error
	if e.mirror, err = srv.shareLinks.Import(in, "grant-stage-mirror"); err != nil {
		t.Fatal(err)
	}
	srv.cfg.ApprovalRootDevices = []string{e.owner.LinkID}
	if on {
		// The refusal tests send far more answers than a person would.
		srv.approvalState().lim = newOAuthConsentLimiter(10000, time.Minute)
	}
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *approvalEnv) call(t *testing.T, method, path, cred string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Sec-Fetch-Site", "same-origin") // what the page's own fetch sends
	}
	if cred != "" {
		req.Header.Set(GrantHeaderName, cred)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"_raw": string(raw)}
	}
	return resp.StatusCode, out
}

// csrfFor mints a page token for (id, hash, link) as the card would.
func (e *approvalEnv) csrfFor(id approval.HoldID, hash string, l *ShareLink) string {
	st := e.srv.approvalState()
	return st.csrf(id, hash, l.LinkID, st.now().Add(approvalCSRFTTL))
}

func errCode(m map[string]any) string {
	if s, ok := m["error"].(string); ok {
		return s
	}
	if e, ok := m["error"].(map[string]any); ok {
		if s, ok := e["type"].(string); ok {
			return s
		}
		if s, ok := e["code"].(string); ok {
			return s
		}
	}
	return ""
}

func errMessage(m map[string]any) string {
	if e, ok := m["error"].(map[string]any); ok {
		s, _ := e["message"].(string)
		return s
	}
	return ""
}

func (e *approvalEnv) raise(t *testing.T) approval.Hold {
	t.Helper()
	h, err := e.srv.ApprovalBroker().Raise(json.RawMessage(approvalSampleParam))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (e *approvalEnv) card(t *testing.T, id approval.HoldID) map[string]any {
	t.Helper()
	code, c := e.call(t, "GET", "/v1/approvals/"+string(id), approvalOwnerToken, nil)
	if code != http.StatusOK {
		t.Fatalf("card %s = %d %v", id, code, c)
	}
	return c
}

func (e *approvalEnv) answer(t *testing.T, cred string, id approval.HoldID, hash, opt, csrf string) (int, map[string]any) {
	t.Helper()
	return e.call(t, "POST", "/v1/approvals/"+string(id)+"/answer", cred,
		map[string]string{"content_hash": hash, "option_id": opt, "csrf": csrf})
}

// ledgerEvents reads the approval ledger bucket.
func (e *approvalEnv) ledgerEvents(t *testing.T) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join(e.root, ".cog", "ledger", ApprovalLedgerBucket, "events.jsonl"))
	if err != nil {
		t.Fatalf("approval ledger: %v", err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var env EventEnvelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.HashedPayload.Type != approvalEventType {
			t.Fatalf("event type %q", env.HashedPayload.Type)
		}
		out = append(out, env.HashedPayload.Data)
	}
	return out
}

func TestApprovalNative_OffByDefault(t *testing.T) {
	var cfg Config
	if cfg.ApprovalNative {
		t.Fatal("zero config has approval.native on")
	}
	applyApprovalSection(&cfg, &approvalConfigSection{})
	if cfg.ApprovalNative {
		t.Fatal("an approval block without native turned it on")
	}
	applyApprovalSection(&cfg, &approvalConfigSection{Native: true})
	if !cfg.ApprovalNative {
		t.Fatal("native: true did not reach the config")
	}
	e := newApprovalEnv(t, false)
	if e.srv.ApprovalBroker() != nil {
		t.Fatal("a broker exists with the surface off")
	}
	admin := mintScopedTestGrant(t, e.srv, "approval-off-admin", ScopeAdmin)
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/approvals/pending"},
		{"GET", "/v1/approvals/ap-0a1b2c"},
		{"POST", "/v1/approvals/ap-0a1b2c/answer"},
	} {
		ctrl := strings.Replace(c.path, "/approvals/", "/never-existed/", 1)
		want, _ := e.call(t, c.method, ctrl, admin, "{}")
		if got, body := e.call(t, c.method, c.path, admin, "{}"); got != want {
			t.Errorf("%s %s with the surface off = %d %v, want %d like a path that never existed", c.method, c.path, got, body, want)
		}
		if got, _ := e.call(t, c.method, c.path, approvalOwnerToken, "{}"); got == http.StatusOK {
			t.Errorf("%s %s answered 200 with the surface off", c.method, c.path)
		}
	}
}

// approvalRecorder records the fake agent's session/update text.
type approvalRecorder struct {
	mu    sync.Mutex
	texts []string
}

func (r *approvalRecorder) HandleRequest(method string, _ json.RawMessage) (any, error) {
	return nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: method}
}

func (r *approvalRecorder) HandleNotification(_ string, params json.RawMessage) {
	var p struct {
		Update struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	_ = json.Unmarshal(params, &p)
	r.mu.Lock()
	r.texts = append(r.texts, p.Update.Content.Text)
	r.mu.Unlock()
}

func (r *approvalRecorder) joined() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.texts, "\n")
}

// The whole path: an ACP agent asks permission; the kernel holds it; the
// owner's paired device reads the card and answers; the agent receives
// Selected{OptionId} with the option chosen; the ledger holds the five fields.
func TestApprovalNative_OwnerDeviceResolvesFakeACPAgent(t *testing.T) {
	e := newApprovalEnv(t, true)
	ups := &approvalRecorder{}
	toAgentR, toAgentW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	acpfake.Serve(toAgentR, toClientW, false)
	conn := acprpc.NewConn(toClientR, toAgentW, &approval.ACPHandler{Broker: e.srv.ApprovalBroker(), Next: ups})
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

	var holds []any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		code, out := e.call(t, "GET", "/v1/approvals/pending", approvalOwnerToken, nil)
		if code != http.StatusOK {
			t.Fatalf("pending = %d %v", code, out)
		}
		if holds, _ = out["holds"].([]any); len(holds) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(holds) != 1 {
		t.Fatal("the agent's request never appeared on the owner's list")
	}
	id := approval.HoldID(holds[0].(map[string]any)["hold_id"].(string))
	c := e.card(t, id)
	hash, csrf := c["content_hash"].(string), c["csrf"].(string)
	if c["title"] != "write file" || c["session_id"] != ns.SessionID || len(c["options"].([]any)) != 2 || csrf == "" {
		t.Fatalf("card = %v", c)
	}
	// The card's content hash is the hash of the request it shows.
	reqRaw, _ := json.Marshal(c["request"])
	if _, sum, _ := approval.CanonicalRequest(reqRaw); sum != hash {
		t.Fatalf("card hash %s does not bind the shown request (%s)", hash, sum)
	}

	code, out := e.answer(t, approvalOwnerToken, id, hash, "allow", csrf)
	if code != http.StatusOK || out["outcome"] != "selected" || out["option_id"] != "allow" {
		t.Fatalf("answer = %d %v", code, out)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := ups.joined(); !strings.Contains(got, "permission:selected:allow") {
		t.Fatalf("agent saw %q, want permission:selected:allow", got)
	}
	// Single use.
	if code, out := e.answer(t, approvalOwnerToken, id, hash, "allow", csrf); code != http.StatusConflict || errCode(out) != string(approval.CodeConsumedHold) {
		t.Fatalf("second answer = %d %v", code, out)
	}

	evs := e.ledgerEvents(t)
	var sel map[string]any
	for _, ev := range evs {
		if ev["outcome"] == approval.OutcomeSelected {
			sel = ev
		}
	}
	if sel == nil || sel["hold_id"] != string(id) || sel["content_hash"] != hash || sel["option_id"] != "allow" ||
		sel["principal"] != "person:chaz/owner" || sel["source"] != string(approval.SourcePairedDevicePage) {
		t.Fatalf("ledger selected event = %v (all: %v)", sel, evs)
	}
	if last := evs[len(evs)-1]; last["outcome"] != approval.OutcomeRefused || last["code"] != string(approval.CodeConsumedHold) {
		t.Fatalf("the refused second answer is not in the ledger: %v", last)
	}
}

func TestApprovalNative_Refusals(t *testing.T) {
	e := newApprovalEnv(t, true)
	st := e.srv.approvalState()
	h := e.raise(t)
	c := e.card(t, h.ID)
	csrf := c["csrf"].(string)

	// Authentication: no credential, a non-device link, a revoked device.
	for _, tc := range []struct {
		name, cred string
		code       int
		err        string
	}{
		{"no credential", "", http.StatusUnauthorized, "missing_device_credential"},
		{"unknown credential", "not-a-device", http.StatusUnauthorized, "invalid_device_credential"},
		{"room share link", approvalShareToken, http.StatusForbidden, "not_a_paired_device"},
	} {
		for _, path := range []string{"/v1/approvals/pending", "/v1/approvals/" + string(h.ID)} {
			if code, out := e.call(t, "GET", path, tc.cred, nil); code != tc.code || errCode(out) != tc.err {
				t.Errorf("%s GET %s = %d %v", tc.name, path, code, out)
			}
		}
		if code, out := e.answer(t, tc.cred, h.ID, h.ContentHash, "allow", csrf); code != tc.code || errCode(out) != tc.err {
			t.Errorf("%s answer = %d %v", tc.name, code, out)
		}
	}
	// Another person's device, the owner's actor on a lesser role, and an
	// owner-shaped device imported under a grant (the H1 shape): none is the
	// owner's approval screen, so none sees the card or reaches the broker,
	// even with a valid token minted for it.
	for _, l := range []struct {
		tok  string
		link *ShareLink
	}{{approvalOtherToken, e.other}, {approvalGuestToken, e.guest}, {approvalMirrorToken, e.mirror}} {
		if code, out := e.call(t, "GET", "/v1/approvals/"+string(h.ID), l.tok, nil); code != http.StatusForbidden || errCode(out) != "device_not_approval_capable" {
			t.Errorf("%s card = %d %v", l.tok, code, out)
		}
		code, out := e.answer(t, l.tok, h.ID, h.ContentHash, "allow", e.csrfFor(h.ID, h.ContentHash, l.link))
		if code != http.StatusForbidden || errCode(out) != "device_not_approval_capable" {
			t.Errorf("%s answer = %d %v", l.tok, code, out)
		}
	}
	// Cross-site: no Origin and no Sec-Fetch-Site, a foreign Origin, a
	// cross-site fetch, a form body. Refused before the credential is read.
	for name, hdr := range map[string]map[string]string{
		"no origin headers": {},
		"foreign origin":    {"Origin": "https://evil.example"},
		"cross-site fetch":  {"Sec-Fetch-Site": "cross-site"},
		"form body":         {"Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded"},
	} {
		raw, _ := json.Marshal(map[string]string{"content_hash": h.ContentHash, "option_id": "allow", "csrf": csrf})
		req, _ := http.NewRequest("POST", e.ts.URL+"/v1/approvals/"+string(h.ID)+"/answer", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(GrantHeaderName, approvalOwnerToken)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s = %d, want 403 cross_site_refused", name, resp.StatusCode)
		}
	}
	// A token for another hold, another hash, another device, or an expired
	// one is refused.
	for name, tok := range map[string]string{
		"other hold":   e.csrfFor("ap-ffffff", h.ContentHash, e.owner),
		"other hash":   e.csrfFor(h.ID, "sha256:"+strings.Repeat("1", 64), e.owner),
		"other device": e.csrfFor(h.ID, h.ContentHash, e.mirror),
		"expired":      st.csrf(h.ID, h.ContentHash, e.owner.LinkID, time.Now().Add(-time.Second)),
		"far future":   st.csrf(h.ID, h.ContentHash, e.owner.LinkID, time.Now().Add(time.Hour)),
	} {
		if code, out := e.answer(t, approvalOwnerToken, h.ID, h.ContentHash, "allow", tok); code != http.StatusForbidden || errCode(out) != "csrf_mismatch" {
			t.Errorf("csrf %s = %d %v", name, code, out)
		}
	}
	// The principal and source are never read from the body.
	for _, extra := range []string{"principal", "source"} {
		body := map[string]string{"content_hash": h.ContentHash, "option_id": "allow", "csrf": csrf, extra: "person:chaz/owner"}
		if code, out := e.call(t, "POST", "/v1/approvals/"+string(h.ID)+"/answer", approvalOwnerToken, body); code != http.StatusBadRequest {
			t.Errorf("body with %s = %d %v", extra, code, out)
		}
	}
	// CSRF, hash, option.
	for _, tc := range []struct {
		name, hash, opt, csrf string
		code                  int
		err                   string
	}{
		{"missing csrf", h.ContentHash, "allow", "", http.StatusForbidden, "csrf_mismatch"},
		{"wrong csrf", h.ContentHash, "allow", strings.Repeat("0", 64), http.StatusForbidden, "csrf_mismatch"},
		{"hash mismatch", "sha256:" + strings.Repeat("0", 64), "allow", csrf, http.StatusConflict, string(approval.CodeHashMismatch)},
		{"option not offered", h.ContentHash, "allow_always", csrf, http.StatusBadRequest, string(approval.CodeOptionNotOffered)},
	} {
		if code, out := e.answer(t, approvalOwnerToken, h.ID, tc.hash, tc.opt, tc.csrf); code != tc.code || errCode(out) != tc.err {
			t.Errorf("%s = %d %v", tc.name, code, out)
		}
	}
	// Unknown hold (a CSRF for that id from this device, so the broker decides).
	if code, out := e.answer(t, approvalOwnerToken, "ap-ffffff", h.ContentHash, "allow", e.csrfFor("ap-ffffff", "", e.owner)); code != http.StatusNotFound || errCode(out) != string(approval.CodeUnknownHold) {
		t.Errorf("unknown hold = %d %v", code, out)
	}
	// An imported Python hold that died at the cutover says why.
	st.broker.LoadImported([]approval.ImportedHold{{ID: "ap-00dead", State: approval.StateExpired, DiedAtCutover: true, Line: approval.CutoverLine("ap-00dead")}})
	if code, out := e.answer(t, approvalOwnerToken, "ap-00dead", h.ContentHash, "allow", e.csrfFor("ap-00dead", "", e.owner)); code != http.StatusGone ||
		errCode(out) != string(approval.CodeExpiredHold) || !strings.Contains(errMessage(out), "died at the cutover") {
		t.Errorf("imported hold = %d %v", code, out)
	}
	// None of that touched the hold.
	if g, _ := st.broker.Get(h.ID); g.State != approval.StateHeld {
		t.Fatalf("state after refusals = %s", g.State)
	}
	// Expired (its turn went away): refused as expired.
	h2 := e.raise(t)
	csrf2 := e.card(t, h2.ID)["csrf"].(string)
	st.broker.Cancel(h2.ID)
	if code, out := e.answer(t, approvalOwnerToken, h2.ID, h2.ContentHash, "allow", csrf2); code != http.StatusGone || errCode(out) != string(approval.CodeExpiredHold) {
		t.Errorf("expired = %d %v", code, out)
	}
	// A device revoked after it fetched the card cannot answer.
	e.srv.shareLinks.mu.Lock()
	e.owner.ExpiresAt = time.Now().UTC().Add(-time.Hour)
	e.srv.shareLinks.mu.Unlock()
	if code, out := e.answer(t, approvalOwnerToken, h.ID, h.ContentHash, "allow", csrf); code != http.StatusUnauthorized {
		t.Errorf("expired device = %d %v", code, out)
	}
	if g, _ := st.broker.Get(h.ID); g.State != approval.StateHeld {
		t.Fatalf("a refused answer changed the hold: %s", g.State)
	}

	// Every broker refusal is in the ledger with the five fields.
	codes := map[string]bool{}
	for _, ev := range e.ledgerEvents(t) {
		if ev["outcome"] != approval.OutcomeRefused {
			continue
		}
		codes[ev["code"].(string)] = true
		for _, k := range []string{"hold_id", "content_hash", "option_id", "principal", "source"} {
			if _, ok := ev[k]; !ok {
				t.Errorf("refusal event without %s: %v", k, ev)
			}
		}
	}
	for _, c := range []approval.Code{approval.CodeHashMismatch, approval.CodeOptionNotOffered,
		approval.CodeUnknownHold, approval.CodeExpiredHold} {
		if !codes[string(c)] {
			t.Errorf("no ledgered refusal %s (have %v)", c, codes)
		}
	}
}

// No MCP tool a model can call produces an approval: no tool on any catalog
// is an approval tool, and the only code that builds an approval.Response
// with a human source is the page's POST handler.
func TestApprovalNative_NoModelCallableApprovalPath(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	approvalish := regexp.MustCompile(`(?i)approv|permission`)
	for _, set := range []*string{nil, strp(string(MCPToolSetStage))} {
		for _, tl := range listToolsAs(t, srv.URL, set) {
			if approvalish.MatchString(tl.Name) {
				t.Errorf("MCP tool %q (set %v) looks like an approval path", tl.Name, set)
			}
		}
	}
	for _, tl := range directOperatorTools(t, m) {
		if approvalish.MatchString(tl.Name) {
			t.Errorf("operator MCP tool %q looks like an approval path", tl.Name)
		}
	}

	// Source scan: outside internal/approval, only serve_approval_native.go
	// may build a Response, name the page's source, or call Answer. The one
	// other door is room autonomy (serve_approval_autonomy.go): it answers
	// only with the standing source, never the page's, and only it may name
	// the standing source.
	markers := []string{"approval.Response{", "SourcePairedDevicePage", ".Answer(approval.", "SourceStandingYOLO"}
	auto, err := os.ReadFile("serve_approval_autonomy.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(auto, []byte("SourcePairedDevicePage")) || bytes.Count(auto, []byte("approval.Response{")) != 1 ||
		!bytes.Contains(auto, []byte("Source: approval.SourceStandingYOLO, Standing: grant.ID")) {
		t.Errorf("serve_approval_autonomy.go must answer only with the standing source, once, naming its grant")
	}
	err = filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "approval" || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "serve_approval_native.go" ||
			filepath.Base(path) == "serve_approval_autonomy.go" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, mk := range markers {
			if bytes.Contains(raw, []byte(mk)) {
				t.Errorf("%s contains %q: only the owner's page may produce an approval", path, mk)
			}
		}
		if strings.HasPrefix(filepath.Base(path), "mcp_") && bytes.Contains(raw, []byte(`"github.com/myrgic/cogos/internal/approval"`)) {
			t.Errorf("%s (an MCP file) imports the approval package", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Imported Python holds left by the stage importer are loaded at boot: an
// answer naming one gets its cutover line, not unknown_hold.
func TestApprovalNative_ImportedHoldsLoadedAtBoot(t *testing.T) {
	raw := []byte(`{"holds": {"ap-0d0d0d": {"id": "ap-0d0d0d", "class": "relay-ok", "state": "held"},
		"ap-0c0c0c": {"id": "ap-0c0c0c", "class": "confirm", "state": "consumed"}}}`)
	hs, err := approval.ImportPythonHolds(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newApprovalEnvWith(t, true, func(root string) {
		if err := approval.WriteImportedHolds(root, hs); err != nil {
			t.Fatal(err)
		}
	})
	code, out := e.answer(t, approvalOwnerToken, "ap-0d0d0d", "sha256:x", "allow", e.csrfFor("ap-0d0d0d", "", e.owner))
	if code != http.StatusGone || errCode(out) != string(approval.CodeExpiredHold) || errMessage(out) != approval.CutoverLine("ap-0d0d0d") {
		t.Fatalf("answer to a died-at-cutover hold = %d %v", code, out)
	}
	code, out = e.answer(t, approvalOwnerToken, "ap-0c0c0c", "sha256:x", "allow", e.csrfFor("ap-0c0c0c", "", e.owner))
	if code != http.StatusGone || !strings.Contains(errMessage(out), "Python Stage request (consumed)") {
		t.Fatalf("answer to an imported consumed hold = %d %v", code, out)
	}
	// They are data, not work: never on the owner's pending list.
	if code, out := e.call(t, "GET", "/v1/approvals/pending", approvalOwnerToken, nil); code != http.StatusOK || len(out["holds"].([]any)) != 0 {
		t.Fatalf("pending = %d %v", code, out)
	}
	// With the surface off nothing is loaded (and no broker exists).
	if off := newApprovalEnvWith(t, false, func(root string) { _ = approval.WriteImportedHolds(root, hs) }); off.srv.ApprovalBroker() != nil {
		t.Fatal("a broker with the surface off")
	}
}
