package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

const (
	repo     = "example/repo"
	prNum    = 7
	headSHA  = "0123456789abcdef0123456789abcdef01234567"
	baseSHA  = "89abcdef0123456789abcdef0123456789abcdef"
	gateM    = "gate-model-x"
	revModel = "fake-reviewer-1"
)

var clock = time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)

// testNonce is the nonce options() hands every run.
const testNonce = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"

// Sentinels: text the fetcher sees that no blind reviewer may.
const (
	sentAuthor    = "SENTINEL_AUTHOR_LOGIN"
	sentBranch    = "SENTINEL_HEAD_BRANCH"
	sentCommitMsg = "SENTINEL_COMMIT_MESSAGE"
	sentGate      = "SENTINEL_GATE_REASONING"
	sentCheck     = "SENTINEL_CHECK_OUTPUT"
	sentPeer      = "SENTINEL_OTHER_REVIEWER"
)

const (
	goalTitle = "feat(x): add the frobnicator"
	goalBody  = "Adds the frobnicator so widgets can be frobbed."
	theDiff   = "diff --git a/x.go b/x.go\n+++ b/x.go\n+func Frob() {}\ndiff --git a/x_test.go b/x_test.go\n+++ b/x_test.go\n+func TestFrob(t *testing.T) {}\n"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func workflow(t *testing.T) reviewshadow.WorkflowDecl {
	t.Helper()
	w, err := LoadWorkflow(filepath.Join(repoRoot(t), ".cog", "workflows", "blind-review.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// page is one canned API response.
type page struct {
	body string
	next bool
	err  error
}

// fakeAPI serves canned pages by exact path and records every call.
type fakeAPI struct {
	mu    sync.Mutex
	pages map[string]page
	// prBodies, when set, is served for the pull request path in turn
	// (the first read, then the re-read).
	prBodies []string
	calls    []string
}

func (f *fakeAPI) Get(_ context.Context, path, accept string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, accept+" "+path)
	if path == fmt.Sprintf("/repos/%s/pulls/%d", repo, prNum) && len(f.prBodies) > 0 {
		b := f.prBodies[0]
		if len(f.prBodies) > 1 {
			f.prBodies = f.prBodies[1:]
		}
		return []byte(b), false, nil
	}
	p, ok := f.pages[path]
	if !ok {
		return nil, false, fmt.Errorf("fake: no page for %s", path)
	}
	return []byte(p.body), p.next, p.err
}

func prJSONBody(head, title, body string) string {
	return prJSONFiles(head, title, body, 2)
}

// prJSONFiles is a pull request response claiming files changed files
// (theDiff holds two); a negative count leaves the field out.
func prJSONFiles(head, title, body string, files int) string {
	m := map[string]any{
		"number": prNum, "title": title, "body": body,
		"user":        map[string]any{"login": sentAuthor},
		"head":        map[string]any{"sha": head, "ref": sentBranch, "label": sentBranch},
		"base":        map[string]any{"sha": baseSHA, "ref": "main"},
		"commits_url": "https://example.invalid/" + sentCommitMsg,
	}
	if files >= 0 {
		m["changed_files"] = files
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func checkRunsJSON(total int, runs ...map[string]any) string {
	if runs == nil {
		runs = []map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"total_count": total, "check_runs": runs})
	return string(b)
}

func checkRunJSON(id int, name, head, status, conclusion, app string, at time.Time) map[string]any {
	m := map[string]any{"id": id, "name": name, "head_sha": head, "status": status, "conclusion": conclusion,
		"check_suite": map[string]any{"id": 100 + id},
		"app":         map[string]any{"slug": app}, "output": map[string]any{"summary": sentCheck}}
	if !at.IsZero() {
		m["completed_at"] = at.Format(time.RFC3339)
	}
	return m
}

func marker(verdict, head string) string {
	return sentGate + "\n\n<!-- cog-review:v1 {\"verdict\":\"" + verdict + "\",\"head_sha\":\"" + head + "\",\"findings\":[],\"unverified_notes\":[]} -->"
}

func reviewsJSON(rs ...map[string]any) string {
	if rs == nil {
		rs = []map[string]any{}
	}
	b, _ := json.Marshal(rs)
	return string(b)
}

func gateReview(state, verdict string, at time.Time) map[string]any {
	return map[string]any{"user": map[string]any{"login": reviewshadow.CogReviewAuthor}, "state": state,
		"commit_id": headSHA, "body": marker(verdict, headSHA), "submitted_at": at.Format(time.RFC3339)}
}

func checksPath(sha string, n int) string {
	return fmt.Sprintf("/repos/%s/commits/%s/check-runs?filter=all&per_page=100&page=%d", repo, sha, n)
}

func reviewsPath(n int) string {
	return fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100&page=%d", repo, prNum, n)
}

func actionsPath(sha string, n int) string {
	return fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s&per_page=100&page=%d", repo, sha, n)
}

func contentsPath(file, ref string) string {
	return fmt.Sprintf("/repos/%s/contents/%s?ref=%s", repo, file, ref)
}

// contentsJSON is a contents API response for one file.
func contentsJSON(file string, body []byte) string {
	enc := base64.StdEncoding.EncodeToString(body)
	// GitHub wraps the base64 at 60 columns.
	var wrapped strings.Builder
	for len(enc) > 60 {
		wrapped.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}
	wrapped.WriteString(enc)
	b, _ := json.Marshal(map[string]any{"type": "file", "path": file, "encoding": "base64", "size": len(body), "content": wrapped.String()})
	return string(b)
}

// testCI is the base's CI workflow in these tests: one job, "build".
const testCI = "on: [push, pull_request]\njobs:\n  build:\n    runs-on: ubuntu-latest\n"

// ciSuiteID is the check suite of the CI workflow's pull_request run on the
// head; checkRunJSON puts check run 11 in it.
const ciSuiteID = 111

func workflowRunsJSON(runs ...map[string]any) string {
	if runs == nil {
		runs = []map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	return string(b)
}

func filesPath(n int) string {
	return fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100&page=%d", repo, prNum, n)
}

func jobsPath(run, n int) string {
	return fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", repo, run, n)
}

// ciRunID is the CI workflow's pull_request run on the head.
const ciRunID = 901

func filesJSON(names ...string) string {
	fs := []map[string]any{}
	for _, n := range names {
		fs = append(fs, map[string]any{"filename": n, "status": "modified"})
	}
	return mustJSON(fs)
}

func jobJSON(id, attempt int, name, status, conclusion string) map[string]any {
	return map[string]any{"id": id, "run_id": ciRunID, "run_attempt": attempt, "name": name, "status": status, "conclusion": conclusion}
}

func jobsJSON(jobs ...map[string]any) string {
	if jobs == nil {
		jobs = []map[string]any{}
	}
	return mustJSON(map[string]any{"total_count": len(jobs), "jobs": jobs})
}

func workflowRunJSON(id int, path, event string, suite int) map[string]any {
	return map[string]any{"id": id, "path": path, "event": event, "head_sha": headSHA, "check_suite_id": suite,
		"pull_requests": []any{map[string]any{"number": prNum, "base": map[string]any{"ref": "main", "sha": baseSHA}}}}
}

func comparePath(branch string) string {
	return fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=1", repo, branch, baseSHA)
}

func repoFile(name string) []byte {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", name))
	if err != nil {
		panic(err)
	}
	return b
}

// approvedAPI is a pull request the live gate approved, with CI green on
// head and base, and the repository's workflow declaration at the base.
func approvedAPI() *fakeAPI {
	at := clock.Add(-10 * time.Minute)
	return &fakeAPI{
		prBodies: []string{prJSONBody(headSHA, goalTitle, goalBody)},
		pages: map[string]page{
			fmt.Sprintf("/repos/%s/compare/%s...%s", repo, baseSHA, headSHA): {body: theDiff},
			checksPath(headSHA, 1): {body: checkRunsJSON(2,
				checkRunJSON(11, "build", headSHA, "completed", "success", "github-actions", at.Add(-time.Minute)),
				checkRunJSON(12, reviewshadow.CogReviewCheck, headSHA, "completed", "success", reviewshadow.CogReviewApp, at.Add(time.Second)))},
			checksPath(baseSHA, 1): {body: checkRunsJSON(1, checkRunJSON(5, "build", baseSHA, "completed", "success", "github-actions", at.Add(-time.Hour)))},
			reviewsPath(1):         {body: reviewsJSON(gateReview("APPROVED", "approve", at))},
			actionsPath(headSHA, 1): {body: workflowRunsJSON(
				workflowRunJSON(900, CIWorkflowFile, "push", 110),
				workflowRunJSON(ciRunID, CIWorkflowFile, "pull_request", ciSuiteID))},
			jobsPath(ciRunID, 1):                  {body: jobsJSON(jobJSON(11, 1, "build", "completed", "success"))},
			filesPath(1):                          {body: filesJSON("x.go", "x_test.go")},
			"/repos/" + repo:                      {body: `{"default_branch":"main"}`},
			comparePath("main"):                   {body: `{"status":"behind"}`},
			contentsPath(WorkflowFile, baseSHA):   {body: contentsJSON(WorkflowFile, repoFile(WorkflowFile))},
			contentsPath(CIWorkflowFile, baseSHA): {body: contentsJSON(CIWorkflowFile, []byte(testCI))},
		},
	}
}

// fakeReviewer records what it was given and returns a canned verdict.
type fakeReviewer struct {
	mu      sync.Mutex
	verdict ReviewerVerdict
	err     error
	class   string
	got     []BlindInput
	prompts []string
}

func (f *fakeReviewer) Review(_ context.Context, in BlindInput) (ReviewerVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, in)
	p, err := BuildPrompt(in)
	if err != nil {
		return ReviewerVerdict{}, err
	}
	f.prompts = append(f.prompts, p)
	return f.verdict, f.err
}
func (f *fakeReviewer) Model() string   { return revModel }
func (f *fakeReviewer) Harness() string { return "fake" }
func (f *fakeReviewer) Class() string {
	if f.class == "" {
		return "local"
	}
	return f.class
}

func approving() *fakeReviewer {
	return &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Approve, Findings: []reviewshadow.Finding{}}}
}

func options(t *testing.T, root string, a, b Reviewer) Options {
	return Options{
		Root: root, Repo: repo, Number: prNum,
		Reviewers: map[string]Reviewer{"blind_a": a, "blind_b": b},
		GateModel: gateM, MaxAge: time.Hour, MaxDiffBytes: DefaultMaxDiffBytes, MaxPages: 5,
		Now:   func() time.Time { return clock },
		Nonce: func() (string, error) { return testNonce, nil },
	}
}

func shadowEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, ".cog", "reviews-shadow"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestRunWritesRecordsAndComparison(t *testing.T) {
	root := t.TempDir()
	res, err := Run(context.Background(), approvedAPI(), options(t, root, approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.Approve || res.Local.Provenance != reviewshadow.FromReviewer || res.Local.Source != reviewshadow.SourceLocal {
		t.Fatalf("local %+v", res.Local)
	}
	if res.Local.Model != revModel || len(res.Local.Reviewers) != 2 || res.Local.Scope != "pr" || res.Local.ReviewerFamily != "fake" || res.Local.Harness != "cog-review-shadow/fake" {
		t.Fatalf("local provenance fields %+v", res.Local)
	}
	if res.GitHub.Verdict != reviewshadow.Approve || res.GitHub.Model != gateM {
		t.Fatalf("github %+v", res.GitHub)
	}
	if !res.Comparison.Agree || len(res.Comparison.Results) != 2 {
		t.Fatalf("comparison %+v", res.Comparison)
	}
	want := []string{headSHA + ".comparison.json", headSHA + ".github.json", headSHA + ".local.json"}
	if got := shadowEntries(t, root); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("store holds %q, want %q", got, want)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".cog", "reviews-shadow", headSHA+".local.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reviewshadow.FromLocal(raw); err != nil {
		t.Fatalf("local record does not read back: %v", err)
	}
	raw, err = os.ReadFile(filepath.Join(root, ".cog", "reviews-shadow", headSHA+".comparison.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cmp reviewshadow.Comparison
	if err := json.Unmarshal(raw, &cmp); err != nil || !cmp.Agree || cmp.Head != headSHA || len(cmp.Results) != 2 {
		t.Fatalf("comparison file %+v (%v)", cmp, err)
	}
	// Nothing outside the shadow store was written.
	var stray []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(p, filepath.Join(root, ".cog", "reviews-shadow")+string(filepath.Separator)) {
			stray = append(stray, p)
		}
		return nil
	})
	if len(stray) != 0 {
		t.Fatalf("wrote outside the shadow store: %q", stray)
	}
	statuses := map[string]StepStatus{}
	for _, s := range res.Steps {
		statuses[s.Name] = s.Status
	}
	if statuses["mechanical"] != StepRan || statuses["gates"] != StepRan || statuses["blind_a"] != StepRan || statuses["escalate"] != StepSkipped {
		t.Fatalf("steps %+v", statuses)
	}
}

func TestRunDryRunWritesNothing(t *testing.T) {
	root := t.TempDir()
	o := options(t, root, approving(), approving())
	o.DryRun = true
	res, err := Run(context.Background(), approvedAPI(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || len(res.Written) != 0 || !res.Comparison.Agree {
		t.Fatalf("dry run result %+v", res)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("dry run wrote %d entries under the root", len(entries))
	}
}

// The blind-input rule: each reviewer's prompt is the fixed header, the
// stated goal and the diff, and holds nothing else the runner was given,
// including the other reviewer's verdict.
func TestBlindInputRule(t *testing.T) {
	a := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Approve, Summary: sentPeer + "-A",
		Findings: []reviewshadow.Finding{{Issue: sentPeer + "-A finding", Severity: "nit"}}}}
	b := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Approve, Summary: sentPeer + "-B",
		Findings: []reviewshadow.Finding{{Issue: sentPeer + "-B finding", Severity: "nit"}}}}
	if _, err := Run(context.Background(), approvedAPI(), options(t, t.TempDir(), a, b)); err != nil {
		t.Fatal(err)
	}
	want := BlindInput{Title: goalTitle, Body: goalBody, Diff: theDiff, Nonce: testNonce}
	for name, r := range map[string]*fakeReviewer{"blind_a": a, "blind_b": b} {
		if len(r.got) != 1 || r.got[0] != want {
			t.Fatalf("%s got %+v, want exactly %+v", name, r.got, want)
		}
		p := r.prompts[0]
		for _, must := range []string{goalTitle, goalBody, theDiff} {
			if !strings.Contains(p, must) {
				t.Errorf("%s: prompt lacks %q", name, must)
			}
		}
		for _, never := range []string{sentAuthor, sentBranch, sentCommitMsg, sentGate, sentCheck, sentPeer, headSHA, baseSHA, gateM} {
			if strings.Contains(p, never) {
				t.Errorf("%s: prompt holds %q", name, never)
			}
		}
		// Strip the goal and the diff: only the fixed template is left.
		rest := strings.Replace(strings.Replace(strings.Replace(p, theDiff, "", 1), goalBody, "", 1), goalTitle, "", 1)
		if empty, _ := BuildPrompt(BlindInput{Nonce: testNonce}); rest != empty {
			t.Errorf("%s: the prompt holds more than the template, goal and diff", name)
		}
	}
}

func TestRunReviewerErrorFailsClosed(t *testing.T) {
	root := t.TempDir()
	bad := &fakeReviewer{err: errors.New("reviewer exploded")}
	res, err := Run(context.Background(), approvedAPI(), options(t, root, approving(), bad))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.Comment || res.Local.Provenance != reviewshadow.Unreviewed {
		t.Fatalf("a failed reviewer did not fail closed: %s/%s", res.Local.Verdict, res.Local.Provenance)
	}
	if reviewshadow.Passes(res.Local, headSHA, time.Hour, clock) {
		t.Fatal("a half-reviewed record passes")
	}
	if res.Comparison.Agree || res.Comparison.Reason == "" || len(res.Comparison.Ignored) != 1 {
		t.Fatalf("an unreviewed record took part in the comparison: %+v", res.Comparison)
	}
	found := false
	for _, f := range res.Local.Evidence {
		found = found || (strings.Contains(f.Issue, "blind_b") && f.Severity == "blocking")
	}
	if !found {
		t.Fatalf("no blocking finding names the failed reviewer: %+v", res.Local.Evidence)
	}
	if len(shadowEntries(t, root)) != 3 {
		t.Fatal("the fail-closed records were not written")
	}
}

// A reviewer whose output is malformed JSON fails closed, through each real
// reviewer's parser.
func TestRunMalformedReviewerOutputFailsClosed(t *testing.T) {
	h := HTTPReviewer{Endpoint: "http://inference.invalid/v1/chat/completions", ModelID: revModel, ClassTok: "local",
		Client: fakeHTTP(200, chatReply("{\"verdict\":\"approve\",")), Timeout: time.Minute}
	res, err := Run(context.Background(), approvedAPI(), options(t, t.TempDir(), approving(), h))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.Comment || res.Local.Provenance != reviewshadow.Unreviewed {
		t.Fatalf("malformed output did not fail closed: %s/%s", res.Local.Verdict, res.Local.Provenance)
	}
}

func TestRunCombine(t *testing.T) {
	changes := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.RequestChanges,
		Findings: []reviewshadow.Finding{{Issue: "broken", Severity: "major"}}}}
	flag := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Approve, Escalate: true, Findings: []reviewshadow.Finding{}}}
	majorApprove := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Approve,
		Findings: []reviewshadow.Finding{{Issue: "bad", Severity: "critical"}}}}
	comment := &fakeReviewer{verdict: ReviewerVerdict{Verdict: reviewshadow.Comment, Findings: []reviewshadow.Finding{}}}
	cases := map[string]struct {
		a, b     Reviewer
		verdict  reviewshadow.Verdict
		escalate bool
	}{
		"one requests changes": {approving(), changes, reviewshadow.RequestChanges, false},
		"one flags":            {flag, approving(), reviewshadow.Comment, true},
		"approve with major":   {majorApprove, approving(), reviewshadow.RequestChanges, false},
		"one comments":         {approving(), comment, reviewshadow.Comment, false},
	}
	for name, c := range cases {
		res, err := Run(context.Background(), approvedAPI(), options(t, t.TempDir(), c.a, c.b))
		if err != nil {
			t.Fatal(err)
		}
		if res.Local.Verdict != c.verdict || res.Local.Escalate != c.escalate || res.Local.Provenance != reviewshadow.FromReviewer {
			t.Errorf("%s: got %s escalate=%v %s", name, res.Local.Verdict, res.Local.Escalate, res.Local.Provenance)
		}
		for _, s := range res.Steps {
			if s.Name == "escalate" && c.escalate != (s.Status == StepNotImplemented) {
				t.Errorf("%s: escalate step %s", name, s.Status)
			}
		}
	}
}

func TestRunMechanicalAndGateFindings(t *testing.T) {
	api := approvedAPI()
	api.prBodies = []string{prJSONBody(headSHA, "add the frobnicator", goalBody)}
	res, err := Run(context.Background(), api, options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.RequestChanges {
		t.Fatalf("a non-conventional title approved: %s", res.Local.Verdict)
	}

	api = approvedAPI()
	at := clock.Add(-10 * time.Minute)
	api.pages[checksPath(headSHA, 1)] = page{body: checkRunsJSON(2,
		checkRunJSON(11, "build", headSHA, "completed", "failure", "github-actions", at),
		checkRunJSON(12, reviewshadow.CogReviewCheck, headSHA, "completed", "success", reviewshadow.CogReviewApp, at.Add(time.Second)))}
	api.pages[jobsPath(ciRunID, 1)] = page{body: jobsJSON(jobJSON(11, 1, "build", "completed", "failure"))}
	res, err = Run(context.Background(), api, options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.RequestChanges {
		t.Fatalf("a red CI check approved: %s", res.Local.Verdict)
	}
	// A red base does not excuse a required check (the reviewer's probe).
	api.pages[checksPath(baseSHA, 1)] = page{body: checkRunsJSON(1,
		checkRunJSON(5, "build", baseSHA, "completed", "failure", "github-actions", at.Add(-time.Hour)))}
	res, err = Run(context.Background(), api, options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict == reviewshadow.Approve {
		t.Fatalf("a required check failing on head and base approved: %+v", res.Local.Evidence)
	}
}

func TestRunDiffOverCapSkipsReviewers(t *testing.T) {
	a, b := approving(), approving()
	o := options(t, t.TempDir(), a, b)
	o.MaxDiffBytes = 10
	res, err := Run(context.Background(), approvedAPI(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.got)+len(b.got) != 0 {
		t.Fatal("a reviewer was given a diff over the cap")
	}
	if res.Local.Provenance != reviewshadow.Unreviewed || res.Local.Verdict != reviewshadow.Comment {
		t.Fatalf("got %s/%s", res.Local.Verdict, res.Local.Provenance)
	}
}

func TestRunRefusesBadOptionsBeforeFetching(t *testing.T) {
	// Reviewers are checked against the workflow read at the base, so these
	// fail after the read, before any reviewer runs.
	for name, mut := range map[string]func(*Options){
		"missing reviewer": func(o *Options) { delete(o.Reviewers, "blind_b") },
		"wrong class":      func(o *Options) { o.Reviewers["blind_a"] = &fakeReviewer{class: "opus"} },
		"stray reviewer":   func(o *Options) { o.Reviewers["gates"] = approving() },
	} {
		a := approving()
		o := options(t, t.TempDir(), a, approving())
		mut(&o)
		if _, err := Run(context.Background(), approvedAPI(), o); err == nil {
			t.Errorf("%s: ran", name)
		}
		if len(a.got) != 0 {
			t.Errorf("%s: a reviewer ran", name)
		}
	}
	cases := map[string]func(*Options){
		"no root":    func(o *Options) { o.Root = " " },
		"no max age": func(o *Options) { o.MaxAge = 0 },
	}
	for name, mut := range cases {
		api := approvedAPI()
		o := options(t, t.TempDir(), approving(), approving())
		mut(&o)
		if _, err := Run(context.Background(), api, o); err == nil {
			t.Errorf("%s: ran", name)
		}
		if len(api.calls) != 0 {
			t.Errorf("%s: fetched before refusing", name)
		}
	}
}

func TestFetchRefusesAMovingHead(t *testing.T) {
	api := approvedAPI()
	api.prBodies = []string{prJSONBody(headSHA, goalTitle, goalBody), prJSONBody(baseSHA, goalTitle, goalBody)}
	if _, err := Fetch(context.Background(), api, repo, prNum, "", 5); err == nil {
		t.Fatal("a head that moved mid-read was accepted")
	}
	if _, err := Fetch(context.Background(), approvedAPI(), repo, prNum, baseSHA, 5); err == nil {
		t.Fatal("a head other than the asked one was accepted")
	}
	if _, err := Fetch(context.Background(), approvedAPI(), repo, prNum, strings.ToUpper(headSHA), 5); err != nil {
		t.Fatalf("the asked head, in upper case, was refused: %v", err)
	}
}

func TestFetchPaginatesEveryList(t *testing.T) {
	at := clock.Add(-10 * time.Minute)
	api := approvedAPI()
	api.pages[checksPath(headSHA, 1)] = page{next: true, body: checkRunsJSON(3,
		checkRunJSON(11, "build", headSHA, "completed", "success", "github-actions", at),
		checkRunJSON(13, "lint", headSHA, "completed", "success", "github-actions", at))}
	api.pages[checksPath(headSHA, 2)] = page{body: checkRunsJSON(3,
		checkRunJSON(12, reviewshadow.CogReviewCheck, headSHA, "completed", "success", reviewshadow.CogReviewApp, at.Add(time.Second)))}
	api.pages[reviewsPath(1)] = page{next: true, body: reviewsJSON(gateReview("CHANGES_REQUESTED", "request_changes", at.Add(-time.Hour)))}
	api.pages[reviewsPath(2)] = page{body: reviewsJSON(gateReview("APPROVED", "approve", at))}
	pr, err := Fetch(context.Background(), api, repo, prNum, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if !pr.HeadCheckRunsComplete || len(pr.HeadCheckRuns) != 3 || !pr.ReviewsComplete || len(pr.Reviews) != 2 {
		t.Fatalf("pages not all read: %d checks (%v), %d reviews (%v)", len(pr.HeadCheckRuns), pr.HeadCheckRunsComplete, len(pr.Reviews), pr.ReviewsComplete)
	}
	// The gate's verdict sat on page two of both lists.
	if r := GitHubRecord(pr, gateM, ""); r.Verdict != reviewshadow.Approve {
		t.Fatalf("the second pages were not used: %s", r.Verdict)
	}
	sawAll := false
	for _, c := range api.calls {
		sawAll = sawAll || strings.Contains(c, "check-runs?filter=all&per_page=100&page=2")
	}
	if !sawAll {
		t.Fatalf("check runs not read with filter=all, page 2: %q", api.calls)
	}
}

func TestFetchIncompleteListsFailClosed(t *testing.T) {
	at := clock.Add(-10 * time.Minute)
	gate := checkRunJSON(12, reviewshadow.CogReviewCheck, headSHA, "completed", "success", reviewshadow.CogReviewApp, at.Add(time.Second))
	build := checkRunJSON(11, "build", headSHA, "completed", "success", "github-actions", at)
	cases := map[string]func(*fakeAPI){
		// GitHub says three exist; two arrived and no next link.
		"check count short": func(a *fakeAPI) {
			a.pages[checksPath(headSHA, 1)] = page{body: checkRunsJSON(3, build, gate)}
		},
		// Every page claims another: the cap stops the walk.
		"check page cap": func(a *fakeAPI) {
			for n := 1; n <= 2; n++ {
				a.pages[checksPath(headSHA, n)] = page{next: true, body: checkRunsJSON(9, build, gate)}
			}
		},
		"empty check page with next": func(a *fakeAPI) {
			a.pages[checksPath(headSHA, 1)] = page{next: true, body: checkRunsJSON(2)}
		},
		"review page cap": func(a *fakeAPI) {
			for n := 1; n <= 2; n++ {
				a.pages[reviewsPath(n)] = page{next: true, body: reviewsJSON(gateReview("APPROVED", "approve", at))}
			}
		},
		"empty review page with next": func(a *fakeAPI) {
			a.pages[reviewsPath(1)] = page{next: true, body: reviewsJSON()}
		},
	}
	for name, mut := range cases {
		api := approvedAPI()
		mut(api)
		pr, err := Fetch(context.Background(), api, repo, prNum, "", 2)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pr.HeadCheckRunsComplete && pr.ReviewsComplete {
			t.Errorf("%s: marked complete", name)
		}
		r := GitHubRecord(pr, gateM, "")
		if r.Verdict != reviewshadow.Comment || r.Provenance != reviewshadow.Unreviewed {
			t.Errorf("%s: an incomplete read gave %s/%s", name, r.Verdict, r.Provenance)
		}
	}
}

func TestFetchErrorsAbort(t *testing.T) {
	for name, path := range map[string]string{
		"diff":    fmt.Sprintf("/repos/%s/compare/%s...%s", repo, baseSHA, headSHA),
		"checks":  checksPath(headSHA, 1),
		"reviews": reviewsPath(1),
	} {
		api := approvedAPI()
		api.pages[path] = page{err: errors.New("boom")}
		if _, err := Fetch(context.Background(), api, repo, prNum, "", 5); err == nil {
			t.Errorf("%s: a failed read was not an error", name)
		}
	}
	if _, err := Fetch(context.Background(), approvedAPI(), "not a repo", prNum, "", 5); err == nil {
		t.Error("a malformed repo was accepted")
	}
}

func TestGates(t *testing.T) {
	at := clock
	runIn := func(id, suite int64, app, name, status, conclusion string) CheckRun {
		c := CheckRun{ID: id}
		c.CheckSuite.ID = suite
		c.Name, c.Status, c.Conclusion, c.CompletedAt = name, status, conclusion, at
		c.App.Slug = app
		return c
	}
	// run is a github-actions check in suite 1, the CI pull_request run's.
	run := func(id int64, name, status, conclusion string) CheckRun {
		return runIn(id, 1, ciApp, name, status, conclusion)
	}
	ours := RunPR{Number: prNum}
	ours.Base.Ref = "main"
	wfRun := func(id, suite int64, path, event string) WorkflowRun {
		return WorkflowRun{ID: id, Path: path, Event: event, HeadSHA: headSHA, CheckSuiteID: suite, PullRequests: []RunPR{ours}}
	}
	// Suite 1 is the ci.yml pull_request run's, 2 its push run's, 4 the
	// live gate's pr-review.yml run's.
	ciRun := []WorkflowRun{wfRun(50, 2, CIWorkflowFile, "push"), wfRun(51, 1, CIWorkflowFile, "pull_request"), wfRun(60, 4, LiveGateWorkflowFile, "pull_request")}
	gate := func(id int64, name, conclusion string) CheckRun {
		return runIn(id, 4, ciApp, name, "completed", conclusion)
	}
	sev := func(fs []reviewshadow.Finding) string {
		var s []string
		for _, f := range fs {
			s = append(s, f.Severity)
		}
		return strings.Join(s, ",")
	}
	build := []RequiredCheck{{Name: "build"}}
	three := []RequiredCheck{{Name: "build"}, {Name: "test"}, {Name: "lint"}}
	// withJobs gives a PR the CI run (suite 1) and the given jobs.
	withJobs := func(jobs []Job, runs ...CheckRun) PR {
		r := ciRun[1]
		return PR{HeadSHA: headSHA, HeadCheckRunsComplete: true, HeadCheckRuns: runs, HeadWorkflowRunsComplete: true, HeadWorkflowRuns: ciRun,
			CIRun: &r, CIJobs: jobs, CIJobsComplete: true}
	}
	// head makes every github-actions check in suite 1 a real job of the
	// CI run, at attempt 1.
	head := func(runs ...CheckRun) PR {
		var jobs []Job
		for _, c := range runs {
			if c.App.Slug == ciApp && c.CheckSuite.ID == 1 {
				jobs = append(jobs, Job{ID: c.ID, RunID: 51, RunAttempt: 1, Name: c.Name, Status: c.Status, Conclusion: c.Conclusion})
			}
		}
		return withJobs(jobs, runs...)
	}
	job := func(id int64, attempt int, name, conclusion string) Job {
		return Job{ID: id, RunID: 51, RunAttempt: attempt, Name: name, Status: "completed", Conclusion: conclusion}
	}
	cases := map[string]struct {
		pr       PR
		baseline bool
		required []RequiredCheck
		want     string
	}{
		"green":         {head(run(1, "build", "completed", "success"), run(2, "x", "completed", "skipped")), true, build, ""},
		"only the gate": {head(gate(1, reviewshadow.CogReviewCheck, "success"), gate(2, "review-agent", "success")), true, build, "blocking"},
		"only the live gate's three checks": {head(
			gate(1, reviewshadow.CogReviewCheck, "success"), gate(2, "review-agent", "success"), gate(3, "mechanical", "success")), true, build, "blocking"},
		"the live gate's failures are not CI": {head(run(1, "build", "completed", "success"),
			gate(2, reviewshadow.CogReviewCheck, "failure"), gate(3, "review-agent", "failure"), gate(4, "mechanical", "failure"),
			// The API-written verdict check may sit in a suite no run names.
			runIn(5, 99, ciApp, reviewshadow.CogReviewCheck, "completed", "failure")), true, build, ""},
		// A check that only shares a live-gate name is judged (the reviewer's
		// probe: a failing third-party "mechanical").
		"third-party mechanical fails":                     {head(run(1, "build", "completed", "success"), runIn(2, 8, "some-app", "mechanical", "completed", "failure")), true, build, "major"},
		"third-party mechanical in the gate's suite fails": {head(run(1, "build", "completed", "success"), runIn(2, 4, "some-app", "mechanical", "completed", "failure")), true, build, "major"},
		"third-party cog-review fails":                     {head(run(1, "build", "completed", "success"), runIn(2, 99, "some-app", reviewshadow.CogReviewCheck, "completed", "failure")), true, build, "major"},
		"another workflow's mechanical fails":              {head(run(1, "build", "completed", "success"), runIn(2, 2, ciApp, "mechanical", "completed", "failure")), true, build, "major"},
		"another workflow's cog-review fails":              {head(run(1, "build", "completed", "success"), runIn(2, 2, ciApp, reviewshadow.CogReviewCheck, "completed", "failure")), true, build, "major"},
		// The ci.yml run must be tied to this pull request against the
		// default branch (the reviewer's probe).
		"ci run of another pull request and base": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			r := wfRun(51, 1, CIWorkflowFile, "pull_request")
			evil := RunPR{Number: 999}
			evil.Base.Ref = "evil"
			r.PullRequests = []RunPR{evil}
			p.HeadWorkflowRuns = []WorkflowRun{r}
			return p
		}(), true, build, "blocking"},
		"ci run tied to no pull request": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			r := wfRun(51, 1, CIWorkflowFile, "pull_request")
			r.PullRequests = []RunPR{}
			p.HeadWorkflowRuns = []WorkflowRun{r}
			return p
		}(), true, build, "blocking"},
		"ci run of another pull request against the default branch": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			r := wfRun(51, 1, CIWorkflowFile, "pull_request")
			r.PullRequests[0].Number = prNum + 1
			p.HeadWorkflowRuns = []WorkflowRun{r}
			return p
		}(), true, build, "blocking"},
		"ci run for this pull request against another base": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			r := wfRun(51, 1, CIWorkflowFile, "pull_request")
			r.PullRequests[0].Base.Ref = "release"
			p.HeadWorkflowRuns = []WorkflowRun{r}
			return p
		}(), true, build, "blocking"},
		"a required check is missing": {head(run(1, "build", "completed", "success")), true, []RequiredCheck{{Name: "build"}, {Name: "test"}}, "blocking"},
		"no required list":            {head(run(1, "build", "completed", "success")), true, nil, "blocking"},
		"another app's build":         {head(runIn(1, 1, "some-app", "build", "completed", "success")), true, build, "blocking"},
		// The reviewer's probes: required jobs skipped (if: false), and
		// required names supplied only by another workflow's suite.
		"required jobs skipped": {head(run(1, "build", "completed", "skipped"), run(2, "test", "completed", "skipped"), run(3, "lint", "completed", "neutral")), true, three, "major,major,major"},
		"names from another suite only": {head(runIn(1, 77, ciApp, "build", "completed", "success"),
			runIn(2, 77, ciApp, "test", "completed", "success"), runIn(3, 77, ciApp, "lint", "completed", "success")), true, three, "blocking,blocking,blocking"},
		"push suite skips a job": {head(run(1, "build", "completed", "success"), runIn(2, 2, ciApp, "build", "completed", "skipped")), true, build, ""},
		"no ci run": {PR{HeadSHA: headSHA, HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")},
			HeadWorkflowRunsComplete: true, HeadWorkflowRuns: []WorkflowRun{wfRun(50, 1, CIWorkflowFile, "push")}}, true, build, "blocking"},
		"ci from another file": {PR{HeadSHA: headSHA, HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")},
			HeadWorkflowRunsComplete: true, HeadWorkflowRuns: []WorkflowRun{wfRun(51, 1, ".github/workflows/mine.yml", "pull_request")}}, true, build, "blocking"},
		"workflow runs unread": {PR{HeadSHA: headSHA, HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")},
			HeadWorkflowRuns: ciRun}, true, build, "blocking"},
		"newest ci run wins": {func() PR {
			r := wfRun(52, 3, CIWorkflowFile, "pull_request")
			return PR{HeadSHA: headSHA, HeadCheckRunsComplete: true,
				HeadCheckRuns:            []CheckRun{run(1, "build", "completed", "success"), runIn(2, 3, ciApp, "build", "completed", "success"), runIn(3, 3, ciApp, "lint", "completed", "success")},
				HeadWorkflowRunsComplete: true, HeadWorkflowRuns: append(append([]WorkflowRun{}, ciRun...), r),
				CIRun: &r, CIJobs: []Job{{ID: 2, RunID: 52, RunAttempt: 1, Name: "build", Status: "completed", Conclusion: "success"}, {ID: 3, RunID: 52, RunAttempt: 1, Name: "lint", Status: "completed", Conclusion: "success"}},
				CIJobsComplete: true}
		}(), false, []RequiredCheck{{Name: "build"}, {Name: "lint"}}, ""},
		// The reviewer's probe: a newer same-named check in the CI suite
		// that is no job of the run cannot stand in for the failed job.
		"forged check in the ci suite": {withJobs([]Job{job(1, 1, "build", "failure")},
			run(1, "build", "completed", "failure"), run(2, "build", "completed", "success")), false, build, "major,blocking"},
		"re-run attempt fixed it": {withJobs([]Job{job(1, 1, "build", "failure"), job(2, 2, "build", "success")},
			run(1, "build", "completed", "failure"), run(2, "build", "completed", "success")), false, build, ""},
		"re-run attempt broke it": {withJobs([]Job{job(1, 1, "build", "success"), job(2, 2, "build", "failure")},
			run(1, "build", "completed", "success"), run(2, "build", "completed", "failure")), false, build, "major"},
		"job without its check run": {withJobs([]Job{job(7, 1, "build", "success")},
			run(1, "build", "completed", "success")), false, build, "blocking,blocking"},
		"job's check run elsewhere": {withJobs([]Job{job(1, 1, "build", "success")},
			runIn(1, 9, ciApp, "build", "completed", "success")), false, build, "blocking"},
		"job and check run disagree": {withJobs([]Job{job(1, 1, "build", "success")},
			run(1, "build", "completed", "failure")), false, build, "blocking"},
		"jobs unread": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			p.CIJobsComplete = false
			return p
		}(), false, build, "blocking"},
		"no job list for this run": {func() PR {
			p := head(run(1, "build", "completed", "success"))
			p.CIRun = nil
			return p
		}(), false, build, "blocking"},
		"required name failing in another suite, base red": {withBase(head(run(1, "build", "completed", "success"), runIn(2, 2, ciApp, "build", "completed", "failure")), true, run(3, "build", "completed", "failure")), true, build, "major"},
		"non-required baseline failure":                    {withBase(head(run(1, "build", "completed", "success"), run(2, "x", "completed", "failure")), true, run(3, "x", "completed", "failure")), true, build, "minor"},
		"reusable job ran":                                 {head(run(1, "fixture-hygiene / hygiene", "completed", "success")), true, []RequiredCheck{{Name: "fixture-hygiene", Prefix: true}}, ""},
		"reusable job skipped":                             {head(run(1, "fixture-hygiene / hygiene", "completed", "skipped")), true, []RequiredCheck{{Name: "fixture-hygiene", Prefix: true}}, "major"},
		"reusable job missing":                             {head(run(1, "fixture-hygiene", "completed", "success")), true, []RequiredCheck{{Name: "fixture-hygiene", Prefix: true}}, "blocking"},
		"same name, other suite fails":                     {head(runIn(1, 9, ciApp, "build", "completed", "failure"), run(2, "build", "completed", "success")), false, build, "major"},
		"another app fails with the same name":             {head(run(2, "build", "completed", "success"), runIn(3, 9, "some-app", "build", "completed", "failure")), false, build, "major"},
		"incomplete":                                       {PR{HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")}}, true, build, "blocking"},
		"pending":                                          {head(run(1, "build", "in_progress", "")), true, build, "major"},
		"rerun fixed it":                                   {head(run(2, "build", "completed", "success"), run(1, "build", "completed", "failure")), true, build, ""},
		"rerun broke it":                                   {head(run(1, "build", "completed", "success"), run(2, "build", "completed", "failure")), true, build, "major"},
		"new failure":                                      {withBase(head(run(1, "build", "completed", "failure")), true, run(1, "build", "completed", "success")), true, build, "major"},
		"required baseline failure":                        {withBase(head(run(1, "build", "completed", "failure")), true, run(1, "build", "completed", "timed_out")), true, build, "major"},
		"baseline off":                                     {withBase(head(run(1, "build", "completed", "failure")), true, run(1, "build", "completed", "failure")), false, build, "major"},
		"base list unreadable":                             {withBase(head(run(1, "build", "completed", "failure")), false, run(1, "build", "completed", "failure")), true, build, "major"},
	}
	for name, c := range cases {
		if c.pr.Number == 0 {
			c.pr.Number, c.pr.DefaultBranch = prNum, "main"
		}
		if got := sev(gates(c.pr, c.baseline, c.required)); got != c.want {
			t.Errorf("%s: severities %q, want %q (%v)", name, got, c.want, gates(c.pr, c.baseline, c.required))
		}
	}
}

func withBase(pr PR, complete bool, runs ...CheckRun) PR {
	pr.BaseCheckRunsComplete, pr.BaseCheckRuns = complete, runs
	return pr
}

// The repository's real ci.yml, against the check names GitHub gives its
// jobs on a pull request head.
func TestCIChecksReadsTheRepoWorkflow(t *testing.T) {
	got, err := CIChecks(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range got {
		names = append(names, r.String())
	}
	if want := "build,changelog,e2e,fixture-hygiene / *,lint,test,windows-build"; strings.Join(names, ",") != want {
		t.Fatalf("ci.yml requires %v, want %s", names, want)
	}
	seen := []string{"build", "windows-build", "test", "lint", "e2e", "changelog", "fixture-hygiene / hygiene"}
	var runs []CheckRun
	for i, n := range seen {
		c := CheckRun{ID: int64(i + 1)}
		c.CheckSuite.ID = 1
		c.Name, c.Status, c.Conclusion, c.App.Slug = n, "completed", "success", ciApp
		runs = append(runs, c)
	}
	var jobs []Job
	for _, c := range runs {
		jobs = append(jobs, Job{ID: c.ID, RunID: 1, RunAttempt: 1, Name: c.Name, Status: c.Status, Conclusion: c.Conclusion})
	}
	ci := WorkflowRun{ID: 1, Path: CIWorkflowFile, Event: "pull_request", HeadSHA: headSHA, CheckSuiteID: 1, PullRequests: []RunPR{{Number: prNum}}}
	ci.PullRequests[0].Base.Ref = "main"
	pr := PR{Number: prNum, DefaultBranch: "main", HeadSHA: headSHA, HeadCheckRunsComplete: true, HeadCheckRuns: runs, HeadWorkflowRunsComplete: true,
		HeadWorkflowRuns: []WorkflowRun{ci}, CIRun: &ci, CIJobs: jobs, CIJobsComplete: true}
	if fs := gates(pr, true, got); len(fs) != 0 {
		t.Fatalf("the names GitHub reports for ci.yml do not satisfy it: %+v", fs)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"matrix":     "jobs:\n  test:\n    strategy:\n      matrix:\n        go: [1, 2]\n",
		"expression": "jobs:\n  test:\n    name: test ${{ matrix.go }}\n",
		"gate name":  "jobs:\n  mechanical:\n    runs-on: x\n",
		"no jobs":    "on: push\n",
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".yml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := CIChecks(p); err == nil {
			t.Errorf("%s: accepted, checks %v", name, got)
		}
	}
	got, err = ParseCIChecks([]byte("on: pull_request\njobs:\n  a:\n    name: Alpha\n  b:\n    runs-on: x\n  c:\n    uses: o/r/.github/workflows/x.yml@main\n"), "named.yml")
	if err != nil || fmt.Sprint(got) != "[Alpha b c / *]" {
		t.Fatalf("named jobs: %v %v", got, err)
	}
}

func TestMechanical(t *testing.T) {
	goOnly := "diff --git a/x.go b/x.go\n+++ b/x.go\n"
	type file = PRFile
	f := func(name string) PRFile { return PRFile{Filename: name, Status: "modified"} }
	for name, c := range map[string]struct {
		title, diff string
		files       []PRFile
		want        string
	}{
		"clean":                            {goalTitle, theDiff, []file{f("x.go"), f("x_test.go")}, ""},
		"bad title":                        {"Add stuff", theDiff, []file{f("x.go"), f("x_test.go")}, "major"},
		"empty diff":                       {goalTitle, "", nil, "major"},
		"no tests":                         {goalTitle, goOnly, []file{f("x.go")}, "minor"},
		"docs only":                        {"docs: words", "diff --git a/README.md b/README.md\n", []file{f("README.md")}, ""},
		"scope, bang":                      {"feat(review/x)!: y", theDiff, []file{f("x.go"), f("x_test.go")}, ""},
		"ci changed":                       {"ci: x", "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n", []file{f(".github/workflows/ci.yml")}, "blocking"},
		"ci renamed":                       {"ci: x", "diff --git a/.github/workflows/ci.yml b/ci-old.yml\n", []file{{Filename: "ci-old.yml", PreviousFilename: ".github/workflows/ci.yml", Status: "renamed"}}, "blocking"},
		"new workflow":                     {"ci: x", "diff --git a/.github/workflows/mine.yml b/.github/workflows/mine.yml\n", []file{f(".github/workflows/mine.yml")}, "blocking"},
		"other .github":                    {"docs: x", "diff --git a/.github/CODEOWNERS b/.github/CODEOWNERS\n", []file{f(".github/CODEOWNERS")}, "blocking"},
		"ci script":                        {"ci: x", "diff --git a/scripts/ci/check.sh b/scripts/ci/check.sh\n", []file{f("scripts/ci/check.sh")}, "blocking"},
		"other script":                     {"chore: x", "diff --git a/scripts/other.sh b/scripts/other.sh\n", []file{f("scripts/other.sh")}, ""},
		"workflow declaration":             {"chore: x", "diff --git a/.cog/workflows/blind-review.hcl b/.cog/workflows/blind-review.hcl\n", []file{f(".cog/workflows/blind-review.hcl")}, "blocking"},
		"workflow declaration in a header": {"chore: x", "diff --git a/.cog/workflows/x.hcl b/.cog/workflows/x.hcl\n", []file{f("x.md")}, "blocking"},
		"other .cog file":                  {"chore: x", "diff --git a/.cog/notes.md b/.cog/notes.md\n", []file{f(".cog/notes.md")}, ""},
		"scripts/cix is not scripts/ci":    {"chore: x", "diff --git a/scripts/cix/a b/scripts/cix/a\n", []file{f("scripts/cix/a")}, ""},
		// A plain diff header names a workflow the files list lacks (the
		// reviewer's probe).
		"workflow only in a plain header": {"ci: x", "diff --git a/.github/workflows/x.yml b/.github/workflows/x.yml\n", []file{f("x.md")}, "blocking"},
		"workflow only in the a/ side":    {"ci: x", "diff --git a/.github/workflows/x.yml b/x.yml\n", []file{f("x.yml")}, "blocking"},
		"workflow only in the b/ side":    {"ci: x", "diff --git a/x.yml b/.github/workflows/x.yml\n", []file{f("x.yml")}, "blocking"},
		// The files API names the path even when the diff header hides it.
		"workflow only in the files list": {"ci: x", "diff --git a/x b/x\n", []file{f(".github/workflows/é.yml")}, "blocking"},
		// A quoted header counts as a workflow change even when the files
		// list says otherwise (the reviewer's probe).
		"quoted header": {"feat(x): y", "diff --git \"a/.github/workflows/\\303\\251.yml\" \"b/.github/workflows/\\303\\251.yml\"\nnew file mode 100644\n", []file{f("docs/x.md")}, "blocking"},
		"tab in header": {"feat(x): y", "diff --git a/x\ty b/x\ty\n", []file{f("docs/x.md")}, "blocking"},
		"files unread":  {goalTitle, theDiff, nil, "blocking,major"},
	} {
		pr := PR{Title: c.title, Diff: c.diff, Files: c.files, FilesComplete: name != "files unread"}
		var sevs []string
		for _, f := range mechanical(pr) {
			sevs = append(sevs, f.Severity)
		}
		if got := strings.Join(sevs, ","); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	// The real quoted-path diff git wrote for two new workflow files.
	real := "diff --git \"a/.github/workflows/a\\\"b.yml\" \"b/.github/workflows/a\\\"b.yml\"\nnew file mode 100644\nindex 0000000..7eb333f\n--- /dev/null\n+++ \"b/.github/workflows/a\\\"b.yml\"\n@@ -0,0 +1 @@\n+on: pull_request\n" +
		"diff --git \"a/.github/workflows/\\303\\251.yml\" \"b/.github/workflows/\\303\\251.yml\"\nnew file mode 100644\nindex 0000000..7eb333f\n--- /dev/null\n+++ \"b/.github/workflows/\\303\\251.yml\"\n@@ -0,0 +1 @@\n+on: pull_request\n" +
		"diff --git a/x.go b/x.go\nnew file mode 100644\nindex 0000000..587be6b\n--- /dev/null\n+++ b/x.go\n@@ -0,0 +1 @@\n+x\n"
	if n := diffFileCount(real); n != 3 {
		t.Fatalf("the real diff counts %d files, want 3", n)
	}
	blocked := false
	for _, f := range mechanical(PR{Title: "feat(x): y", Diff: real, Files: []PRFile{f("x.go")}, FilesComplete: true}) {
		blocked = blocked || f.Severity == "blocking"
	}
	if !blocked {
		t.Fatal("the real quoted-path diff was not blocked")
	}
}

// Input holding the run's nonce is never reviewed.
func TestRunRefusesInputHoldingTheNonce(t *testing.T) {
	a, b := approving(), approving()
	api := approvedAPI()
	api.prBodies = []string{prJSONBody(headSHA, goalTitle, goalBody+" "+testNonce)}
	res, err := Run(context.Background(), api, options(t, t.TempDir(), a, b))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.got)+len(b.got) != 0 {
		t.Fatal("a reviewer was given input holding the nonce")
	}
	if res.Local.Provenance != reviewshadow.Unreviewed || !hasFinding(res.Local, "nonce") {
		t.Fatalf("got %s/%s %+v", res.Local.Verdict, res.Local.Provenance, res.Local.Evidence)
	}
	// Each run draws its own nonce by default.
	o := options(t, t.TempDir(), approving(), approving())
	o.Nonce = nil
	if _, err := Run(context.Background(), approvedAPI(), o); err != nil {
		t.Fatal(err)
	}
}

func hasFinding(r reviewshadow.Record, word string) bool {
	for _, f := range r.Evidence {
		if strings.Contains(f.Issue, word) && f.Severity == "blocking" {
			return true
		}
	}
	return false
}

// A diff that may have been cut by GitHub's compare is never reviewed.
func TestRunRefusesATruncatedDiff(t *testing.T) {
	for name, files := range map[string]int{
		"counts differ":    3,
		"at compare limit": CompareFileLimit,
		"no count":         -1,
	} {
		a, b := approving(), approving()
		api := approvedAPI()
		api.prBodies = []string{prJSONFiles(headSHA, goalTitle, goalBody, files)}
		res, err := Run(context.Background(), api, options(t, t.TempDir(), a, b))
		if err != nil {
			t.Fatal(err)
		}
		if len(a.got)+len(b.got) != 0 {
			t.Errorf("%s: a reviewer was given the diff", name)
		}
		if res.Local.Provenance != reviewshadow.Unreviewed || !hasFinding(res.Local, "files") && !hasFinding(res.Local, "file count") {
			t.Errorf("%s: got %s/%s %+v", name, res.Local.Verdict, res.Local.Provenance, res.Local.Evidence)
		}
	}
	if n := diffFileCount(theDiff); n != 2 {
		t.Fatalf("diffFileCount = %d", n)
	}
}

// The combine step must need each blind review once and the checks too: a
// workflow whose combine needs one reviewer twice, or skips a check, would
// approve on one reviewer's verdict alone.
func TestCombineNeedsEveryStepOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".cog", "workflows", "blind-review.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	const full = `needs = ["mechanical", "gates", "blind_a", "blind_b"]`
	if !strings.Contains(string(raw), full) {
		t.Fatalf("the workflow's combine needs changed; update this test")
	}
	for name, needs := range map[string]string{
		"one blind twice": `needs = ["blind_a", "blind_a"]`,
		"duplicate":       `needs = ["mechanical", "gates", "blind_a", "blind_b", "blind_a"]`,
		"no gates":        `needs = ["mechanical", "blind_a", "blind_b"]`,
		"no mechanical":   `needs = ["gates", "blind_a", "blind_b"]`,
		"one blind":       `needs = ["mechanical", "gates", "blind_a"]`,
	} {
		p := filepath.Join(t.TempDir(), "wf.hcl")
		if err := os.WriteFile(p, []byte(strings.Replace(string(raw), full, needs, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWorkflow(p); err == nil {
			t.Errorf("%s: the workflow loaded", name)
		}
	}
	// checkPlan refuses the same, for a declaration built some other way.
	o := options(t, t.TempDir(), approving(), approving())
	for name, mutate := range map[string]func(*reviewshadow.WorkflowDecl){
		"one blind twice": func(w *reviewshadow.WorkflowDecl) { setNeeds(w, []string{"blind_a", "blind_a"}) },
		"no gates":        func(w *reviewshadow.WorkflowDecl) { setNeeds(w, []string{"mechanical", "blind_a", "blind_b"}) },
		"duplicate": func(w *reviewshadow.WorkflowDecl) {
			setNeeds(w, []string{"mechanical", "gates", "blind_a", "blind_b", "blind_a"})
		},
		"no gates or mechanical step": func(w *reviewshadow.WorkflowDecl) {
			var keep []reviewshadow.StepDecl
			for _, s := range w.Steps {
				if s.Uses != usesGates && s.Uses != usesMechanical {
					keep = append(keep, s)
				}
			}
			w.Steps = keep
			setNeeds(w, []string{"blind_a", "blind_b"})
		},
		"two gates steps": func(w *reviewshadow.WorkflowDecl) {
			w.Steps = append([]reviewshadow.StepDecl{{Name: "gates2", Uses: usesGates}}, w.Steps...)
			setNeeds(w, []string{"gates2", "mechanical", "gates", "blind_a", "blind_b"})
		},
	} {
		w := workflow(t)
		w.Steps = append(w.Steps[:0:0], w.Steps...)
		mutate(&w)
		if err := o.checkPlan(w, []RequiredCheck{{Name: "build"}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := o.checkPlan(workflow(t), []RequiredCheck{{Name: "build"}}); err != nil {
		t.Fatalf("the repository's workflow was refused: %v", err)
	}
	if err := o.checkPlan(workflow(t), nil); err == nil {
		t.Fatal("accepted no required CI checks")
	}
	root := t.TempDir()
	// And combine counts each step once: one approving reviewer named twice
	// is one blind review, not two, so the record is unreviewed.
	ok := ReviewerVerdict{Verdict: reviewshadow.Approve, Findings: []reviewshadow.Finding{}}
	outs := map[string]*stepOut{"blind_a": {uses: usesAI, status: StepRan, model: "m-a", verdict: &ok}}
	rec := combine(reviewshadow.StepDecl{Name: "combine", Uses: usesCombine, Needs: []string{"blind_a", "blind_a"}}, outs, headSHA, options(t, root, approving(), approving()))
	if rec.Verdict == reviewshadow.Approve || rec.Provenance != reviewshadow.Unreviewed || len(rec.Reviewers) != 1 {
		t.Fatalf("one reviewer named twice gave %s/%s %v", rec.Verdict, rec.Provenance, rec.Reviewers)
	}
}

func setNeeds(w *reviewshadow.WorkflowDecl, needs []string) {
	for i := range w.Steps {
		if w.Steps[i].Uses == usesCombine {
			w.Steps[i].Needs = needs
		}
	}
}

// Only the live gate's own checks on the head is no CI at all.
func TestRunBlocksWhenOnlyTheLiveGateRan(t *testing.T) {
	api := approvedAPI()
	at := clock.Add(-30 * time.Minute)
	api.pages[checksPath(headSHA, 1)] = page{body: checkRunsJSON(3,
		checkRunJSON(12, reviewshadow.CogReviewCheck, headSHA, "completed", "success", reviewshadow.CogReviewApp, at),
		checkRunJSON(13, "review-agent", headSHA, "completed", "success", "github-actions", at),
		checkRunJSON(14, "mechanical", headSHA, "completed", "success", "github-actions", at))}
	o := options(t, t.TempDir(), approving(), approving())
	o.DryRun = true
	res, err := Run(context.Background(), api, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict == reviewshadow.Approve {
		t.Fatalf("approved with only the live gate's checks: %+v", res.Local)
	}
}

// What judges the head is read at the base. A head that rewrites the
// workflow declaration or the CI workflow changes nothing: the runner never
// asks for the head's version, and the base's requirements apply.
func TestRunReadsWorkflowAndCIAtTheBase(t *testing.T) {
	noGates := strings.Replace(strings.Replace(string(repoFile(WorkflowFile)),
		"  step \"gates\" {\n    uses     = \"review/gates\"\n    baseline = true\n  }\n", "", 1),
		`needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["mechanical", "blind_a", "blind_b"]`, 1)
	api := approvedAPI()
	api.pages[contentsPath(WorkflowFile, headSHA)] = page{body: contentsJSON(WorkflowFile, []byte(noGates))}
	api.pages[contentsPath(CIWorkflowFile, headSHA)] = page{body: contentsJSON(CIWorkflowFile, []byte("jobs:\n  nothing:\n    runs-on: x\n"))}
	// The base requires test as well as build; the head ran only build.
	api.pages[contentsPath(CIWorkflowFile, baseSHA)] = page{body: contentsJSON(CIWorkflowFile, []byte(testCI+"  test:\n    runs-on: ubuntu-latest\n"))}
	o := options(t, t.TempDir(), approving(), approving())
	o.DryRun = true
	res, err := Run(context.Background(), api, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.Contains(c, "ref="+headSHA) {
			t.Fatalf("read a file at the head: %s", c)
		}
	}
	gated := false
	for _, s := range res.Steps {
		gated = gated || s.Uses == usesGates
	}
	if !gated || res.Local.Verdict == reviewshadow.Approve || fmt.Sprint(res.RequiredChecks) != "[build test]" {
		t.Fatalf("the head's files were used: steps %+v, required %v, verdict %s", res.Steps, res.RequiredChecks, res.Local.Verdict)
	}
	// A base declaration the runner refuses stops the run.
	api = approvedAPI()
	api.pages[contentsPath(WorkflowFile, baseSHA)] = page{body: contentsJSON(WorkflowFile, []byte(noGates))}
	if _, err := Run(context.Background(), api, o); err == nil {
		t.Fatal("ran a base workflow with no gates step")
	}
}

func TestFetchContentsRefusals(t *testing.T) {
	good := []byte("jobs: {}\n")
	for name, body := range map[string]string{
		"a directory":  `[{"type":"file","path":"x"}]`,
		"a symlink":    `{"type":"symlink","path":".github/workflows/ci.yml","encoding":"base64","size":1,"content":"eA=="}`,
		"another path": strings.Replace(contentsJSON(CIWorkflowFile, good), CIWorkflowFile, "other.yml", 1),
		"no encoding":  `{"type":"file","path":".github/workflows/ci.yml","encoding":"none","size":5000000,"content":""}`,
		"too big":      contentsJSON(CIWorkflowFile, make([]byte, maxContentBytes+1)),
		"size lies":    strings.Replace(contentsJSON(CIWorkflowFile, good), `"size":9`, `"size":3`, 1),
		"not base64":   `{"type":"file","path":".github/workflows/ci.yml","encoding":"base64","size":3,"content":"!!!"}`,
	} {
		api := &fakeAPI{pages: map[string]page{contentsPath(CIWorkflowFile, baseSHA): {body: body}}}
		if b, err := fetchContents(context.Background(), api, repo, CIWorkflowFile, baseSHA); err == nil {
			t.Errorf("%s: read %q", name, b)
		}
	}
	api := &fakeAPI{pages: map[string]page{contentsPath(CIWorkflowFile, baseSHA): {body: contentsJSON(CIWorkflowFile, good)}}}
	if b, err := fetchContents(context.Background(), api, repo, CIWorkflowFile, baseSHA); err != nil || string(b) != string(good) {
		t.Fatalf("a plain file: %q %v", b, err)
	}
}

// A list that shifts between pages repeats a run; the repeat cannot stand
// in for the run never seen (the reviewer's probe).
func TestCheckRunsDeduplicateAcrossPages(t *testing.T) {
	at := clock.Add(-time.Hour)
	var p1 []map[string]any
	for i := 0; i < 100; i++ {
		p1 = append(p1, checkRunJSON(1000-i, fmt.Sprintf("c%d", i), headSHA, "completed", "success", "github-actions", at))
	}
	p2 := []map[string]any{p1[99], checkRunJSON(800, "c100", headSHA, "completed", "success", "github-actions", at)}
	api := &fakeAPI{pages: map[string]page{
		checksPath(headSHA, 1): {body: checkRunsJSON(101, p1...), next: true},
		checksPath(headSHA, 2): {body: checkRunsJSON(102, p2...)},
	}}
	runs, complete, err := fetchCheckRuns(context.Background(), api, repo, headSHA, 5)
	if err != nil || complete || len(runs) != 101 {
		t.Fatalf("runs %d complete %v err %v", len(runs), complete, err)
	}
	wr := workflowRunJSON(1, CIWorkflowFile, "pull_request", 1)
	api = &fakeAPI{pages: map[string]page{
		actionsPath(headSHA, 1): {body: `{"total_count":2,"workflow_runs":[` + mustJSON(wr) + `]}`, next: true},
		actionsPath(headSHA, 2): {body: `{"total_count":2,"workflow_runs":[` + mustJSON(wr) + `]}`},
	}}
	if wrs, complete, err := fetchWorkflowRuns(context.Background(), api, repo, headSHA, 5); err != nil || complete || len(wrs) != 1 {
		t.Fatalf("workflow runs %d complete %v err %v", len(wrs), complete, err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestFetchRefusesDotRepoSegments(t *testing.T) {
	for _, r := range []string{"../x", "./x", "x/..", "x/.", "../..", "a/b/c"} {
		if _, err := Fetch(context.Background(), approvedAPI(), r, prNum, "", 5); err == nil {
			t.Errorf("repo %q accepted", r)
		}
	}
	if !validRepo("my.org/re.po") || !validRepo("a/.github") {
		t.Fatal("a dotted name was refused")
	}
}

// Each record and the comparison name the pull request and its base; a
// pull request aimed at another branch than the default is not reviewed.
func TestRunRecordsTheBase(t *testing.T) {
	res, err := Run(context.Background(), approvedAPI(), options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []reviewshadow.Record{res.Local, res.GitHub} {
		if r.PR != prNum || r.Base != baseSHA || r.BaseRef != "main" {
			t.Fatalf("%s record names pr %d base %q ref %q", r.Source, r.PR, r.Base, r.BaseRef)
		}
	}
	if c := res.Comparison; c.PR != prNum || c.Base != baseSHA || c.BaseRef != "main" {
		t.Fatalf("comparison names pr %d base %q ref %q", c.PR, c.Base, c.BaseRef)
	}
	a, b := approving(), approving()
	api := approvedAPI()
	api.pages["/repos/"+repo] = page{body: `{"default_branch":"trunk"}`}
	api.pages[comparePath("trunk")] = page{body: `{"status":"identical"}`}
	res, err = Run(context.Background(), api, options(t, t.TempDir(), a, b))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.got)+len(b.got) != 0 || res.Local.Provenance != reviewshadow.Unreviewed || !hasFinding(res.Local, "default branch") {
		t.Fatalf("a pull request off the default branch was reviewed: %s/%s %+v", res.Local.Verdict, res.Local.Provenance, res.Local.Evidence)
	}
	bad := res.Local
	bad.Base = "main"
	if err := bad.Validate(); err == nil {
		t.Fatal("a record with a branch name as its base validated")
	}
}

// The files list must be whole and match changed_files, or nothing is
// reviewed.
func TestRunNeedsTheWholeFilesList(t *testing.T) {
	for name, mut := range map[string]func(*fakeAPI){
		"short": func(a *fakeAPI) { a.pages[filesPath(1)] = page{body: filesJSON("x.go")} },
		"repeats": func(a *fakeAPI) {
			a.pages[filesPath(1)] = page{body: filesJSON("x.go"), next: true}
			a.pages[filesPath(2)] = page{body: filesJSON("x.go")}
		},
		"cut": func(a *fakeAPI) {
			for n := 1; n <= 5; n++ {
				a.pages[filesPath(n)] = page{body: filesJSON(fmt.Sprintf("f%d", n)), next: true}
			}
		},
	} {
		a, b := approving(), approving()
		api := approvedAPI()
		mut(api)
		res, err := Run(context.Background(), api, options(t, t.TempDir(), a, b))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(a.got)+len(b.got) != 0 || res.Local.Provenance != reviewshadow.Unreviewed {
			t.Errorf("%s: reviewed with a partial files list: %s/%s", name, res.Local.Verdict, res.Local.Provenance)
		}
	}
}

func TestFetchJobs(t *testing.T) {
	two := `{"total_count":2,"jobs":[` + mustJSON(jobJSON(1, 1, "build", "completed", "success")) + `]}`
	for name, pages := range map[string]map[string]page{
		"short":   {jobsPath(ciRunID, 1): {body: two}},
		"repeats": {jobsPath(ciRunID, 1): {body: two, next: true}, jobsPath(ciRunID, 2): {body: two}},
	} {
		jobs, complete, err := fetchJobs(context.Background(), &fakeAPI{pages: pages}, repo, ciRunID, 5)
		if err != nil || complete {
			t.Errorf("%s: %v complete=%v err=%v", name, jobs, complete, err)
		}
	}
	other := map[string]any{"id": 1, "run_id": 5, "run_attempt": 1, "name": "build", "status": "completed", "conclusion": "success"}
	if _, _, err := fetchJobs(context.Background(), &fakeAPI{pages: map[string]page{jobsPath(ciRunID, 1): {body: jobsJSON(other)}}}, repo, ciRunID, 5); err == nil {
		t.Error("a job of another run was accepted")
	}
	// Run reads the CI run's jobs and judges the required check by them.
	api := approvedAPI()
	api.pages[jobsPath(ciRunID, 1)] = page{body: jobsJSON(jobJSON(11, 1, "build", "completed", "skipped"))}
	res, err := Run(context.Background(), api, options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict == reviewshadow.Approve {
		t.Fatal("a required job that was skipped approved")
	}
}

// A base commit off the default branch means the rules read at it were never
// merged there, so nothing is reviewed; a compare status the runner does not
// know is an error.
func TestRunNeedsTheBaseOnTheDefaultBranch(t *testing.T) {
	for status, wantErr := range map[string]bool{"diverged": false, "ahead": false, "weird": true} {
		a, b := approving(), approving()
		api := approvedAPI()
		api.pages[comparePath("main")] = page{body: fmt.Sprintf(`{"status":%q}`, status)}
		res, err := Run(context.Background(), api, options(t, t.TempDir(), a, b))
		if wantErr {
			if err == nil {
				t.Fatalf("%s: a compare status the runner does not know passed", status)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", status, err)
		}
		if len(a.got)+len(b.got) != 0 || res.Local.Provenance != reviewshadow.Unreviewed || !hasFinding(res.Local, "not on the default branch") {
			t.Fatalf("%s: a base off the default branch was reviewed: %s/%s %+v", status, res.Local.Verdict, res.Local.Provenance, res.Local.Evidence)
		}
	}
}

// A required job whose condition plainly skips pull requests is refused when
// ci.yml is read, and so is a workflow that never runs on pull requests.
func TestParseCIChecksRefusesJobsThatNeverRunOnPullRequests(t *testing.T) {
	job := func(on, cond string) []byte {
		return []byte("on: " + on + "\njobs:\n  a:\n    runs-on: x\n    if: " + cond + "\n")
	}
	for name, src := range map[string][]byte{
		"push only":             job("push", "true"),
		"event is push":         job("[push, pull_request]", "github.event_name == 'push'"),
		"event is push, braces": job("[push, pull_request]", "${{ github.event_name == \"push\" }}"),
		"not a pull request":    job("[push, pull_request]", "github.event_name != 'pull_request'"),
		"false":                 job("pull_request", "false"),
		"false string":          job("pull_request", "'false'"),
		"event map without pr":  []byte("on:\n  push:\n    branches: [main]\njobs:\n  a:\n    runs-on: x\n"),
	} {
		if got, err := ParseCIChecks(src, "ci.yml"); err == nil {
			t.Errorf("%s: parsed as %v", name, got)
		}
	}
	for name, src := range map[string][]byte{
		"event is pull request": job("[push, pull_request]", "github.event_name == 'pull_request'"),
		"push or pull request":  job("[push, pull_request]", "github.event_name == 'push' || github.event_name == 'pull_request'"),
		"other condition":       job("pull_request", "github.actor != 'bot'"),
		"event map":             []byte("on:\n  pull_request:\n    branches: [main]\njobs:\n  a:\n    runs-on: x\n"),
	} {
		if _, err := ParseCIChecks(src, "ci.yml"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Jobs are judged one per check name, so ci.yml may not give two jobs the
// same name, whether by id or by name, in any case, or name a job under a
// reusable job's prefix: a failing twin would be hidden.
func TestParseCIChecksRefusesSharedJobNames(t *testing.T) {
	for name, jobs := range map[string]string{
		"two names":            "  a:\n    name: Build\n  b:\n    name: Build\n",
		"id against name":      "  build:\n    runs-on: x\n  b:\n    name: build\n",
		"name against id":      "  b:\n    name: lint\n  lint:\n    runs-on: x\n",
		"case only":            "  build:\n    runs-on: x\n  b:\n    name: Build\n",
		"under a reusable job": "  e2e:\n    uses: o/r/.github/workflows/x.yml@main\n  b:\n    name: e2e / test\n",
		// The bare "<name> / " prefix is itself a name a reusable job's
		// check runs match, so it hides them just as "e2e / test" does.
		"the reusable prefix itself": "  e2e:\n    uses: o/r/.github/workflows/x.yml@main\n  b:\n    name: \"e2e / \"\n",
		"two reusable, one name":     "  e2e:\n    uses: o/r/.github/workflows/x.yml@main\n  b:\n    name: e2e\n    uses: o/r/.github/workflows/y.yml@main\n",
	} {
		if got, err := ParseCIChecks([]byte("on: pull_request\njobs:\n"+jobs), "ci.yml"); err == nil {
			t.Errorf("%s: parsed as %v", name, got)
		}
	}
	got, err := ParseCIChecks([]byte("on: pull_request\njobs:\n  e2e:\n    uses: o/r/.github/workflows/x.yml@main\n  e2e-fast:\n    runs-on: x\n  b:\n    name: e2e/test\n"), "ci.yml")
	if err != nil || fmt.Sprint(got) != "[e2e / * e2e-fast e2e/test]" {
		t.Fatalf("distinct names: %v %v", got, err)
	}
}
