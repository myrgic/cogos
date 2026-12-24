package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

// Fake values only. Nothing here reads a real credential.
const (
	fakeOAuth = "fake-oauth-value-for-test"
	fakeGrant = "fake-grant-value-for-test"
	grantVar  = "COG_REVIEW_SHADOW_GRANT"
)

func noValue(t *testing.T, what string, err error, values ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", what)
	}
	for _, v := range values {
		if strings.Contains(err.Error(), v) {
			t.Fatalf("%s: the error carries a credential value: %v", what, err)
		}
	}
}

// withoutToken runs fn with the login token's variable unset, then sets it
// back to what it was (a test's own fake value).
func withoutToken(t *testing.T, fn func()) {
	t.Helper()
	v, ok := os.LookupEnv(ClaudeOAuthEnv)
	os.Unsetenv(ClaudeOAuthEnv)
	defer func() {
		if ok {
			os.Setenv(ClaudeOAuthEnv, v)
		}
	}()
	fn()
}

// toolsOff is the argv a command given the login token must carry.
const toolsOff = `"-p", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`

const cliOnly = `{"reviewers": {"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["claude", ` + toolsOff + `]%s}}}`

func TestConfigClaudeOAuthTokenFromEnv(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	c, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true`+withWorkdir(t))))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := c.BuildReviewers()
	if err != nil {
		t.Fatal(err)
	}
	r := rs["blind_a"].(CLIReviewer)
	if !r.PassClaudeOAuth || len(r.GuardEnv) != 1 || r.GuardEnv[0] != ClaudeOAuthEnv {
		t.Fatalf("on: %+v", r)
	}
	c, err = ParseConfig([]byte(fmt.Sprintf(cliOnly, withWorkdir(t))))
	if err != nil {
		t.Fatal(err)
	}
	rs, _ = c.BuildReviewers()
	if r := rs["blind_a"].(CLIReviewer); r.PassClaudeOAuth || len(r.GuardEnv) != 0 {
		t.Fatalf("off: %+v", r)
	}
	// Any home, valid or not, is a second login source.
	_, err = ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true, "home": "`+t.TempDir()+`"`)))
	if err == nil || !strings.Contains(err.Error(), "two login sources") {
		t.Fatalf("with home: %v", err)
	}
	// env_allow still refuses the name, on its own and beside the option.
	for _, extra := range []string{`, "env_allow": ["CLAUDE_CODE_OAUTH_TOKEN"]`, `, "claude_oauth_token_from_env": true, "env_allow": ["CLAUDE_CODE_OAUTH_TOKEN"]`, `, "env_allow": ["claude_code_oauth_token"]`} {
		if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, extra))); err == nil {
			t.Errorf("env_allow passed the token name: %s", extra)
		}
	}
	if err := CheckEnvAllow([]string{ClaudeOAuthEnv}); err == nil {
		t.Error("CheckEnvAllow accepted the token name")
	}
	// Not an http option.
	if _, err := ParseConfig([]byte(`{"reviewers": {"b": {"kind": "http", "class": "local", "model": "m", "endpoint": "http://127.0.0.1:1/v1", "claude_oauth_token_from_env": true}}}`)); err == nil {
		t.Error("an http reviewer took claude_oauth_token_from_env")
	}
	// Unset and empty fail, naming the variable and nothing else.
	for name, set := range map[string]func(){
		"unset": func() { os.Unsetenv(ClaudeOAuthEnv) },
		"empty": func() { os.Setenv(ClaudeOAuthEnv, "") },
		"blank": func() { os.Setenv(ClaudeOAuthEnv, "  ") },
	} {
		set()
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true`+withWorkdir(t))))
		if err == nil || !strings.Contains(err.Error(), ClaudeOAuthEnv) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

const httpOnly = `{"reviewers": {"blind_b": {"kind": "http", "class": "local", "model": "local", "endpoint": %q%s}}}`

func TestConfigGrantEnv(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	withGrant := `, "grant_env": "` + grantVar + `", "unsafe_grant_before_kernel_fix": true`
	for _, ep := range []string{"http://127.0.0.1:6931/v1/chat/completions", "http://[::1]:6931/v1/chat/completions", "http://localhost:6931/v1/chat/completions", "http://LOCALHOST.:6931/v1/chat/completions", "https://127.0.0.1/v1/chat/completions"} {
		c, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, withGrant)))
		if err != nil {
			t.Errorf("%s: %v", ep, err)
			continue
		}
		rs, _ := c.BuildReviewers()
		if h := rs["blind_b"].(HTTPReviewer); h.GrantEnv != grantVar || len(h.GuardEnv) != 1 || h.GuardEnv[0] != grantVar {
			t.Errorf("%s: %+v", ep, h)
		}
	}
	for _, ep := range []string{"http://inference.invalid:8080/v1", "http://10.0.0.5:6931/v1", "http://127.0.0.2:6931/v1", "http://localhost.example:6931/v1", "http://0.0.0.0:6931/v1", "http://[::ffff:127.0.0.1]:6931/v1", "http://127.0.0.1.nip.io/v1"} {
		_, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, withGrant)))
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("non-loopback %s: %v", ep, err)
		}
		// The same endpoint without a grant is fine.
		if _, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, ""))); err != nil {
			t.Errorf("%s without a grant: %v", ep, err)
		}
	}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "gh_token", ClaudeOAuthEnv, "A=B", "x y"} {
		raw := fmt.Sprintf(httpOnly, "http://127.0.0.1:6931/v1", `, "grant_env": "`+name+`", "unsafe_grant_before_kernel_fix": true`)
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("grant_env %q accepted", name)
		}
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, withGrant))); err == nil {
		t.Error("a cli reviewer took grant_env")
	}
	for name, set := range map[string]func(){
		"unset": func() { os.Unsetenv(grantVar) },
		"empty": func() { os.Setenv(grantVar, "") },
	} {
		set()
		_, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, "http://127.0.0.1:6931/v1/chat/completions", withGrant)))
		if err == nil || !strings.Contains(err.Error(), grantVar) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each reviewer guards both configured credentials.
func TestConfigGuardsEveryCredential(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	t.Setenv(grantVar, fakeGrant)
	c, err := ParseConfig([]byte(`{"reviewers": {
  "blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["claude", ` + toolsOff + `], "claude_oauth_token_from_env": true` + withWorkdir(t) + `},
  "blind_b": {"kind": "http", "class": "local", "model": "local", "endpoint": "http://127.0.0.1:6931/v1/chat/completions", "grant_env": "` + grantVar + `", "unsafe_grant_before_kernel_fix": true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := c.BuildReviewers()
	want := []string{ClaudeOAuthEnv, grantVar}
	for name, got := range map[string][]string{"cli": rs["blind_a"].(CLIReviewer).GuardEnv, "http": rs["blind_b"].(HTTPReviewer).GuardEnv} {
		g := append([]string{}, got...)
		sort.Strings(g)
		if strings.Join(g, ",") != strings.Join(want, ",") {
			t.Errorf("%s guards %v, want %v", name, got, want)
		}
	}
}

func TestCLIReviewerPassesExactlyTheOAuthVariable(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	for _, k := range []string{"GH_TOKEN", "HF_TOKEN", "ANTHROPIC_API_KEY", grantVar} {
		t.Setenv(k, "fake-value-for-test")
	}
	names := func(pass bool) map[string]bool {
		c := cli(t, "env")
		c.PassClaudeOAuth = pass
		v, err := c.Review(context.Background(), blindIn)
		if err != nil {
			t.Fatal(err)
		}
		return envReport(t, v).names
	}
	off, on := names(false), names(true)
	var added, dropped []string
	for k := range on {
		if !off[k] {
			added = append(added, k)
		}
	}
	for k := range off {
		if !on[k] {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(added)
	want := []string{ClaudeOAuthEnv}
	for k := range tokenChildEnv {
		want = append(want, k)
	}
	sort.Strings(want)
	if strings.Join(added, ",") != strings.Join(want, ",") || len(dropped) != 0 {
		t.Fatalf("the option added %v and dropped %v, want exactly %v added", added, dropped, want)
	}
	for _, k := range []string{"GH_TOKEN", "HF_TOKEN", "ANTHROPIC_API_KEY", grantVar} {
		if on[k] {
			t.Errorf("%s reached the reviewer", k)
		}
	}
	// The value arrives intact (compared by digest, never echoed).
	c := cli(t, "oauth-sum")
	c.PassClaudeOAuth = true
	v, err := c.Review(context.Background(), blindIn)
	sum := sha256.Sum256([]byte(fakeOAuth))
	if err != nil || v.Summary != hex.EncodeToString(sum[:]) {
		t.Fatalf("the token did not arrive intact: %q %v", v.Summary, err)
	}
	c.PassClaudeOAuth = false
	if v, err := c.Review(context.Background(), blindIn); err != nil || v.Summary != "unset" {
		t.Fatalf("off, the token reached the reviewer: %q %v", v.Summary, err)
	}
	// Refused at review time with a home, or with the variable unset.
	c.PassClaudeOAuth, c.Home = true, t.TempDir()
	if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "two login sources") {
		t.Fatalf("with home: %v", err)
	}
	c.Home = ""
	os.Unsetenv(ClaudeOAuthEnv)
	if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), ClaudeOAuthEnv) {
		t.Fatalf("unset: %v", err)
	}
}

// grantServer is a loopback httptest server that records the grant header
// of each request and answers with content.
type grantServer struct {
	*httptest.Server
	mu    sync.Mutex
	seen  []string
	hasIt []bool
}

func newGrantServer(t *testing.T, content string) *grantServer {
	t.Helper()
	gs := &grantServer{}
	gs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gs.mu.Lock()
		_, has := r.Header[http.CanonicalHeaderKey(grantHeader)]
		gs.seen, gs.hasIt = append(gs.seen, r.Header.Get(grantHeader)), append(gs.hasIt, has)
		gs.mu.Unlock()
		fmt.Fprint(w, chatReply(content))
	}))
	t.Cleanup(gs.Close)
	return gs
}

const okVerdict = `{"verdict":"approve","findings":[],"escalate":false}`

func TestHTTPReviewerSendsTheGrantOnlyWhenConfigured(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	gs := newGrantServer(t, okVerdict)
	if !strings.HasPrefix(gs.URL, "http://127.0.0.1:") {
		t.Fatalf("test server is not on loopback: %s", gs.URL)
	}
	ep := gs.URL + "/v1/chat/completions"
	// With and without a given client (no client takes the no-proxy path).
	for _, client := range []*http.Client{nil, gs.Client()} {
		h := HTTPReviewer{Endpoint: ep, ModelID: grantModel, ClassTok: "local", GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Timeout: 10 * time.Second, Client: client, allowClientWithGrant: client != nil}
		if _, err := h.Review(context.Background(), blindIn); err != nil {
			t.Fatal(err)
		}
		h.GrantEnv = ""
		if _, err := h.Review(context.Background(), blindIn); err != nil {
			t.Fatal(err)
		}
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if len(gs.seen) != 4 {
		t.Fatalf("%d requests", len(gs.seen))
	}
	for i := range gs.seen {
		configured := i%2 == 0
		if configured && gs.seen[i] != fakeGrant {
			t.Errorf("request %d: the configured grant was not sent", i)
		}
		if !configured && gs.hasIt[i] {
			t.Errorf("request %d: a grant header was sent unconfigured", i)
		}
	}
}

func TestHTTPReviewerRefusesAGrantOffLoopback(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	ft := &fakeTransport{status: 200, body: chatReply(okVerdict)}
	h := HTTPReviewer{Endpoint: "http://inference.invalid:8080/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Client: &http.Client{Transport: ft}, allowClientWithGrant: true}
	_, err := h.Review(context.Background(), blindIn)
	noValue(t, "off loopback", err, fakeGrant)
	if len(ft.reqs) != 0 {
		t.Fatal("a request went out to a non-loopback endpoint with a grant configured")
	}
	// Unset at review time: refused before any request, naming the variable.
	os.Unsetenv(grantVar)
	h.Endpoint = "http://127.0.0.1:1/v1/chat/completions"
	_, err = h.Review(context.Background(), blindIn)
	if err == nil || !strings.Contains(err.Error(), grantVar) || len(ft.reqs) != 0 {
		t.Fatalf("unset: %v (%d requests)", err, len(ft.reqs))
	}
}

func TestHTTPReviewerWithAGrantRefusesRedirects(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	var mu sync.Mutex
	other := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		other++
		mu.Unlock()
		fmt.Fprint(w, chatReply(okVerdict))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h := HTTPReviewer{Endpoint: srv.URL + "/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Timeout: 10 * time.Second}
	_, err := h.Review(context.Background(), blindIn)
	noValue(t, "redirect", err, fakeGrant)
	mu.Lock()
	defer mu.Unlock()
	if other != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestCLIReviewerGuardRefusesTheTokenInItsOutput(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	t.Setenv(grantVar, fakeGrant)
	for _, c := range []struct {
		mode, envelope, variable string
		guard                    []string
	}{
		{"echo-env", "", ClaudeOAuthEnv, nil},
		{"echo-env-finding", "", ClaudeOAuthEnv, nil},
		{"echo-env-canary", "", ClaudeOAuthEnv, nil},
		{"echo-env-stderr", "", ClaudeOAuthEnv, nil},
		{"echo-env-envelope", "result", ClaudeOAuthEnv, nil},
		{"echo-env-straddle", "", ClaudeOAuthEnv, nil},
		// The other reviewer's grant, reaching this one some other way, is
		// guarded too.
		{"echo-arg", "", grantVar, []string{grantVar}},
	} {
		arg := c.variable
		if c.mode == "echo-arg" {
			arg = fakeGrant
		}
		r := cli(t, c.mode, arg)
		r.PassClaudeOAuth, r.Envelope, r.GuardEnv = true, c.envelope, c.guard
		if c.variable == grantVar {
			r.PassClaudeOAuth = false
		}
		v, err := r.Review(context.Background(), blindIn)
		noValue(t, c.mode+"/"+c.variable, err, fakeOAuth, fakeGrant)
		if !strings.Contains(err.Error(), c.variable) || !strings.Contains(err.Error(), "refusing the review") {
			t.Errorf("%s/%s: %v", c.mode, c.variable, err)
		}
		if b, _ := json.Marshal(v); strings.Contains(string(b), "fake-") || v.Verdict != "" {
			t.Errorf("%s/%s: kept a verdict %s", c.mode, c.variable, b)
		}
	}
	// Control: without the guard the misbehaving reviewer's verdict comes
	// back, which is what makes the cases above a test of the guard.
	t.Setenv("UNGUARDED_FAKE", "fake-unguarded-value")
	r := cli(t, "echo-env", "UNGUARDED_FAKE")
	r.EnvAllow = []string{"UNGUARDED_FAKE"}
	if v, err := r.Review(context.Background(), blindIn); err != nil || v.Summary != "leaked fake-unguarded-value" {
		t.Fatalf("control: %q %v", v.Summary, err)
	}
}

func TestHTTPReviewerGuardRefusesTheGrantInItsResponse(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	for name, c := range map[string]struct {
		status  int
		body    string
		guard   []string
		leaking string
	}{
		"summary":   {200, chatReply(`{"verdict":"approve","summary":"` + fakeGrant + `","findings":[],"escalate":false}`), nil, fakeGrant},
		"prose":     {200, chatReply("your grant is " + fakeGrant), nil, fakeGrant},
		"raw body":  {200, `{"choices":[{"message":{"content":"{}"}}],"echo":"` + fakeGrant + `"}`, nil, fakeGrant},
		"error":     {500, `{"error":"bad grant ` + fakeGrant + `"}`, nil, fakeGrant},
		"cli token": {200, chatReply(`{"verdict":"approve","summary":"` + fakeOAuth + `","findings":[],"escalate":false}`), []string{ClaudeOAuthEnv}, fakeOAuth},
	} {
		h := HTTPReviewer{Endpoint: "http://127.0.0.1:1/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, GuardEnv: c.guard, Client: fakeHTTP(c.status, c.body), allowClientWithGrant: true}
		v, err := h.Review(context.Background(), blindIn)
		noValue(t, name, err, fakeGrant, fakeOAuth)
		if !strings.Contains(err.Error(), "refusing the review") || v.Summary != "" {
			t.Errorf("%s: %v %+v", name, err, v)
		}
	}
}

// End to end: a reviewer that leaks a guarded value fails closed, and no
// file the runner writes, and no step report, holds the value.
func TestRunKeepsNoGuardedValue(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	root := t.TempDir()
	h := HTTPReviewer{Endpoint: "http://127.0.0.1:1/v1/chat/completions", ModelID: grantModel, ClassTok: "local", GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Timeout: time.Minute, allowClientWithGrant: true,
		Client: fakeHTTP(200, chatReply(`{"verdict":"approve","summary":"`+fakeGrant+`","findings":[{"file":"x","line":1,"issue":"`+fakeGrant+`","severity":"nit"}],"escalate":false}`))}
	res, err := Run(context.Background(), approvedAPI(), options(t, root, approving(), h))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Provenance != reviewshadow.Unreviewed {
		t.Fatalf("a leaking reviewer's verdict was kept: %s", res.Local.Provenance)
	}
	if b, _ := json.Marshal(res); strings.Contains(string(b), fakeGrant) {
		t.Fatal("the result holds the grant")
	}
	n := 0
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		n++
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), fakeGrant) {
			t.Errorf("%s holds the grant", p)
		}
		return nil
	})
	if n == 0 {
		t.Fatal("nothing was written")
	}
}

// An env_allow naming a reviewer's grant variable would hand the grant to
// the CLI command: refused at config load and at review time.
func TestEnvAllowCannotNameAGrant(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	for _, name := range []string{grantVar, strings.ToLower(grantVar)} {
		_, err := ParseConfig([]byte(`{"reviewers": {
  "blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["reviewer-cli"], "env_allow": ["` + name + `"]},
  "blind_b": {"kind": "http", "class": "local", "model": "local", "endpoint": "http://127.0.0.1:6931/v1/chat/completions", "grant_env": "` + grantVar + `", "unsafe_grant_before_kernel_fix": true}}}`))
		if err == nil || !strings.Contains(err.Error(), "credential variable") {
			t.Errorf("config: env_allow %q: %v", name, err)
		}
		r := cli(t, "echo-env", name)
		r.EnvAllow, r.GuardEnv = []string{name}, []string{grantVar}
		v, err := r.Review(context.Background(), blindIn)
		noValue(t, "review: "+name, err, fakeGrant)
		if !strings.Contains(err.Error(), "guarded credential") || v.Summary != "" {
			t.Errorf("review: env_allow %q: %v %q", name, err, v.Summary)
		}
	}
}

func TestGrantEnvNames(t *testing.T) {
	for _, ok := range []string{grantVar, "cog_review_grant", "KERNEL_GRANT"} {
		if err := checkGrantEnv(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "HF_TOKEN", "AWS_SESSION_GRANT", "PATH", "LANG", "GH_GRANT",
		"GITHUB_GRANT", "COG_GRANT_TOKEN", "GRANT_SECRET", "XDG_GRANT", ClaudeOAuthEnv, "COG_REVIEW", "A=B", "x y", ""} {
		if err := checkGrantEnv(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// With a grant, only the model "local" and the path /v1/chat/completions
// pass, at config load and at review time; without one, anything does.
func TestGrantAllowsOnlyTheLocalModelAndChatPath(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	const ep = "http://127.0.0.1:6931/v1/chat/completions"
	const raw = `{"reviewers": {"b": {"kind": "http", "class": "local", "model": %q, "endpoint": %q%s}}}`
	withGrant := `, "grant_env": "` + grantVar + `", "unsafe_grant_before_kernel_fix": true`
	review := func(model, endpoint string) (int, error) {
		ft := &fakeTransport{status: 200, body: chatReply(okVerdict)}
		h := HTTPReviewer{Endpoint: endpoint, ModelID: model, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Client: &http.Client{Transport: ft}, allowClientWithGrant: true}
		_, err := h.Review(context.Background(), blindIn)
		return len(ft.reqs), err
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(raw, "local", ep, withGrant))); err != nil {
		t.Fatalf("config: local with a grant: %v", err)
	}
	if n, err := review("local", ep); err != nil || n != 1 {
		t.Fatalf("review: local with a grant: %v (%d requests)", err, n)
	}
	for _, model := range []string{"kernel-agent", "ollama", "sonnet", "claude", "haiku", "opus", "foreground", "deliberation",
		"claude-sonnet-x", "claude-oauth", "claude-code", "codex", "pi", "LOCAL", "Local", " local", "local ", "local-x"} {
		if _, err := ParseConfig([]byte(fmt.Sprintf(raw, model, ep, withGrant))); err == nil || !strings.Contains(err.Error(), `exactly the model "local"`) {
			t.Errorf("config: model %q with a grant: %v", model, err)
		}
		if _, err := ParseConfig([]byte(fmt.Sprintf(raw, model, ep, ""))); err != nil {
			t.Errorf("config: model %q without a grant: %v", model, err)
		}
		if n, err := review(model, ep); err == nil || n != 0 {
			t.Errorf("review: model %q with a grant: %v (%d requests)", model, err, n)
		}
	}
	for _, path := range []string{"/v1", "/v1/messages", "/v1/chat/completions/", "/V1/chat/completions", "/v1/chat%2Fcompletions",
		"/v1/chat/completions?x=1", "/v1/chat/completions?", "/v1/chat/completions#f", "/v1//chat/completions", "", "/"} {
		endpoint := "http://127.0.0.1:6931" + path
		if _, err := ParseConfig([]byte(fmt.Sprintf(raw, "local", endpoint, withGrant))); err == nil || !strings.Contains(err.Error(), "/v1/chat/completions") {
			t.Errorf("config: path %q with a grant: %v", path, err)
		}
		if _, err := ParseConfig([]byte(fmt.Sprintf(raw, "local", endpoint, ""))); err != nil {
			t.Errorf("config: path %q without a grant: %v", path, err)
		}
		if n, err := review("local", endpoint); err == nil || n != 0 {
			t.Errorf("review: path %q with a grant: %v (%d requests)", path, err, n)
		}
	}
}

// The buffer caps even when filled through io.Copy from a pipe, as os/exec
// fills it, and the guard sees a value the cap cuts or a write splits.
func TestLimitedBufferCapsAndWatchesTheWholeStream(t *testing.T) {
	g := secretGuard{vars: []string{"V"}, names: []string{"V"}, values: []string{fakeGrant}}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	lb := &limitedBuffer{max: 16, g: g}
	done := make(chan error, 1)
	go func() { _, err := io.Copy(lb, pr); done <- err }()
	// The value starts inside the cap, ends past it, and is split across
	// two writes.
	half := len(fakeGrant) / 2
	for _, chunk := range []string{strings.Repeat("x", 10), fakeGrant[:half], fakeGrant[half:], strings.Repeat("z", 100)} {
		if _, err := pw.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if lb.buf.Len() != 16 || !lb.over {
		t.Fatalf("kept %d bytes (over=%v), want the cap of 16", lb.buf.Len(), lb.over)
	}
	if strings.Contains(lb.String(), fakeGrant) {
		t.Fatal("the kept bytes hold the whole value; the test does not straddle the cap")
	}
	if lb.hit != "V" {
		t.Fatalf("the guard missed a value cut by the cap and split across writes (hit %q)", lb.hit)
	}
	// Without a guard nothing is flagged.
	plain := &limitedBuffer{max: 4}
	io.Copy(plain, io.MultiReader(strings.NewReader(fakeGrant)))
	if plain.hit != "" || plain.buf.Len() != 4 {
		t.Fatalf("unguarded buffer: hit %q, %d bytes", plain.hit, plain.buf.Len())
	}
}

// With a credential guarded, a failing command whose stderr was cut gets
// an error without its stderr.
func TestCLIReviewerLeavesCutStderrOut(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, fakeOAuth)
	r := cli(t, "stderr-flood")
	r.PassClaudeOAuth = true
	_, err := r.Review(context.Background(), blindIn)
	if err == nil || strings.Contains(err.Error(), "yyyy") || !strings.Contains(err.Error(), "stderr is left out") {
		t.Fatalf("%v", err)
	}
	// Without a guarded credential the (cut) stderr is kept as before. The
	// token is guarded whenever it is set, so it is unset here.
	r.PassClaudeOAuth = false
	os.Unsetenv(ClaudeOAuthEnv)
	if _, err := r.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "yyyy") {
		t.Fatalf("unguarded: %v", err)
	}
}

func TestGrantTransportDialsLoopbackOnly(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:80": true, "[::1]:80": true, "127.0.0.2:80": true,
		"10.0.0.1:80": false, "192.0.2.1:80": false, "[2001:db8::1]:80": false, "0.0.0.0:80": false, "nonsense": false} {
		if err := loopbackOnly("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
	// Through the transport itself: refused before any packet is sent.
	tr := grantTransport()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := tr.DialContext(ctx, "tcp", "192.0.2.1:9"); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("dialled a non-loopback address: %v", err)
	}
	if tr.Proxy != nil {
		t.Fatal("the grant transport has a proxy")
	}
}

// A value set with surrounding white space is sent trimmed, and both forms
// are guarded.
func TestCredentialIsTrimmed(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, " "+fakeOAuth+"\n")
	c := cli(t, "oauth-sum")
	c.PassClaudeOAuth = true
	v, err := c.Review(context.Background(), blindIn)
	sum := sha256.Sum256([]byte(fakeOAuth))
	if err != nil || v.Summary != hex.EncodeToString(sum[:]) {
		t.Fatalf("the token was not passed trimmed: %q %v", v.Summary, err)
	}
	g, own, err := newGuard(ClaudeOAuthEnv, nil)
	if err != nil || own != fakeOAuth || !g.holds(fakeOAuth) || !g.holds(" "+fakeOAuth+"\n") {
		t.Fatalf("guard %d values, own trimmed=%v, %v", len(g.values), own == fakeOAuth, err)
	}
	t.Setenv(grantVar, fakeGrant+"\n")
	gs := newGrantServer(t, okVerdict)
	h := HTTPReviewer{Endpoint: gs.URL + "/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Timeout: 10 * time.Second}
	if _, err := h.Review(context.Background(), blindIn); err != nil {
		t.Fatal(err)
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if len(gs.seen) != 1 || gs.seen[0] != fakeGrant {
		t.Fatal("the grant was not sent trimmed")
	}
}

// With claude_oauth_token_from_env the command's argv must be the Claude
// Code CLI with only allowlisted flags; without the option it is not
// checked.
func TestOAuthCommandArgvIsAnAllowlist(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	const raw = `{"reviewers": {"blind_a": {"kind": "cli", "class": "sonnet", "model": %q, "command": [%s]%s}}}`
	wd := withWorkdir(t)
	on := `, "claude_oauth_token_from_env": true` + wd
	// An absolute path to a checked claude: TestMain's fake, first in PATH.
	abs, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	accepted := []string{
		`"claude", ` + toolsOff,
		strconv.Quote(abs) + `, "--restricted", "--print", "--tools", "", "--strict-mcp-config", "--setting-sources", ""`,
		`"claude", "--strict-mcp-config", "-p", "--model", "{model}", "--tools", "", "--output-format", "json", "--setting-sources", "", "--restricted"`,
		`"claude", "-p", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted", "--model", "{model}", "--output-format", "stream-json",
		 "--no-session-persistence", "--verbose", "--max-turns", "1", "--effort", "low", "--system-prompt", "Review.", "--append-system-prompt", "Be brief."`,
	}
	for _, argv := range accepted {
		if _, err := ParseConfig([]byte(fmt.Sprintf(raw, "m-a", argv, on))); err != nil {
			t.Errorf("accepted argv %s refused: %v", argv, err)
		}
	}
	refused := map[string]struct{ model, argv string }{
		// --tools takes a list: these would turn Bash and Read on.
		"variadic tools":         {"m-a", `"claude", "-p", "--tools", "", "Bash", "Read", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"variadic tools at end":  {"m-a", `"claude", "-p", "--strict-mcp-config", "--setting-sources", "", "--restricted", "--tools", "", "Bash"`},
		"tools empty twice":      {"m-a", `"claude", "-p", "--tools", "", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"no tools flag":          {"m-a", `"claude", "-p", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"tools with a value":     {"m-a", `"claude", "-p", "--tools", "Bash", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"tools last":             {"m-a", `"claude", "-p", "--strict-mcp-config", "--setting-sources", "", "--restricted", "--tools"`},
		"tools twice":            {"m-a", `"claude", ` + toolsOff + `, "--tools", ""`},
		"no strict mcp":          {"m-a", `"claude", "-p", "--tools", "", "--setting-sources", "", "--restricted"`},
		"no print":               {"m-a", `"claude", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"print twice":            {"m-a", `"claude", ` + toolsOff + `, "--print"`},
		"no setting sources":     {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config", "--restricted"`},
		"no restricted":          {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config", "--setting-sources", ""`},
		"neither of the two":     {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config"`},
		"restricted twice":       {"m-a", `"claude", ` + toolsOff + `, "--restricted"`},
		"setting sources user":   {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config", "--setting-sources", "user", "--restricted"`},
		"setting sources local":  {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config", "--restricted", "--setting-sources", "project,local"`},
		"argv0 not claude":       {"m-a", `"reviewer-cli", ` + toolsOff},
		"argv0 claude-wrapper":   {"m-a", `"/opt/bin/claude-wrapper", ` + toolsOff},
		"argv0 shell":            {"m-a", `"sh", "-c", "claude", ` + toolsOff},
		"argv0 padded":           {"m-a", `"claude ", ` + toolsOff},
		"positional":             {"m-a", `"claude", ` + toolsOff + `, "review this"`},
		"bare end of options":    {"m-a", `"claude", "-p", "--", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"tools equals":           {"m-a", `"claude", "-p", "--tools=", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
		"tools equals bash":      {"m-a", `"claude", ` + toolsOff + `, "--tools=Bash"`},
		"model equals":           {"m-a", `"claude", ` + toolsOff + `, "--model=x"`},
		"setting sources equals": {"m-a", `"claude", "-p", "--tools", "", "--strict-mcp-config", "--setting-sources=", "--restricted"`},
		"output format equals":   {"m-a", `"claude", ` + toolsOff + `, "--output-format=json"`},
		"output format bad":      {"m-a", `"claude", ` + toolsOff + `, "--output-format", "html"`},
		"max turns bad":          {"m-a", `"claude", ` + toolsOff + `, "--max-turns", "0"`},
		"effort bad":             {"m-a", `"claude", ` + toolsOff + `, "--effort", "huge"`},
		"model missing value":    {"m-a", `"claude", ` + toolsOff + `, "--model"`},
		"model is a flag":        {"--dangerously-skip-permissions", `"claude", ` + toolsOff + `, "--model", "{model}"`},
		"model adds a folder":    {"--add-dir=/", `"claude", ` + toolsOff + `, "--model", "{model}"`},
		"system prompt is flag":  {"m-a", `"claude", ` + toolsOff + `, "--system-prompt", "--chrome"`},
		"combined short flags":   {"m-a", `"claude", "-pc", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`},
	}
	// Every flag that is not on the allowlist, with and without a value.
	for _, f := range []string{"--settings", "--plugin-dir", "--plugin-url", "--agents", "--agent", "--chrome", "--ide",
		"--allow-dangerously-skip-permissions", "--dangerously-skip-permissions", "--debug-file", "--debug", "-d",
		"-r", "--resume", "-c", "--continue", "--mcp-config", "--allowedTools", "--allowed-tools", "--permission-mode",
		"--add-dir", "--fallback-model", "--bare", "--safe-mode", "--fork-session", "--session-id", "--file", "--json-schema", "--input-format"} {
		refused[f] = struct{ model, argv string }{"m-a", `"claude", ` + toolsOff + `, "` + f + `"`}
		refused[f+" value"] = struct{ model, argv string }{"m-a", `"claude", ` + toolsOff + `, "` + f + `", "x"`}
		refused[f+"=value"] = struct{ model, argv string }{"m-a", `"claude", ` + toolsOff + `, "` + f + `=x"`}
	}
	for name, c := range refused {
		_, err := ParseConfig([]byte(fmt.Sprintf(raw, c.model, c.argv, on)))
		if err == nil || !strings.Contains(err.Error(), "visibly disable") {
			t.Errorf("%s: %v", name, err)
		}
		noValue(t, name, err, "FAKE-TOKEN-123")
		// Without the option, but with the token in the runner's
		// environment, the same argv is refused: the command could read
		// the token from the runner's process.
		_, err = ParseConfig([]byte(fmt.Sprintf(raw, c.model, c.argv, wd)))
		if err == nil || !strings.Contains(err.Error(), "visibly disable") || !strings.Contains(err.Error(), "runner's environment") {
			t.Errorf("%s without the option, token in the environment: %v", name, err)
		}
		withoutToken(t, func() {
			if _, err := ParseConfig([]byte(fmt.Sprintf(raw, c.model, c.argv, ""))); err != nil {
				t.Errorf("%s without the option or the token: %v", name, err)
			}
		})
	}
	// The variadic case is refused for the reason that matters.
	err = checkCLIArgv([]string{"claude", "-p", "--tools", "", "Bash", "Read", "--strict-mcp-config", "--setting-sources", "", "--restricted"})
	if err == nil || !strings.Contains(err.Error(), "takes a list") {
		t.Errorf("variadic: %v", err)
	}
}

// env_allow refuses any name containing GRANT, whatever its case.
func TestEnvAllowRefusesGrantNames(t *testing.T) {
	for _, name := range []string{"MY_GRANT", "grant", "Kernel_Grant_V2", "XGRANTY", "GRANTS"} {
		if err := CheckEnvAllow([]string{name}); err == nil || !strings.Contains(err.Error(), "grant") {
			t.Errorf("%q: %v", name, err)
		}
		if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "env_allow": ["`+name+`"]`))); err == nil {
			t.Errorf("config: env_allow %q accepted", name)
		}
	}
	if err := CheckEnvAllow([]string{"GRAN_T", "EXTRA_OK"}); err != nil {
		t.Errorf("plain names refused: %v", err)
	}
	// A grant_env name still passes its own check.
	if err := checkGrantEnv("MY_GRANT"); err != nil {
		t.Errorf("grant_env MY_GRANT: %v", err)
	}
}

// A variable the command would inherit, under any name, whose value is a
// guarded credential's value stops the review before the command starts.
func TestCLIReviewerRefusesAnInheritedCredentialValue(t *testing.T) {
	t.Setenv(grantVar, "FAKE-GRANT-xyz")
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	marker := filepath.Join(t.TempDir(), "started")
	for name, c := range map[string]struct {
		variable, value string
		envAllow        []string
	}{
		"env_allow grant":   {"PLAIN_FAKE_VAR", "FAKE-GRANT-xyz", []string{"PLAIN_FAKE_VAR"}},
		"env_allow trimmed": {"PLAIN_FAKE_VAR", " FAKE-GRANT-xyz\n", []string{"PLAIN_FAKE_VAR"}},
		"env_allow token":   {"PLAIN_FAKE_VAR", "FAKE-TOKEN-123", []string{"PLAIN_FAKE_VAR"}},
		"base variable":     {"LC_MESSAGES", "FAKE-TOKEN-123", nil},
		// A value that contains a guarded value, not only one that is it.
		"contains":         {"PLAIN_FAKE_VAR", "prefix:FAKE-TOKEN-123:suffix", []string{"PLAIN_FAKE_VAR"}},
		"contains in base": {"TERM", "xterm FAKE-GRANT-xyz", nil},
		"contains encoded": {"PLAIN_FAKE_VAR", "http://h.invalid/?t=FAKE%2DTOKEN%2D123&x=1", []string{"PLAIN_FAKE_VAR"}},
		"contains escaped": {"PLAIN_FAKE_VAR", `{"t":"FAKE\u002dGRANT\u002dxyz"}`, []string{"PLAIN_FAKE_VAR"}},
	} {
		t.Setenv(c.variable, c.value)
		r := cli(t, "touch", marker)
		r.EnvAllow, r.GuardEnv = c.envAllow, []string{grantVar}
		_, err := r.Review(context.Background(), blindIn)
		noValue(t, name, err, "FAKE-GRANT-xyz", "FAKE-TOKEN-123")
		if !strings.Contains(err.Error(), "variable "+c.variable+" holds the value of") {
			t.Errorf("%s: %v", name, err)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatalf("%s: the command started", name)
		}
		os.Unsetenv(c.variable)
	}
	// Control: an unrelated value passes and the command runs.
	t.Setenv("PLAIN_FAKE_VAR", "FAKE-OTHER-1")
	r := cli(t, "touch", marker)
	r.EnvAllow, r.GuardEnv = []string{"PLAIN_FAKE_VAR"}, []string{grantVar}
	if _, err := r.Review(context.Background(), blindIn); err != nil {
		t.Fatalf("control: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the command did not start: %v", err)
	}
}

// The login token is guarded whenever the runner's environment holds it,
// also for a reviewer configured with no credential at all.
func TestTheLoginTokenIsAlwaysGuarded(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	c, err := ParseConfig([]byte(`{"reviewers": {"blind_b": {"kind": "http", "class": "local", "model": "m-b", "endpoint": "http://inference.invalid:8080/v1/chat/completions"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := c.BuildReviewers()
	h := rs["blind_b"].(HTTPReviewer)
	h.Client = fakeHTTP(200, chatReply(`{"verdict":"approve","summary":"FAKE-TOKEN-123","findings":[],"escalate":false}`))
	v, err := h.Review(context.Background(), blindIn)
	noValue(t, "http", err, "FAKE-TOKEN-123")
	if !strings.Contains(err.Error(), ClaudeOAuthEnv) || v.Summary != "" {
		t.Fatalf("http: %v %+v", err, v)
	}
	r := cli(t, "echo-arg", "FAKE-TOKEN-123")
	v, err = r.Review(context.Background(), blindIn)
	noValue(t, "cli", err, "FAKE-TOKEN-123")
	if !strings.Contains(err.Error(), ClaudeOAuthEnv) || v.Summary != "" {
		t.Fatalf("cli: %v %+v", err, v)
	}
	// Unset, nothing is guarded and the same output comes back.
	os.Unsetenv(ClaudeOAuthEnv)
	if v, err := r.Review(context.Background(), blindIn); err != nil || v.Summary != "leaked FAKE-TOKEN-123" {
		t.Fatalf("unset: %q %v", v.Summary, err)
	}
}

// A value is guarded also as %q and JSON show it.
func TestGuardCatchesEscapedForms(t *testing.T) {
	value := "FAKE-GRANT-x\"y\\z<\x01é"
	t.Setenv(grantVar, value)
	g, _, err := newGuard(grantVar, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := strconv.Quote(value)
	a := strconv.QuoteToASCII(value)
	j, _ := json.Marshal(value)
	for _, shown := range []string{
		fmt.Sprintf("unknown verdict %q", value),
		fmt.Sprintf("unknown verdict %+q", value),
		"body " + q[1:len(q)-1],
		"body " + a[1:len(a)-1],
		`{"echo":` + string(j) + `}`,
		`{"echo":"FAKE-GRANT-x\"y\\z<\u0001é"}`,
	} {
		if g.hit([]byte(shown)) != grantVar {
			t.Errorf("missed %s", shown)
		}
	}
	// End to end: a verdict word holding the value comes back through
	// ParseVerdict's %q error, and the review is refused.
	content, _ := json.Marshal(map[string]any{"verdict": value, "findings": []any{}, "escalate": false})
	h := HTTPReviewer{Endpoint: "http://127.0.0.1:1/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true,
		Client: fakeHTTP(200, chatReply(string(content))), allowClientWithGrant: true}
	_, err = h.Review(context.Background(), blindIn)
	noValue(t, "verdict word", err, value, q[1:len(q)-1], a[1:len(a)-1], string(j[1:len(j)-1]))
	if !strings.Contains(err.Error(), "refusing the review") {
		t.Fatalf("verdict word: %v", err)
	}
}

// A verdict the HTTP reviewer cannot parse fails with its prefix.
func TestHTTPReviewerPrefixesVerdictErrors(t *testing.T) {
	h := HTTPReviewer{Endpoint: "http://inference.invalid:8080/v1/chat/completions", ModelID: revModel, Client: fakeHTTP(200, chatReply(`{"verdict":"maybe","findings":[],"escalate":false}`))}
	_, err := h.Review(context.Background(), blindIn)
	if err == nil || !strings.HasPrefix(err.Error(), "http reviewer: reviewer verdict:") {
		t.Fatalf("%v", err)
	}
}

// A caller's Client cannot carry a grant past the loopback, no-proxy
// transport.
func TestHTTPReviewerRefusesAClientWithAGrant(t *testing.T) {
	t.Setenv(grantVar, "FAKE-GRANT-xyz")
	ft := &fakeTransport{status: 200, body: chatReply(okVerdict)}
	h := HTTPReviewer{Endpoint: "http://127.0.0.1:1/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Client: &http.Client{Transport: ft}}
	_, err := h.Review(context.Background(), blindIn)
	noValue(t, "client", err, "FAKE-GRANT-xyz")
	if !strings.Contains(err.Error(), "Client") || len(ft.reqs) != 0 {
		t.Fatalf("%v (%d requests)", err, len(ft.reqs))
	}
	// Without a grant a Client is fine.
	h.GrantEnv = ""
	if _, err := h.Review(context.Background(), blindIn); err != nil || len(ft.reqs) != 1 {
		t.Fatalf("no grant: %v (%d requests)", err, len(ft.reqs))
	}
}

// Every config must be this user's, writable by no one else, not a link,
// and in a directory only this user can write (unix), credential option
// or not.
func TestLoadConfigChecksTheFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner and mode are not checked on Windows")
	}
	t.Setenv(grantVar, "FAKE-GRANT-xyz")
	dir := t.TempDir()
	write := func(dir, name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	withGrant := fmt.Sprintf(httpOnly, "http://127.0.0.1:6931/v1/chat/completions", `, "grant_env": "`+grantVar+`", "unsafe_grant_before_kernel_fix": true`)
	plain := fmt.Sprintf(httpOnly, "http://127.0.0.1:6931/v1/chat/completions", "")
	for mode, ok := range map[os.FileMode]bool{0o600: true, 0o644: true, 0o400: true, 0o620: false, 0o602: false, 0o666: false} {
		for kind, body := range map[string]string{"grant": withGrant, "plain": plain} {
			_, err := LoadConfig(write(dir, fmt.Sprintf("%s-%o.json", kind, mode), body, mode))
			if (err == nil) != ok {
				t.Errorf("%s, mode %o: %v", kind, mode, err)
			}
			if err != nil {
				noValue(t, "mode", err, "FAKE-GRANT-xyz")
			}
		}
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	if _, err := LoadConfig(write(dir, "oauth.json", fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true`+withWorkdir(t)), 0o660)); err == nil {
		t.Error("oauth, group-writable: accepted")
	}
	// A link is refused even when its target would pass.
	target := write(dir, "target.json", plain, 0o600)
	if _, err := LoadConfig(target); err != nil {
		t.Fatalf("target: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("link: %v", err)
	}
	// Not a regular file.
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
	// The directory holding it: group- or world-writable is refused, sticky
	// or not; 0755 and 0700 are fine.
	for mode, ok := range map[os.FileMode]bool{0o700: true, 0o755: true, 0o770: false, 0o757: false, 0o777 | os.ModeSticky: false} {
		sub := filepath.Join(dir, fmt.Sprintf("d%o", mode))
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		p := write(sub, "c.json", plain, 0o600)
		if err := os.Chmod(sub, mode); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		if (err == nil) != ok {
			t.Errorf("directory mode %v: %v", mode, err)
		}
		if !ok && err != nil && !strings.Contains(err.Error(), "directory") {
			t.Errorf("directory mode %v: %v", mode, err)
		}
	}
	// A directory above that others can write, not sticky, is refused.
	open := filepath.Join(dir, "open")
	inner := filepath.Join(open, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	p := write(inner, "c.json", plain, 0o600)
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "above it") {
		t.Errorf("writable ancestor: %v", err)
	}
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err != nil {
		t.Errorf("sticky ancestor: %v", err)
	}
	// Owned by someone else: only root can make such a file here.
	if os.Getuid() == 0 {
		p := write(dir, "other.json", plain, 0o600)
		if err := os.Chown(p, 65534, -1); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Errorf("owned by another user: %v", err)
		}
		// Its directory, or one above that, owned by another user (who
		// could chmod it and swap the file) is refused too.
		for _, depth := range []int{0, 1} {
			top := filepath.Join(dir, fmt.Sprintf("other-dir-%d", depth))
			holder := top
			if depth == 1 {
				holder = filepath.Join(top, "inner")
			}
			if err := os.MkdirAll(holder, 0o755); err != nil {
				t.Fatal(err)
			}
			p := write(holder, "c.json", plain, 0o600)
			if err := os.Chown(top, 65534, -1); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "neither this user nor root") {
				t.Errorf("directory owned by another user, depth %d: %v", depth, err)
			}
		}
	}
}

// With the login token, env_allow must be empty: at config load and at
// review time, before the command starts.
func TestOAuthRefusesEnvAllow(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	for _, name := range []string{"ANTHROPIC_BASE_URL", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS",
		"LD_PRELOAD", "BASH_ENV", "SHELL", "ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_USE_BEDROCK", "EXTRA_OK"} {
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true, "env_allow": ["`+name+`"]`)))
		if err == nil || !strings.Contains(err.Error(), "non-empty env_allow") {
			t.Errorf("config: %s: %v", name, err)
		}
		noValue(t, name, err, "FAKE-TOKEN-123")
		// A reviewer not given the token, while the token is in the
		// runner's environment, may pass only a name that changes
		// neither what runs nor where requests go (checkStrictEnvAllow).
		_, err = ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "env_allow": ["`+name+`"]`+withWorkdir(t))))
		if steers := name != "EXTRA_OK"; steers != (err != nil) || (steers && !strings.Contains(err.Error(), "could change what the command runs")) {
			t.Errorf("config, token in the environment but not given: %s: %v", name, err)
		}
		// Without the token anywhere the same name is the operator's choice.
		withoutToken(t, func() {
			if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "env_allow": ["`+name+`"]`))); err != nil {
				t.Errorf("config without the token: %s: %v", name, err)
			}
		})
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true, "env_allow": []`+withWorkdir(t)))); err != nil {
		t.Errorf("empty env_allow: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	t.Setenv("EXTRA_OK", "fake")
	r := cli(t, "touch", marker)
	r.PassClaudeOAuth, r.EnvAllow = true, []string{"EXTRA_OK"}
	_, err := r.Review(context.Background(), blindIn)
	noValue(t, "review", err, "FAKE-TOKEN-123")
	if !strings.Contains(err.Error(), "non-empty env_allow") {
		t.Errorf("review: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command started")
	}
}

// With the login token, a set workdir must be this user's with mode 0700
// (not a link), the review folder is private, and a CLAUDE.md, a
// CLAUDE.local.md or a .claude above it stops the review before the command
// starts.
func TestOAuthWorkdirIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner and mode are not checked on Windows")
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	base := t.TempDir()
	mk := func(name string, mode os.FileMode) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	private, open := mk("private", 0o700), mk("open", 0o755)
	link := filepath.Join(base, "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	withWorkdir := func(dir string) string {
		return fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true, "workdir": "`+dir+`"`)
	}
	if _, err := ParseConfig([]byte(withWorkdir(private))); err != nil {
		t.Errorf("config: 0700 workdir: %v", err)
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true`))); err == nil || !strings.Contains(err.Error(), "no workdir is configured") {
		t.Errorf("config: no workdir: %v", err)
	}
	for name, dir := range map[string]string{"0755": open, "link": link, "missing": filepath.Join(base, "absent"), "relative": "rel/dir"} {
		_, err := ParseConfig([]byte(withWorkdir(dir)))
		if err == nil || !strings.Contains(err.Error(), "workdir") {
			t.Errorf("config: %s workdir: %v", name, err)
		}
		if name != "relative" {
			// Not given the token but with it in the runner's
			// environment, the same checks apply.
			if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "workdir": "`+dir+`"`))); err == nil || !strings.Contains(err.Error(), "workdir") {
				t.Errorf("config: %s workdir, token in the environment only: %v", name, err)
			}
			withoutToken(t, func() {
				if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "workdir": "`+dir+`"`))); err != nil && name != "missing" {
					t.Errorf("config: %s workdir without the token: %v", name, err)
				}
			})
		}
	}
	marker := filepath.Join(t.TempDir(), "started")
	review := func(workdir string) error {
		os.Remove(marker)
		r := cli(t, "touch", marker)
		r.PassClaudeOAuth, r.Workdir = true, workdir
		_, err := r.Review(context.Background(), blindIn)
		if err != nil {
			noValue(t, "review", err, "FAKE-TOKEN-123")
		}
		_, statErr := os.Stat(marker)
		if err != nil && statErr == nil {
			t.Errorf("workdir %s: refused (%v) but the command started", workdir, err)
		}
		return err
	}
	if err := review(private); err != nil {
		t.Fatalf("review: 0700 workdir: %v", err)
	}
	if err := review(""); err == nil || !strings.Contains(err.Error(), "no workdir is configured") {
		t.Errorf("review: no workdir: %v", err)
	}
	if err := review(open); err == nil || !strings.Contains(err.Error(), "want 0700") {
		t.Errorf("review: 0755 workdir: %v", err)
	}
	if err := review(link); err == nil || !strings.Contains(err.Error(), "links are refused") {
		t.Errorf("review: link workdir: %v", err)
	}
	// Instruction files above the review's folder.
	for _, n := range instructionFiles {
		p := filepath.Join(base, n)
		if err := os.WriteFile(p, []byte("planted"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := review(private); err == nil || !strings.Contains(err.Error(), n) || !strings.Contains(err.Error(), "would load it") {
			t.Errorf("review: %s above: %v", n, err)
		}
		os.Remove(p)
	}
	// With the token only in the runner's environment it is checked too;
	// without the token anywhere it is not.
	if err := os.WriteFile(filepath.Join(base, "CLAUDE.md"), []byte("planted"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := cli(t, "approve")
	r.Workdir = private
	if _, err := r.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "would load it") {
		t.Errorf("token in the environment only: %v", err)
	}
	r.Workdir = open
	if _, err := r.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "want 0700") {
		t.Errorf("token in the environment only, 0755 workdir: %v", err)
	}
	withoutToken(t, func() {
		if _, err := r.Review(context.Background(), blindIn); err != nil {
			t.Errorf("without the token: %v", err)
		}
	})
}

// grant_env needs unsafe_grant_before_kernel_fix, at config load and at
// review time; the option alone, or on a cli reviewer, is refused.
func TestGrantNeedsTheUnsafeOption(t *testing.T) {
	t.Setenv(grantVar, fakeGrant)
	const ep = "http://127.0.0.1:6931/v1/chat/completions"
	_, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, `, "grant_env": "`+grantVar+`"`)))
	if err == nil || !strings.Contains(err.Error(), "unsafe_grant_before_kernel_fix") {
		t.Errorf("grant without the option: %v", err)
	}
	noValue(t, "grant without the option", err, fakeGrant)
	if _, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, `, "grant_env": "`+grantVar+`", "unsafe_grant_before_kernel_fix": true`))); err != nil {
		t.Errorf("grant with the option: %v", err)
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(httpOnly, ep, `, "unsafe_grant_before_kernel_fix": true`))); err == nil || !strings.Contains(err.Error(), "without grant_env") {
		t.Errorf("option without a grant: %v", err)
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "unsafe_grant_before_kernel_fix": true`))); err == nil {
		t.Error("a cli reviewer took unsafe_grant_before_kernel_fix")
	}
	ft := &fakeTransport{status: 200, body: chatReply(okVerdict)}
	h := HTTPReviewer{Endpoint: ep, ModelID: grantModel, GrantEnv: grantVar, Client: &http.Client{Transport: ft}, allowClientWithGrant: true}
	_, err = h.Review(context.Background(), blindIn)
	noValue(t, "review", err, fakeGrant)
	if !strings.Contains(err.Error(), "unsafe_grant_before_kernel_fix") || len(ft.reqs) != 0 {
		t.Errorf("review without the option: %v (%d requests)", err, len(ft.reqs))
	}
	h.UnsafeGrantBeforeKernelFix = true
	if _, err := h.Review(context.Background(), blindIn); err != nil || len(ft.reqs) != 1 {
		t.Errorf("review with the option: %v (%d requests)", err, len(ft.reqs))
	}
}

// A value is guarded also percent-encoded, as a URL or a redirect's
// Location in an error would show it.
func TestGuardCatchesPercentEncodedForms(t *testing.T) {
	value := "FAKE-GRANT a/b+c&d=e?f#g%h"
	t.Setenv(grantVar, value)
	g, _, err := newGuard(grantVar, nil)
	if err != nil {
		t.Fatal(err)
	}
	lower := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '%' && i+2 < len(s) {
				b.WriteString("%" + strings.ToLower(s[i+1:i+3]))
				i += 2
				continue
			}
			b.WriteByte(s[i])
		}
		return b.String()
	}
	all := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
		return b.String()
	}
	q, pe := url.QueryEscape(value), url.PathEscape(value)
	for name, shown := range map[string]string{
		"query":        `Post "http://127.0.0.1:1/other?g=` + q + `": redirected`,
		"path":         "http://127.0.0.1:1/" + pe,
		"lower hex":    "Location: /x?g=" + lower(q),
		"every byte":   "g=" + all(value),
		"twice":        "g=" + url.QueryEscape(q),
		"three times":  "g=" + url.QueryEscape(url.QueryEscape(q)),
		"quoted query": fmt.Sprintf("%q", "/x?g="+q),
	} {
		if g.hit([]byte(shown)) != grantVar {
			t.Errorf("%s: missed %s", name, shown)
		}
	}
	// A value passed in an inherited variable, percent-encoded.
	if g.hit([]byte(q)) != grantVar || g.hit([]byte(lower(q))) != grantVar {
		t.Error("hit missed a percent-encoded value")
	}
	// Unrelated text with escapes is not a hit.
	if n := g.hit([]byte("a%20b %zz %4 %")); n != "" {
		t.Errorf("false hit on %q", n)
	}
	// Streamed: a percent-encoded value split across writes.
	lb := &limitedBuffer{max: 8, g: g}
	enc := all(value)
	half := len(enc) / 2
	for _, chunk := range []string{"xx", enc[:half], enc[half:], "zz"} {
		lb.Write([]byte(chunk))
	}
	if lb.hit != grantVar {
		t.Error("the stream guard missed a percent-encoded value split across writes")
	}
	// End to end: a redirect whose Location carries the grant, encoded.
	t.Setenv(grantVar, fakeGrant+"/x y")
	for name, loc := range map[string]string{
		"upper": "/other?g=" + url.QueryEscape(fakeGrant+"/x y"),
		"lower": "/other?g=" + lower(url.QueryEscape(fakeGrant+"/x y")),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)
		}))
		h := HTTPReviewer{Endpoint: srv.URL + "/v1/chat/completions", ModelID: grantModel, GrantEnv: grantVar, UnsafeGrantBeforeKernelFix: true, Timeout: 10 * time.Second}
		_, err := h.Review(context.Background(), blindIn)
		srv.Close()
		noValue(t, name, err, fakeGrant, url.QueryEscape(fakeGrant), "fake%2dgrant", strings.TrimPrefix(loc, "/other?g="))
		if !strings.Contains(err.Error(), "refusing the review") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A value is guarded also with its ASCII characters as JSON \u00XX
// escapes, outside or inside the percent-encoding.
func TestGuardCatchesJSONUnicodeEscapes(t *testing.T) {
	value := "FAKE-GRANT-a/b"
	t.Setenv(grantVar, value)
	g, _, err := newGuard(grantVar, nil)
	if err != nil {
		t.Fatal(err)
	}
	esc := func(s, format string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, format, s[i])
		}
		return b.String()
	}
	for name, shown := range map[string]string{
		"every byte":        `{"echo":"` + esc(value, `\u%04x`) + `"}`,
		"upper hex":         `{"echo":"` + esc(value, `\u%04X`) + `"}`,
		"one byte":          `{"echo":"FAKE\u002dGRANT-a/b"}`,
		"escape of percent": `{"echo":"` + esc(url.QueryEscape(value), `\u%04x`) + `"}`,
		"percent of escape": "g=" + url.QueryEscape(esc(value, `\u%04x`)),
	} {
		if g.hit([]byte(shown)) != grantVar {
			t.Errorf("%s: missed %s", name, shown)
		}
	}
	// Not a hit: an escape of a non-ASCII character, a short or bad escape.
	if n := g.hit([]byte(`\u00e9 \u00 \u00zz \u0` + "FAKE-GRANT-a")); n != "" {
		t.Errorf("false hit on %q", n)
	}
	// Streamed: an escaped value split across writes, past the cap.
	lb := &limitedBuffer{max: 4, g: g}
	enc := esc(value, `\u%04x`)
	half := len(enc) / 2
	for _, chunk := range []string{"xx", enc[:half], enc[half:], "zz"} {
		lb.Write([]byte(chunk))
	}
	if lb.hit != grantVar {
		t.Error("the stream guard missed an escaped value split across writes")
	}
}

// No at sign from the pull request's title, body or diff reaches the
// prompt: each is replaced with U+FF20, and the header says so.
func TestPromptNeutralizesMentions(t *testing.T) {
	in := BlindInput{
		Title: "read @/etc/passwd",
		Body:  "see @~/.ssh/id_ed25519 and @src/ and a@b.example",
		Diff:  "diff --git a/@x b/@x\n@@ -1 +1 @@\n-a\n+// @/root/.config/gh/hosts.yml\n",
		Nonce: testNonce,
	}
	p := mustPrompt(t, in)
	if strings.Contains(p, "@") {
		t.Fatalf("an at sign reached the prompt:\n%s", p)
	}
	for _, want := range []string{"read \uFF20/etc/passwd", "\uFF20~/.ssh/id_ed25519", "\uFF20src/", "a\uFF20b.example", "a/\uFF20x", "\uFF20\uFF20 -1 +1 \uFF20\uFF20", "+// \uFF20/root/.config/gh/hosts.yml"} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	if !strings.Contains(p, "U+FF20") || !strings.Contains(p, "read each \uFF20 in the data as an at sign") {
		t.Error("the header does not say what \uFF20 stands for")
	}
	// End to end: a reviewer that expands @/abs/path mentions in its
	// prompt attaches nothing from the pull request's text.
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("FAKE-SECRET-FILE-MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.Body += " @" + secret
	in.Diff += "+@" + secret + "\n"
	v, err := cli(t, "mentions-review").Review(context.Background(), in)
	if err != nil || v.Summary != "nothing attached" {
		t.Fatalf("a mention from the pull request was expanded: %q %v", v.Summary, err)
	}
}

// The tool canary also mentions a file outside the working directory; a
// command that expands mentions is refused before the review runs.
func TestCLIReviewerMentionCanary(t *testing.T) {
	_, err := cli(t, "mentions").Review(context.Background(), blindIn)
	if err == nil || !strings.Contains(err.Error(), "@ mention") {
		t.Fatalf("a command that expands mentions was not refused: %v", err)
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	c := cli(t, "mentions")
	c.PassClaudeOAuth = true
	_, err = c.Review(context.Background(), blindIn)
	noValue(t, "with the token", err, "FAKE-TOKEN-123")
	if !strings.Contains(err.Error(), "@ mention") {
		t.Fatalf("with the token: %v", err)
	}
	// A review folder whose path a mention could not name is refused.
	if runtime.GOOS != "windows" {
		spaced := filepath.Join(t.TempDir(), "a b")
		if err := os.Mkdir(spaced, 0o700); err != nil {
			t.Fatal(err)
		}
		c := cli(t, "approve")
		c.PassClaudeOAuth, c.Workdir = true, spaced
		if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "white space or a quote") {
			t.Fatalf("a spaced review folder: %v", err)
		}
	}
}

// With the login token, a workdir is required, and every directory above
// it must be writable by no one else, sticky or not, and owned by this
// user or root: in a shared sticky directory another user could add a .git
// or an instruction file above the review folder after the last check.
func TestOAuthAncestorsAreChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner and mode are not checked on Windows")
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	base := t.TempDir()
	under := func(name string, mode os.FileMode) string {
		parent := filepath.Join(base, name)
		wd := filepath.Join(parent, "wd")
		if err := os.MkdirAll(wd, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
		return wd
	}
	marker := filepath.Join(t.TempDir(), "started")
	review := func(workdir string) error {
		os.Remove(marker)
		r := cli(t, "touch", marker)
		r.PassClaudeOAuth, r.Workdir = true, workdir
		_, err := r.Review(context.Background(), blindIn)
		if _, statErr := os.Stat(marker); err != nil && statErr == nil {
			t.Errorf("workdir %q: refused (%v) but the command started", workdir, err)
		}
		return err
	}
	config := func(workdir string) error {
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true, "workdir": "`+workdir+`"`)))
		return err
	}
	for name, mode := range map[string]os.FileMode{"world-writable": 0o777, "group-writable": 0o770} {
		wd := under(name, mode)
		for what, err := range map[string]error{"config": config(wd), "review": review(wd)} {
			if err == nil || !strings.Contains(err.Error(), "writable by its group or by others") {
				t.Errorf("%s parent, %s: %v", name, what, err)
			}
			noValue(t, name, err, "FAKE-TOKEN-123")
		}
		// Without the token anywhere it is the operator's choice.
		withoutToken(t, func() {
			if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "workdir": "`+wd+`"`))); err != nil {
				t.Errorf("%s parent without the token: %v", name, err)
			}
		})
	}
	sticky := under("sticky", 0o777|os.ModeSticky)
	for what, err := range map[string]error{"config": config(sticky), "review": review(sticky)} {
		if err == nil || !strings.Contains(err.Error(), "sticky or not") {
			t.Errorf("sticky parent, %s: %v", what, err)
		}
	}
	// The system temp directory, sticky and writable by all, is refused
	// above a workdir too (the suite lets it pass, so that t.TempDir
	// workdirs work: stickyAncestorsAllowed).
	allowed := stickyAncestorsAllowed
	stickyAncestorsAllowed = nil
	wd := privateWorkdir(t)
	for what, err := range map[string]error{"config": config(wd), "review": review(wd)} {
		if err == nil || !strings.Contains(err.Error(), "sticky or not") {
			t.Errorf("a workdir below the system temp directory, %s: %v", what, err)
		}
	}
	stickyAncestorsAllowed = allowed
	// No workdir: refused, whatever the system temp directory is (a
	// private one included); the review folders are never made there.
	t.Setenv("TMPDIR", privateWorkdir(t))
	for what, err := range map[string]error{"config": config(""), "review": review("")} {
		if err == nil || !strings.Contains(err.Error(), "no workdir is configured") {
			t.Errorf("no workdir, %s: %v", what, err)
		}
		noValue(t, "no workdir", err, "FAKE-TOKEN-123")
	}
	// Owned by another user: only root can make such a directory here.
	if os.Getuid() == 0 {
		wd := under("other", 0o755)
		if err := os.Chown(filepath.Dir(wd), 65534, -1); err != nil {
			t.Fatal(err)
		}
		for what, err := range map[string]error{"config": config(wd), "review": review(wd)} {
			if err == nil || !strings.Contains(err.Error(), "neither this user nor root") {
				t.Errorf("parent owned by another user, %s: %v", what, err)
			}
		}
	}
}

// With the login token, the review folder is checked again just before
// each run of the command: replaced, opened up, or with an instruction file
// planted above it during the canary, the review does not run.
func TestOAuthRechecksTheReviewFolderBeforeEachRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner and mode are not checked on Windows")
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	for mode, want := range map[string]string{"swap-root": "was replaced", "chmod-root": "want 0700", "plant": "would load it"} {
		wd := filepath.Join(t.TempDir(), "wd")
		if err := os.Mkdir(wd, 0o700); err != nil {
			t.Fatal(err)
		}
		c := cli(t, mode, filepath.Join(wd, "AGENTS.md"))
		c.PassClaudeOAuth, c.Workdir = true, wd
		v, err := c.Review(context.Background(), blindIn)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q %v", mode, v.Summary, err)
		}
		// Not given the token, but with it in the runner's environment,
		// the folder is checked again too; without it anywhere, not.
		c.PassClaudeOAuth = false
		os.Remove(filepath.Join(wd, "AGENTS.md"))
		if v, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s, token in the environment only: %q %v", mode, v.Summary, err)
		}
		os.Remove(filepath.Join(wd, "AGENTS.md"))
		withoutToken(t, func() {
			if v, err := c.Review(context.Background(), blindIn); err != nil || v.Summary != "the review ran" {
				t.Errorf("%s without the token: %q %v", mode, v.Summary, err)
			}
		})
	}
}

// A review with its own fresh HOME gets fresh, private, empty XDG base
// directories too; with the login token, also the CLI's switches for its
// non-essential traffic.
func TestOAuthChildProfileIsFresh(t *testing.T) {
	report := func(pass bool) map[string]string {
		c := cli(t, "profile")
		c.PassClaudeOAuth = pass
		v, err := c.Review(context.Background(), blindIn)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		if err := json.Unmarshal([]byte(v.Summary), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, t.TempDir())
	}
	on, off := report(true), report(false)
	seen := map[string]bool{}
	root := ""
	for _, k := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		parts := strings.Split(on[k], "|")
		if len(parts) != 3 {
			t.Fatalf("%s: %q", k, on[k])
		}
		path := parts[0]
		if root == "" {
			root = filepath.Dir(path)
		}
		if filepath.Dir(path) != root || seen[path] {
			t.Errorf("%s %q is not its own directory in the review folder %q", k, path, root)
		}
		seen[path] = true
		if runtime.GOOS != "windows" && parts[1] != "700" {
			t.Errorf("%s has mode %s, want 700", k, parts[1])
		}
		if parts[2] != "0" {
			t.Errorf("%s is not empty: %s entries", k, parts[2])
		}
		if off[k] == "unset" {
			t.Errorf("%s is not set without the token", k)
		}
	}
	for k := range tokenChildEnv {
		if on[k] != "1" || off[k] != "unset" {
			t.Errorf("%s: with the token %q, without %q", k, on[k], off[k])
		}
	}
	// A configured home keeps the command's own XDG defaults (none set).
	if runtime.GOOS != "windows" {
		home := filepath.Join(t.TempDir(), "h")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		c := cli(t, "profile")
		wd := t.TempDir()
		if err := os.Chmod(wd, 0o700); err != nil { // the token is in the environment
			t.Fatal(err)
		}
		c.Home, c.Workdir = home, wd
		v, err := c.Review(context.Background(), blindIn)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		json.Unmarshal([]byte(v.Summary), &m)
		if m["XDG_CONFIG_HOME"] != "unset" || !strings.HasPrefix(m["HOME"], home+"|") {
			t.Errorf("with a configured home: %v", m)
		}
	}
}
