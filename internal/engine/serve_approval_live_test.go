package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/approval"
)

// The live approval list (Dec 17): the JSON list carries each hold's own
// answer token, who asks, what is asked and the kernel's clock, so the page
// answers inline; the HTML list runs one nonce'd script.
func TestApprovalPublic_LiveListAnswersInline(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	ups, done := parkFakePermission(t, b)
	h := b.Pending()[0]
	cookie := doorCookie(doorDeviceCook)

	code, page, hdr := e.do("GET", "/approvals", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("list page = %d %s", code, page)
	}
	csp := hdr.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'nonce-") || !strings.Contains(csp, "connect-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("list CSP = %q", csp)
	}
	if !strings.Contains(page, `<script nonce="`) || !strings.Contains(page, `"Approve"`) || !strings.Contains(page, `"Deny"`) ||
		strings.Contains(page, "innerHTML") {
		t.Fatalf("list page script missing or unsafe")
	}
	// Without the script, the page still links the hold.
	if !strings.Contains(page, `href="/approvals/`+string(h.ID)+`"`) {
		t.Fatalf("list page lacks the fallback link")
	}

	code, raw, _ := e.do("GET", "/approvals", withHdr(cookie, "Accept", "application/json"), "")
	if code != http.StatusOK {
		t.Fatalf("list JSON = %d %s", code, raw)
	}
	var list struct {
		Holds       []approvalCard `json:"holds"`
		NowUnix     int64          `json:"now_unix"`
		WaitSeconds int64          `json:"wait_seconds"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list.Holds) != 1 {
		t.Fatalf("list JSON = %s (%v)", raw, err)
	}
	c := list.Holds[0]
	if c.CSRF == "" || c.ExpiresUnix != h.ExpiresAt.Unix() || list.NowUnix == 0 || list.WaitSeconds != 300 {
		t.Fatalf("card = %+v, now %d, wait %d", c, list.NowUnix, list.WaitSeconds)
	}
	if got := h.ExpiresAt.Sub(h.CreatedAt); got != 5*time.Minute {
		t.Fatalf("hold waits %v, want the 5 minute default", got)
	}

	// The list's own token answers the hold: no trip to the card page.
	body := `{"content_hash":"` + c.ContentHash + `","option_id":"allow","csrf":"` + c.CSRF + `"}`
	code, out, _ := e.do("POST", "/approvals/"+c.HoldID+"/answer",
		withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin), body)
	if code != http.StatusOK || !strings.Contains(out, `"outcome":"selected"`) {
		t.Fatalf("inline answer = %d %s", code, out)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ups.joined(), "permission:selected:allow") {
		t.Fatalf("agent saw %q", ups.joined())
	}
	// Answered, it leaves the list.
	_, raw, _ = e.do("GET", "/approvals", withHdr(cookie, "Accept", "application/json"), "")
	if strings.Contains(raw, c.HoldID) {
		t.Fatalf("answered hold still listed: %s", raw)
	}
}

// A token from the list is bound to its own hold: it does not answer another.
func TestApprovalPublic_ListTokenBoundToItsHold(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	parkFakePermission(t, b)
	other, err := b.Raise(json.RawMessage(`{"sessionId":"s-2","toolCall":{"toolCallId":"tc-9","title":"run"},` +
		`"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cookie := doorCookie(doorDeviceCook)
	_, raw, _ := e.do("GET", "/approvals", withHdr(cookie, "Accept", "application/json"), "")
	var list struct {
		Holds []approvalCard `json:"holds"`
	}
	_ = json.Unmarshal([]byte(raw), &list)
	var first approvalCard
	for _, c := range list.Holds {
		if c.HoldID != string(other.ID) {
			first = c
		}
	}
	body := `{"content_hash":"` + other.ContentHash + `","option_id":"allow","csrf":"` + first.CSRF + `"}`
	code, out, _ := e.do("POST", "/approvals/"+string(other.ID)+"/answer",
		withHdr(cookie, "Content-Type", "application/json", "Origin", doorOrigin), body)
	if code != http.StatusForbidden || doorErrType(t, out) != "csrf_mismatch" {
		t.Fatalf("cross-hold token = %d %s", code, out)
	}
	if hh, _ := b.Get(other.ID); hh.State != approval.StateHeld {
		t.Fatalf("other hold state = %s", hh.State)
	}
}

func TestParseApprovalWait(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": 0, "5m": 5 * time.Minute, "10m": 10 * time.Minute, "nonsense": 0, "-1m": 0,
		"5s": ApprovalWaitMin, "72h": ApprovalWaitMax,
	} {
		if got := parseApprovalWait(in); got != want {
			t.Errorf("parseApprovalWait(%q) = %v, want %v", in, got, want)
		}
	}
	if approval.DefaultTTL != 5*time.Minute {
		t.Fatalf("DefaultTTL = %v", approval.DefaultTTL)
	}
	var c HermesACPDriverConfig
	c.defaults()
	if c.PermissionTimeout != approval.DefaultTTL {
		t.Fatalf("PermissionTimeout default = %v", c.PermissionTimeout)
	}
	cfg := &Config{}
	applyApprovalSection(cfg, &approvalConfigSection{Native: true, Wait: "7m"})
	if cfg.ApprovalWait != 7*time.Minute {
		t.Fatalf("approval.wait = %v", cfg.ApprovalWait)
	}
	if (&Server{cfg: cfg}).approvalWait() != 7*time.Minute || (&Server{cfg: &Config{}}).approvalWait() != approval.DefaultTTL {
		t.Fatal("approvalWait")
	}
}

func TestApprovalSummaryOf(t *testing.T) {
	s := approvalSummaryOf(json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"t","title":"Run","kind":"execute",` +
		`"rawInput":{"command":"git push origin main\u0007"},"locations":[{"path":"/w/a.go"}],` +
		`"content":[{"type":"diff","path":"/w/b.go","newText":"package b"}]},"options":[]}`))
	if s == nil || s.Kind != "execute" || s.Command != "git push origin main" ||
		strings.Join(s.Paths, ",") != "/w/a.go,/w/b.go" || s.Preview != "package b" {
		t.Fatalf("summary = %+v", s)
	}
	if approvalSummaryOf(json.RawMessage(`not json`)) != nil || approvalSummaryOf(json.RawMessage(`{"toolCall":{}}`)) != nil {
		t.Fatal("empty summary should be nil")
	}
	if got := approvalClip(strings.Repeat("x", 700), 600); len([]rune(got)) != 601 {
		t.Fatalf("clip = %d runes", len([]rune(got)))
	}
	if got := approvalClip("rm a\u202Egnp.txt\u200B", 600); got != "rm a\uFFFDgnp.txt\uFFFD" {
		t.Fatalf("clip kept an invisible control: %q", got)
	}
}
