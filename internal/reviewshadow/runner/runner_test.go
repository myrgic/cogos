package runner

import (
	"context"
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

// approvedAPI is a pull request the live gate approved, with CI green on
// head and base.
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
		Root: root, Repo: repo, Number: prNum, Workflow: workflow(t),
		Reviewers: map[string]Reviewer{"blind_a": a, "blind_b": b},
		GateModel: gateM, MaxAge: time.Hour, MaxDiffBytes: DefaultMaxDiffBytes, MaxPages: 5,
		Now:            func() time.Time { return clock },
		Nonce:          func() (string, error) { return testNonce, nil },
		RequiredChecks: []string{"build"},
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
	res, err = Run(context.Background(), api, options(t, t.TempDir(), approving(), approving()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Local.Verdict != reviewshadow.RequestChanges {
		t.Fatalf("a red CI check approved: %s", res.Local.Verdict)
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
	cases := map[string]func(*Options){
		"missing reviewer": func(o *Options) { delete(o.Reviewers, "blind_b") },
		"wrong class":      func(o *Options) { o.Reviewers["blind_a"] = &fakeReviewer{class: "opus"} },
		"stray reviewer":   func(o *Options) { o.Reviewers["gates"] = approving() },
		"no root":          func(o *Options) { o.Root = " " },
		"no max age":       func(o *Options) { o.MaxAge = 0 },
		"no workflow":      func(o *Options) { o.Workflow = reviewshadow.WorkflowDecl{} },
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
	run := func(id int64, name, status, conclusion string) CheckRun {
		return runIn(id, 1, ciApp, name, status, conclusion)
	}
	sev := func(fs []reviewshadow.Finding) string {
		var s []string
		for _, f := range fs {
			s = append(s, f.Severity)
		}
		return strings.Join(s, ",")
	}
	build := []string{"build"}
	cases := map[string]struct {
		pr       PR
		baseline bool
		required []string
		want     string
	}{
		"green":         {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success"), run(2, "x", "completed", "skipped")}}, true, build, ""},
		"only the gate": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, reviewshadow.CogReviewCheck, "completed", "success"), run(2, "review-agent", "completed", "success")}}, true, build, "blocking"},
		"only the live gate's three checks": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{
			runIn(1, 1, reviewshadow.CogReviewApp, reviewshadow.CogReviewCheck, "completed", "success"),
			run(2, "review-agent", "completed", "success"), run(3, "mechanical", "completed", "success")}}, true, build, "blocking"},
		"the live gate's failures are not CI": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success"),
			runIn(2, 1, reviewshadow.CogReviewApp, reviewshadow.CogReviewCheck, "completed", "failure"),
			run(3, "review-agent", "completed", "failure"), run(4, "mechanical", "completed", "failure")}}, true, build, ""},
		"a required check is missing": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")}}, true, []string{"build", "test"}, "blocking"},
		"no required list":            {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")}}, true, nil, "blocking"},
		"another app's build":         {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{runIn(1, 1, "some-app", "build", "completed", "success")}}, true, build, "blocking"},
		"same name, other suite fails": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{
			runIn(1, 1, ciApp, "build", "completed", "failure"), runIn(2, 2, ciApp, "build", "completed", "success")}}, false, build, "major"},
		"another app fails with the same name": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{
			run(2, "build", "completed", "success"), runIn(3, 9, "some-app", "build", "completed", "failure")}}, false, build, "major"},
		"incomplete":           {PR{HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success")}}, true, build, "blocking"},
		"pending":              {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "in_progress", "")}}, true, build, "major"},
		"rerun fixed it":       {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(2, "build", "completed", "success"), run(1, "build", "completed", "failure")}}, true, build, ""},
		"rerun broke it":       {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "success"), run(2, "build", "completed", "failure")}}, true, build, "major"},
		"new failure":          {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}, BaseCheckRunsComplete: true, BaseCheckRuns: []CheckRun{run(1, "build", "completed", "success")}}, true, build, "major"},
		"baseline failure":     {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}, BaseCheckRunsComplete: true, BaseCheckRuns: []CheckRun{run(1, "build", "completed", "timed_out")}}, true, build, "minor"},
		"baseline off":         {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}, BaseCheckRunsComplete: true, BaseCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}}, false, build, "major"},
		"base list unreadable": {PR{HeadCheckRunsComplete: true, HeadCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}, BaseCheckRuns: []CheckRun{run(1, "build", "completed", "failure")}}, true, build, "major"},
	}
	for name, c := range cases {
		if got := sev(gates(c.pr, c.baseline, c.required)); got != c.want {
			t.Errorf("%s: severities %q, want %q", name, got, c.want)
		}
	}
}

func TestCIChecksReadsTheRepoWorkflow(t *testing.T) {
	got, err := CIChecks(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, n := range got {
		have[n] = true
	}
	for _, n := range []string{"build", "test", "lint"} {
		if !have[n] {
			t.Errorf("ci.yml checks %v lack %q", got, n)
		}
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
	p := filepath.Join(dir, "named.yml")
	os.WriteFile(p, []byte("jobs:\n  a:\n    name: Alpha\n  b:\n    runs-on: x\n"), 0o600)
	if got, err := CIChecks(p); err != nil || strings.Join(got, ",") != "Alpha,b" {
		t.Fatalf("named jobs: %v %v", got, err)
	}
}

func TestMechanical(t *testing.T) {
	goOnly := "diff --git a/x.go b/x.go\n+++ b/x.go\n"
	for name, c := range map[string]struct {
		title, diff, want string
	}{
		"clean":       {goalTitle, theDiff, ""},
		"bad title":   {"Add stuff", theDiff, "major"},
		"empty diff":  {goalTitle, "", "major"},
		"no tests":    {goalTitle, goOnly, "minor"},
		"docs only":   {"docs: words", "diff --git a/README.md b/README.md\n", ""},
		"scope, bang": {"feat(review/x)!: y", theDiff, ""},
	} {
		var sevs []string
		for _, f := range mechanical(PR{Title: c.title, Diff: c.diff}) {
			sevs = append(sevs, f.Severity)
		}
		if got := strings.Join(sevs, ","); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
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
	// Options.check refuses the same, for a declaration built some other way.
	root := t.TempDir()
	for name, mutate := range map[string]func(*reviewshadow.WorkflowDecl){
		"one blind twice": func(w *reviewshadow.WorkflowDecl) { setNeeds(w, []string{"blind_a", "blind_a"}) },
		"no gates":        func(w *reviewshadow.WorkflowDecl) { setNeeds(w, []string{"mechanical", "blind_a", "blind_b"}) },
		"duplicate": func(w *reviewshadow.WorkflowDecl) {
			setNeeds(w, []string{"mechanical", "gates", "blind_a", "blind_b", "blind_a"})
		},
	} {
		o := options(t, root, approving(), approving())
		w := workflow(t)
		w.Steps = append(w.Steps[:0:0], w.Steps...)
		mutate(&w)
		o.Workflow = w
		if _, err := Run(context.Background(), approvedAPI(), o); err == nil {
			t.Errorf("%s: ran", name)
		}
	}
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

func TestOptionsNeedRequiredChecks(t *testing.T) {
	o := options(t, t.TempDir(), approving(), approving())
	o.RequiredChecks = nil
	if _, err := Run(context.Background(), approvedAPI(), o); err == nil {
		t.Fatal("ran with no required CI checks")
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
