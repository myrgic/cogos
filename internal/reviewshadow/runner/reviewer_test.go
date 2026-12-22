package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

// helperEnv switches the test binary into a fake reviewer command.
const helperEnv = "COG_REVIEW_SHADOW_TEST_HELPER"

// TestMain lets the test binary stand in for a reviewer CLI: with helperEnv
// set it reads a prompt on stdin, answers as the mode says and exits.
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(helper(mode))
	}
	os.Exit(m.Run())
}

func helper(mode string) int {
	in, _ := io.ReadAll(os.Stdin)
	sum := sha256.Sum256(in)
	verdict := func(summary string) string {
		b, _ := json.Marshal(map[string]any{"verdict": "approve", "summary": summary, "findings": []any{}, "escalate": false})
		return string(b)
	}
	switch mode {
	case "approve":
		fmt.Print(verdict(hex.EncodeToString(sum[:])))
	case "envelope":
		b, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": "```json\n" + verdict("enveloped") + "\n```"})
		fmt.Print(string(b))
	case "envelope-error":
		fmt.Print(`{"type":"result","is_error":true,"result":"rate limited"}`)
	case "malformed":
		fmt.Print(`{"verdict":"approve","findings":[`)
	case "prose":
		fmt.Print("Looks good to me!\n" + verdict("x"))
	case "exit":
		fmt.Fprint(os.Stderr, "boom")
		return 3
	case "args":
		fmt.Print(verdict(strings.Join(os.Args[1:], " ")))
	case "env":
		for _, k := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
			if os.Getenv(k) != "" {
				fmt.Fprintf(os.Stderr, "%s leaked", k)
				return 4
			}
		}
		wd, _ := os.Getwd()
		fmt.Print(verdict(wd))
	default:
		return 2
	}
	return 0
}

func cli(t *testing.T, mode string, extra ...string) CLIReviewer {
	t.Helper()
	t.Setenv(helperEnv, mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return CLIReviewer{Command: append([]string{exe}, extra...), ModelID: revModel, ClassTok: "sonnet", Timeout: time.Minute}
}

var blindIn = BlindInput{Title: goalTitle, Body: goalBody, Diff: theDiff}

func TestCLIReviewerSendsThePromptOnStdin(t *testing.T) {
	v, err := cli(t, "approve").Review(context.Background(), blindIn)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(BuildPrompt(blindIn)))
	if v.Verdict != reviewshadow.Approve || v.Summary != hex.EncodeToString(sum[:]) {
		t.Fatalf("the command did not get exactly the prompt: %+v", v)
	}
}

func TestCLIReviewerEnvelopeAndModel(t *testing.T) {
	c := cli(t, "envelope")
	c.Envelope = "result"
	if v, err := c.Review(context.Background(), blindIn); err != nil || v.Summary != "enveloped" {
		t.Fatalf("envelope: %+v %v", v, err)
	}
	v, err := cli(t, "args", "-p", "--model", "{model}").Review(context.Background(), blindIn)
	if err != nil || v.Summary != "-p --model "+revModel {
		t.Fatalf("{model} not substituted: %+v %v", v, err)
	}
	if h := cli(t, "args").Harness(); !strings.HasPrefix(h, "cli:") {
		t.Fatalf("harness %q", h)
	}
}

func TestCLIReviewerScrubsKeysAndLeavesTheCheckout(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		t.Setenv(k, "fake-value-for-test")
	}
	c := cli(t, "env")
	v, err := c.Review(context.Background(), blindIn)
	if err != nil {
		t.Fatalf("a key reached the reviewer: %v", err)
	}
	wd, _ := os.Getwd()
	if v.Summary == wd {
		t.Fatal("the reviewer ran in the caller's working directory")
	}
	dir := t.TempDir()
	c.Workdir = dir
	if v, err := c.Review(context.Background(), blindIn); err != nil || !strings.HasSuffix(v.Summary, dir[strings.LastIndex(dir, "/"):]) {
		t.Fatalf("workdir not used: %+v %v", v, err)
	}
}

func TestCLIReviewerFailsClosed(t *testing.T) {
	for _, mode := range []string{"malformed", "prose", "exit", "envelope-error"} {
		c := cli(t, mode)
		if mode == "envelope-error" {
			c.Envelope = "result"
		}
		if v, err := c.Review(context.Background(), blindIn); err == nil {
			t.Errorf("%s: gave a verdict %+v", mode, v)
		}
	}
	if _, err := (CLIReviewer{ModelID: revModel}).Review(context.Background(), blindIn); err == nil {
		t.Error("no command: gave a verdict")
	}
	c := cli(t, "approve")
	c.Envelope = "bogus"
	if _, err := c.Review(context.Background(), blindIn); err == nil {
		t.Error("unknown envelope: gave a verdict")
	}
}

// fakeTransport answers every request with one canned response and keeps
// the requests.
type fakeTransport struct {
	mu     sync.Mutex
	status int
	body   string
	header http.Header
	reqs   []*http.Request
	bodies [][]byte
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b []byte
	if r.Body != nil {
		b, _ = io.ReadAll(r.Body)
	}
	f.reqs, f.bodies = append(f.reqs, r), append(f.bodies, b)
	h := f.header
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{StatusCode: f.status, Status: fmt.Sprint(f.status), Header: h,
		Body: io.NopCloser(strings.NewReader(f.body)), Request: r}, nil
}

func fakeHTTP(status int, body string) *http.Client {
	return &http.Client{Transport: &fakeTransport{status: status, body: body}}
}

func chatReply(content string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}}})
	return string(b)
}

func TestHTTPReviewer(t *testing.T) {
	good := `{"verdict":"request_changes","summary":"s","findings":[{"file":"x.go","line":3,"issue":"bug","scenario":"s","severity":"high"}],"escalate":true}`
	ft := &fakeTransport{status: 200, body: chatReply(good)}
	h := HTTPReviewer{Endpoint: "http://inference.invalid:8080/v1/chat/completions", ModelID: revModel, ClassTok: "local", Client: &http.Client{Transport: ft}}
	v, err := h.Review(context.Background(), blindIn)
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != reviewshadow.RequestChanges || !v.Escalate || len(v.Findings) != 1 || v.Findings[0].Line != "3" || v.Findings[0].Severity != "major" {
		t.Fatalf("verdict %+v", v)
	}
	req := ft.reqs[0]
	if req.Method != http.MethodPost || req.Header.Get("Authorization") != "" {
		t.Fatalf("request %s with Authorization %q", req.Method, req.Header.Get("Authorization"))
	}
	var sent struct {
		Model    string `json:"model"`
		Messages []struct{ Role, Content string }
	}
	if err := json.Unmarshal(ft.bodies[0], &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Model != revModel || len(sent.Messages) != 1 || sent.Messages[0].Content != BuildPrompt(blindIn) {
		t.Fatalf("sent %+v", sent)
	}

	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"server error": {500, chatReply(good)},
		"malformed":    {200, chatReply(`{"verdict":"approve"`)},
		"prose":        {200, chatReply("I approve.")},
		"no choices":   {200, `{"choices":[]}`},
		"two choices":  {200, `{"choices":[{"message":{"content":"{}"}},{"message":{"content":"{}"}}]}`},
		"not json":     {200, `<html>`},
		"null content": {200, `{"choices":[{"message":{"content":null}}]}`},
	} {
		h.Client = fakeHTTP(c.status, c.body)
		if v, err := h.Review(context.Background(), blindIn); err == nil {
			t.Errorf("%s: gave a verdict %+v", name, v)
		}
	}
	for _, ep := range []string{"https://api.github.com/x", "https://uploads.github.com/x", "ftp://x/y", "http://user:pw@host/x", "not a url", ""} {
		h := HTTPReviewer{Endpoint: ep, ModelID: revModel, Client: fakeHTTP(200, chatReply(good))}
		if _, err := h.Review(context.Background(), blindIn); err == nil {
			t.Errorf("endpoint %q accepted", ep)
		}
	}
}

func TestParseVerdict(t *testing.T) {
	ok := `{"verdict":"approve","summary":"fine","findings":[{"file":"a.go","line":"4","issue":"nit","severity":"nit"}],"escalate":false}`
	for name, raw := range map[string]string{
		"bare":                       ok,
		"fenced":                     "```json\n" + ok + "\n```",
		"fence":                      "```\n" + ok + "\n```",
		"spaces":                     "\n  " + ok + "\n",
		"null file and numeric line": `{"verdict":"comment","findings":[{"file":null,"line":12,"issue":"i","severity":"minor"}],"escalate":true}`,
	} {
		if _, err := ParseVerdict([]byte(raw)); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	for name, raw := range map[string]string{
		"empty":           ``,
		"prose before":    "Sure! " + ok,
		"trailing":        ok + ` {}`,
		"truncated":       ok[:len(ok)-3],
		"duplicate key":   strings.Replace(ok, `"verdict":"approve"`, `"verdict":"request_changes","verdict":"approve"`, 1),
		"duplicate inner": strings.Replace(ok, `"severity":"nit"`, `"severity":"major","severity":"nit"`, 1),
		"unknown key":     strings.Replace(ok, `"summary"`, `"approved_by":"x","summary"`, 1),
		"verdict word":    strings.Replace(ok, `"approve"`, `"APPROVE"`, 1),
		"blocking word":   strings.Replace(ok, `"approve"`, `"blocking"`, 1),
		"no verdict":      strings.Replace(ok, `"verdict":"approve",`, ``, 1),
		"no findings":     `{"verdict":"approve","escalate":false}`,
		"null findings":   `{"verdict":"approve","findings":null,"escalate":false}`,
		"no escalate":     `{"verdict":"approve","findings":[]}`,
		"null escalate":   `{"verdict":"approve","findings":[],"escalate":null}`,
		"no severity":     strings.Replace(ok, `,"severity":"nit"`, ``, 1),
		"no issue":        strings.Replace(ok, `"issue":"nit",`, ``, 1),
		"object line":     strings.Replace(ok, `"line":"4"`, `"line":{"n":4}`, 1),
		"array":           `[` + ok + `]`,
	} {
		if v, err := ParseVerdict([]byte(raw)); err == nil {
			t.Errorf("%s: accepted as %+v", name, v)
		}
	}
	v, err := ParseVerdict([]byte(strings.Replace(ok, `"severity":"nit"`, `"severity":"spicy"`, 1)))
	if err != nil || v.Findings[0].Severity != "blocking" {
		t.Fatalf("an unknown severity word must read as blocking: %+v %v", v, err)
	}
}

func TestReadOnlyTransport(t *testing.T) {
	ft := &fakeTransport{status: 200, body: "[]", header: http.Header{"Link": {`<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=9>; rel="last"`}}}
	api := GitHubAPI{Token: "t", Client: &http.Client{Transport: ft}}
	body, next, err := api.Get(context.Background(), "/repos/a/b/pulls/1/reviews?page=1", acceptJSON)
	if err != nil || string(body) != "[]" || !next {
		t.Fatalf("get: %q next=%v %v", body, next, err)
	}
	if r := ft.reqs[0]; r.Method != http.MethodGet || r.URL.Host != GitHubAPIHost || r.Header.Get("Authorization") != "Bearer t" {
		t.Fatalf("request %s %s", r.Method, r.URL)
	}
	rt := readOnly{next: ft}
	for _, c := range []struct{ method, url string }{
		{http.MethodPost, "https://api.github.com/repos/a/b/pulls/1/reviews"},
		{http.MethodPatch, "https://api.github.com/repos/a/b/issues/1/labels"},
		{http.MethodPut, "https://api.github.com/repos/a/b/pulls/1/merge"},
		{http.MethodDelete, "https://api.github.com/repos/a/b/git/refs/heads/x"},
		{http.MethodGet, "http://api.github.com/repos/a/b"},
		{http.MethodGet, "https://github.com/a/b"},
		{http.MethodGet, "https://example.invalid/"},
	} {
		req, _ := http.NewRequest(c.method, c.url, bytes.NewReader(nil))
		n := len(ft.reqs)
		if _, err := rt.RoundTrip(req); err == nil {
			t.Errorf("%s %s: allowed", c.method, c.url)
		}
		if len(ft.reqs) != n {
			t.Errorf("%s %s: reached the network", c.method, c.url)
		}
	}
	ft.status = 404
	if _, _, err := api.Get(context.Background(), "/repos/a/b", acceptJSON); err == nil {
		t.Fatal("a 404 was not an error")
	}
	if _, _, err := api.Get(context.Background(), "repos/a/b", acceptJSON); err == nil {
		t.Fatal("a relative path was accepted")
	}
}

func TestHasNextLink(t *testing.T) {
	for h, want := range map[string]bool{
		``: false,
		`<https://api.github.com/x?page=2>; rel="next"`:                                                  true,
		`<https://api.github.com/x?page=1>; rel="prev", <https://api.github.com/x?page=1>; rel="first"`:  false,
		`<https://api.github.com/x?page=3>; rel="last", <https://api.github.com/x?page=2>; rel = "next"`: true,
		`<https://api.github.com/x?rel="next">; rel="last"`:                                              false,
	} {
		if got := hasNextLink(h); got != want {
			t.Errorf("hasNextLink(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestConfig(t *testing.T) {
	good := `{
  "repo": "example/repo",
  "gate_model": "gate-model-x",
  "max_age": "12h",
  "reviewers": {
    "blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["reviewer-cli", "-p", "--model", "{model}"], "envelope": "result"},
    "blind_b": {"kind": "http", "class": "local", "model": "m-b", "endpoint": "http://inference.invalid:8080/v1/chat/completions", "timeout": "5m"}
  }
}`
	c, err := ParseConfig([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := c.BuildReviewers()
	if err != nil || len(rs) != 2 || rs["blind_a"].Model() != "m-a" || rs["blind_b"].Harness() != "openai-http" {
		t.Fatalf("reviewers %+v %v", rs, err)
	}
	if d, _ := c.Durations(); d != 12*time.Hour {
		t.Fatalf("max age %v", d)
	}
	if md, mp := c.Limits(); md != DefaultMaxDiffBytes || mp != DefaultMaxPages {
		t.Fatalf("limits %d %d", md, mp)
	}
	for name, raw := range map[string]string{
		"api key":        strings.Replace(good, `"repo"`, `"api_key":"x","repo"`, 1),
		"reviewer key":   strings.Replace(good, `"kind": "http",`, `"kind": "http", "api_key": "x",`, 1),
		"duplicate":      strings.Replace(good, `"repo": "example/repo",`, `"repo": "a/b", "repo": "example/repo",`, 1),
		"unknown kind":   strings.Replace(good, `"kind": "cli"`, `"kind": "shell"`, 1),
		"no model":       strings.Replace(good, `"model": "m-a", `, ``, 1),
		"no class":       strings.Replace(good, `"class": "local", `, ``, 1),
		"no command":     strings.Replace(good, `"command": ["reviewer-cli", "-p", "--model", "{model}"], `, ``, 1),
		"github host":    strings.Replace(good, `http://inference.invalid:8080`, `https://api.github.com`, 1),
		"bad envelope":   strings.Replace(good, `"envelope": "result"`, `"envelope": "xml"`, 1),
		"bad timeout":    strings.Replace(good, `"5m"`, `"soon"`, 1),
		"bad max age":    strings.Replace(good, `"12h"`, `"-1h"`, 1),
		"trailing":       good + `{}`,
		"http + command": strings.Replace(good, `"kind": "http",`, `"kind": "http", "command": ["x"],`, 1),
	} {
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
