package reviewshadow

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	headA = "0123456789abcdef0123456789abcdef01234567"
	headB = "89abcdef0123456789abcdef0123456789abcdef"
	model = "claude-sonnet-5-5"
)

var now = time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)

func localRecord() Record {
	return Record{
		Schema: Schema, Status: Status, Workflow: Workflow,
		Source: SourceLocal, Runner: "kernel", Head: headA,
		Verdict: Approve, Evidence: []Finding{},
		Model: model, Harness: "cogos-kernel", At: now.Add(-time.Minute),
		Scope: "pr", Provenance: FromReviewer,
		Reviewers: []string{model, model}, AuthorFamily: "claude", ReviewerFamily: "claude",
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func TestRecordIsMarkedPrototype(t *testing.T) {
	r := localRecord()
	if r.Validate() != nil {
		t.Fatalf("valid record refused: %v", r.Validate())
	}
	for name, mut := range map[string]func(*Record){
		"schema":   func(r *Record) { r.Schema = "cog.review.verdict/v2" },
		"status":   func(r *Record) { r.Status = "live" },
		"workflow": func(r *Record) { r.Workflow = "other" },
	} {
		x := localRecord()
		mut(&x)
		if x.Validate() == nil {
			t.Errorf("%s: a non-prototype record validated", name)
		}
	}
}

func TestValidateRefusesMalformed(t *testing.T) {
	cases := map[string]func(*Record){
		"short head":       func(r *Record) { r.Head = "abc123" },
		"upper head":       func(r *Record) { r.Head = strings.ToUpper(headA) },
		"verdict word":     func(r *Record) { r.Verdict = "approve" },
		"provenance":       func(r *Record) { r.Provenance = "trust-me" },
		"source":           func(r *Record) { r.Source = "slack" },
		"no harness":       func(r *Record) { r.Harness = "" },
		"blank harness":    func(r *Record) { r.Harness = " \t" },
		"no runner":        func(r *Record) { r.Runner = "" },
		"blank runner":     func(r *Record) { r.Runner = "  " },
		"no scope":         func(r *Record) { r.Scope = "" },
		"blank scope":      func(r *Record) { r.Scope = " \t\n" },
		"no time":          func(r *Record) { r.At = time.Time{} },
		"unnamed reviewer": func(r *Record) { r.Model = " " },
		"nil evidence":     func(r *Record) { r.Evidence = nil },
		"unrated local":    func(r *Record) { r.Evidence = []Finding{{Issue: "x"}} },
	}
	for name, mut := range cases {
		r := localRecord()
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: validated", name)
		}
	}
}

func TestNormalizeSeverity(t *testing.T) {
	for in, want := range map[string]string{
		"critical": "blocking", "Blocker": "blocking", "blocking": "blocking",
		"high": "major", "MAJOR": "major", "medium": "minor", " minor ": "minor",
		"low": "nit", "suggestion": "nit", "nit": "nit", "info": "nit",
		"": Unrated, "unrated": Unrated, "spicy": "blocking",
	} {
		if got := NormalizeSeverity(in); got != want {
			t.Errorf("NormalizeSeverity(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeTurnsEscalatedApproveIntoComment(t *testing.T) {
	r := localRecord()
	r.Escalate = true
	if got := r.Normalize().Verdict; got != Comment {
		t.Fatalf("escalated APPROVE normalized to %s, want COMMENT", got)
	}
	if Passes(r, headA, time.Hour, now) {
		t.Fatal("an escalated APPROVE passed")
	}
}

func TestNormalizeTurnsApproveWithMajorFindingIntoRequestChanges(t *testing.T) {
	for _, sev := range []string{"major", "high", "critical", "blocker", "unheard-of"} {
		r := localRecord()
		r.Evidence = []Finding{{Issue: "x", Severity: sev}}
		if got := r.Normalize().Verdict; got != RequestChanges {
			t.Errorf("%s: APPROVE normalized to %s", sev, got)
		}
		if Passes(r, headA, time.Hour, now) {
			t.Errorf("%s: passed", sev)
		}
	}
	r := localRecord()
	r.Evidence = []Finding{{Issue: "x", Severity: "nit"}}
	if !Passes(r, headA, time.Hour, now) {
		t.Fatal("an APPROVE with only a nit did not pass")
	}
}

func TestPassesExactHeadOnly(t *testing.T) {
	r := localRecord()
	if !Passes(r, headA, time.Hour, now) {
		t.Fatal("valid approve on its head did not pass")
	}
	if !Passes(r, " "+strings.ToUpper(headA)+"\n", time.Hour, now) {
		t.Fatal("head comparison is not case and space insensitive on the asked head")
	}
	for _, h := range []string{headB, headA[:7], "", "not a sha"} {
		if Passes(r, h, time.Hour, now) {
			t.Errorf("passed for head %q", h)
		}
	}
}

func TestPassesFailsClosed(t *testing.T) {
	cases := map[string]func(*Record){
		"request changes": func(r *Record) { r.Verdict = RequestChanges },
		"comment":         func(r *Record) { r.Verdict = Comment },
		"blocking":        func(r *Record) { r.Verdict = Blocking },
		"materialized":    func(r *Record) { r.Provenance = Materialized },
		"unreviewed":      func(r *Record) { r.Provenance = Unreviewed },
		"wrong schema":    func(r *Record) { r.Schema = "x" },
		"wrong source":    func(r *Record) { r.Source = "x" },
		"stale":           func(r *Record) { r.At = now.Add(-2 * time.Hour) },
		"future":          func(r *Record) { r.At = now.Add(time.Hour) },
	}
	for name, mut := range cases {
		r := localRecord()
		mut(&r)
		if Passes(r, headA, time.Hour, now) {
			t.Errorf("%s: passed", name)
		}
	}
	for _, age := range []time.Duration{0, -time.Second} {
		if Passes(localRecord(), headA, age, now) {
			t.Errorf("max age %v: passed", age)
		}
	}
	if Passes(Record{}, headA, time.Hour, now) {
		t.Error("zero record passed")
	}
}

func TestMechanicalProvenanceDoesNotPass(t *testing.T) {
	r := localRecord()
	r.Provenance = FromMechanical
	r.Model, r.Reviewers = "", nil
	if r.Validate() != nil {
		t.Fatalf("mechanical record refused: %v", r.Validate())
	}
	if Passes(r, headA, time.Hour, now) {
		t.Fatal("a mechanical-only approve with no reviewer passed")
	}
	r.Model = model
	if Passes(r, headA, time.Hour, now) {
		t.Fatal("a mechanical approve passed because it named a model")
	}
}

func TestFromLocalRoundTrip(t *testing.T) {
	r := localRecord()
	r.Evidence = []Finding{{File: "a.go", Line: "3", Issue: "typo", Severity: "low"}}
	got, err := FromLocal(mustJSON(t, r))
	if err != nil {
		t.Fatal(err)
	}
	if got.Evidence[0].Severity != "nit" || got.Verdict != Approve {
		t.Fatalf("round trip changed the record: %+v", got)
	}
}

func TestFromLocalRefuses(t *testing.T) {
	base := localRecord()
	cases := map[string][]byte{
		"not json":      []byte("{"),
		"unknown key":   []byte(strings.Replace(string(mustJSON(t, base)), `"schema"`, `"approved_by_operator":true,"schema"`, 1)),
		"trailing":      append(mustJSON(t, base), []byte(` {}`)...),
		"github label":  mustJSON(t, func() Record { r := base; r.Source = SourceGitHub; return r }()),
		"materialized":  mustJSON(t, func() Record { r := base; r.Provenance = Materialized; return r }()),
		"no evidence":   []byte(strings.Replace(string(mustJSON(t, base)), `"evidence":[],`, ``, 1)),
		"unrated":       mustJSON(t, func() Record { r := base; r.Evidence = []Finding{{Issue: "x"}}; return r }()),
		"bad head":      mustJSON(t, func() Record { r := base; r.Head = "deadbeef"; return r }()),
		"upper head":    mustJSON(t, func() Record { r := base; r.Head = strings.ToUpper(headA); return r }()),
		"no escalate":   []byte(strings.Replace(string(mustJSON(t, base)), `"escalate":false,`, ``, 1)),
		"null escalate": []byte(strings.Replace(string(mustJSON(t, base)), `"escalate":false`, `"escalate":null`, 1)),
		"trailing }":    append(mustJSON(t, base), '}'),
		"trailing ]]":   append(mustJSON(t, base), []byte("]]")...),
		"duplicate key": []byte(strings.Replace(string(mustJSON(t, base)), `"verdict":"APPROVE"`,
			`"verdict":"REQUEST_CHANGES","verdict":"APPROVE"`, 1)),
		"duplicate nested key": []byte(strings.Replace(string(mustJSON(t, base)), `"evidence":[]`,
			`"evidence":[{"issue":"x","severity":"major","severity":"nit"}]`, 1)),
		"case-mismatched key": []byte(strings.Replace(string(mustJSON(t, base)), `"verdict"`, `"Verdict"`, 1)),
		"case-mismatched nested key": []byte(strings.Replace(string(mustJSON(t, base)), `"evidence":[]`,
			`"evidence":[{"Issue":"x","severity":"nit"}]`, 1)),
		"object in a string list": []byte(strings.Replace(string(mustJSON(t, base)), `"reviewers":[`,
			`"reviewers":[{"a":1},`, 1)),
	}
	for name, raw := range cases {
		if _, err := FromLocal(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func check(conclusion, head string, at time.Time) CheckRun {
	c := CheckRun{Name: CogReviewCheck, HeadSHA: head, Status: "completed", Conclusion: conclusion, CompletedAt: at}
	c.App.Slug = CogReviewApp
	return c
}

// marker is a review body as pr-review.yml's publish step writes it.
func marker(verdict, head string) string {
	return "### cog-review\n\nsummary\n\n<!-- cog-review:v1 {\"verdict\":\"" + verdict + "\",\"head_sha\":\"" + head + "\",\"findings\":[],\"unverified_notes\":[]} -->"
}

// complete marks both lists as fully paginated, as a correct caller would.
func complete(in GitHubInput) GitHubInput {
	in.CheckRunsComplete, in.ReviewsComplete = true, true
	return in
}

func review(state, head, login string, at time.Time, body string) Review {
	r := Review{State: state, CommitID: head, Body: body, SubmittedAt: at}
	r.User.Login = login
	return r
}

const markerBody = "### cog-review\n\nlooks fine\n\n<!-- cog-review:v1 {\"verdict\":\"approve\",\"head_sha\":\"" + headA + "\",\"findings\":[{\"file\":\"a.go\",\"line\":\"12\",\"issue\":\"nit\",\"scenario\":\"s\"}],\"unverified_notes\":[]} -->"

func TestFromGitHubApprove(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	r := FromGitHub(complete(GitHubInput{
		Head:      headA,
		CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews:   []Review{review("APPROVED", headA, CogReviewAuthor, at, markerBody)},
		Model:     model, AuthorFamily: "claude",
	}))
	if r.Verdict != Approve || r.Provenance != FromReviewer || r.Model != model {
		t.Fatalf("got %+v", r)
	}
	if len(r.Evidence) != 1 || r.Evidence[0].Line != "12" || r.Evidence[0].Severity != Unrated {
		t.Fatalf("evidence %+v", r.Evidence)
	}
	if r.ReviewerFamily != "claude" || r.AuthorFamily != "claude" {
		t.Fatalf("families %q %q", r.AuthorFamily, r.ReviewerFamily)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if !Passes(r, headA, time.Hour, now) {
		t.Fatal("a clean GitHub approve did not pass")
	}
}

func TestFromGitHubFailsClosed(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	ok := check("success", headA, at)
	appr := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))
	cases := map[string]GitHubInput{
		"no check":             {Head: headA, Reviews: []Review{appr}, Model: model},
		"check on other head":  {Head: headA, CheckRuns: []CheckRun{check("success", headB, at)}, Reviews: []Review{appr}, Model: model},
		"check not completed":  {Head: headA, CheckRuns: []CheckRun{{Name: CogReviewCheck, HeadSHA: headA, Status: "in_progress", Conclusion: "success"}}, Reviews: []Review{appr}, Model: model},
		"other check name":     {Head: headA, CheckRuns: []CheckRun{{Name: "mechanical", HeadSHA: headA, Status: "completed", Conclusion: "success", CompletedAt: at}}, Reviews: []Review{appr}, Model: model},
		"success no review":    {Head: headA, CheckRuns: []CheckRun{ok}, Model: model},
		"review by a person":   {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("APPROVED", headA, "someone", at, marker("approve", headA))}, Model: model},
		"review on other head": {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("APPROVED", headB, CogReviewAuthor, at, marker("approve", headA))}, Model: model},
		"failure with approve": {Head: headA, CheckRuns: []CheckRun{check("failure", headA, at)}, Reviews: []Review{appr}, Model: model},
		"success with changes": {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))}, Model: model},
		"unnamed model":        {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{appr}},
		"neutral check":        {Head: headA, CheckRuns: []CheckRun{check("neutral", headA, at)}, Reviews: []Review{appr}, Model: model},
		"dismissed review":     {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("DISMISSED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model},
	}
	if r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{appr}, Model: model})); r.Verdict != Approve {
		t.Fatalf("control: a clean pair did not approve: %+v", r)
	}
	for name, in := range cases {
		r := FromGitHub(complete(in))
		if r.Verdict == Approve || Passes(r, headA, time.Hour, now) {
			t.Errorf("%s: read as a pass: %+v", name, r)
		}
		if err := r.Validate(); err != nil {
			t.Errorf("%s: reader produced an invalid record: %v", name, err)
		}
	}
}

func TestFromGitHubTakesLatestOnHead(t *testing.T) {
	early, late := now.Add(-30*time.Minute), now.Add(-5*time.Minute)
	r := FromGitHub(complete(GitHubInput{
		Head:      headA,
		CheckRuns: []CheckRun{check("success", headA, early), check("failure", headA, late)},
		Reviews: []Review{
			review("APPROVED", headA, CogReviewAuthor, early, marker("approve", headA)),
			review("CHANGES_REQUESTED", headA, CogReviewAuthor, late, marker("request_changes", headA)),
		},
		Model: model,
	}))
	if r.Verdict != RequestChanges || r.Provenance != FromReviewer {
		t.Fatalf("latest verdict not used: %+v", r)
	}
}

func TestFromGitHubInfraErrorIsUnreviewed(t *testing.T) {
	r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("failure", headA, now)}, Model: model}))
	if r.Verdict != Comment || r.Provenance != Unreviewed {
		t.Fatalf("got %+v", r)
	}
}

// The latest check and the latest review are each picked on their own; they
// count only when they come from the same publish step.
func TestFromGitHubRequiresOneGateRun(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	pass := func(rv Review, ck CheckRun) GitHubInput {
		return complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{ck}, Reviews: []Review{rv}, Model: model})
	}
	appr := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))
	if r := FromGitHub(pass(appr, check("success", headA, at.Add(3*time.Second)))); r.Verdict != Approve {
		t.Fatalf("control: review then check seconds later did not approve: %+v", r)
	}
	cases := map[string]GitHubInput{
		// run 1 approved; run 2's review was lost (fallback comment) but its
		// check succeeded on a different verdict path.
		"different runs": complete(GitHubInput{Head: headA,
			CheckRuns: []CheckRun{check("failure", headA, at.Add(-time.Hour)), check("success", headA, at)},
			Reviews:   []Review{review("APPROVED", headA, CogReviewAuthor, at.Add(-time.Hour-time.Second), marker("approve", headA))},
			Model:     model}),
		"review after check":     pass(review("APPROVED", headA, CogReviewAuthor, at.Add(time.Second), marker("approve", headA)), check("success", headA, at)),
		"outside window":         pass(review("APPROVED", headA, CogReviewAuthor, at.Add(-PairWindow-time.Second), marker("approve", headA)), check("success", headA, at)),
		"marker verdict differs": pass(review("APPROVED", headA, CogReviewAuthor, at, marker("request_changes", headA)), check("success", headA, at)),
		"marker head differs":    pass(review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headB)), check("success", headA, at)),
		"no marker":              pass(review("APPROVED", headA, CogReviewAuthor, at, "looks good"), check("success", headA, at)),
		"zero review time":       pass(review("APPROVED", headA, CogReviewAuthor, time.Time{}, marker("approve", headA)), check("success", headA, at)),
	}
	for name, in := range cases {
		r := FromGitHub(in)
		if r.Verdict != Comment || r.Provenance != Unreviewed || Passes(r, headA, time.Hour, now) {
			t.Errorf("%s: got %s/%s", name, r.Verdict, r.Provenance)
		}
	}
}

func TestFromGitHubIgnoresChecksFromOtherApps(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	for _, slug := range []string{"", "some-other-app"} {
		c := check("success", headA, at)
		c.App.Slug = slug
		r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{c},
			Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model}))
		if r.Verdict == Approve || r.Provenance != Unreviewed {
			t.Errorf("app %q: got %s/%s", slug, r.Verdict, r.Provenance)
		}
	}
	// A newer success from another app must not shadow the gate's own failure.
	other := check("success", headA, at.Add(time.Minute))
	other.App.Slug = "some-other-app"
	r := FromGitHub(complete(GitHubInput{Head: headA,
		CheckRuns: []CheckRun{check("failure", headA, at), other},
		Reviews:   []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))}, Model: model}))
	if r.Verdict != RequestChanges {
		t.Fatalf("other app's check displaced the gate's: %+v", r)
	}
}

func TestFromGitHubIncompleteListsFailClosed(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	in := complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model})
	if FromGitHub(in).Verdict != Approve {
		t.Fatal("control: complete lists did not approve")
	}
	for name, mut := range map[string]func(*GitHubInput){
		"check runs": func(in *GitHubInput) { in.CheckRunsComplete = false },
		"reviews":    func(in *GitHubInput) { in.ReviewsComplete = false },
	} {
		x := in
		mut(&x)
		r := FromGitHub(x)
		if r.Verdict != Comment || r.Provenance != Unreviewed {
			t.Errorf("%s not complete: got %s/%s", name, r.Verdict, r.Provenance)
		}
		if err := r.Validate(); err != nil {
			t.Errorf("%s: invalid record: %v", name, err)
		}
	}
}

func TestFromGitHubFreshnessUsesOlderTime(t *testing.T) {
	reviewed, checked := now.Add(-61*time.Minute), now.Add(-59*time.Minute)
	r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, checked)},
		Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, reviewed, marker("approve", headA))}, Model: model}))
	if r.Verdict != Approve || !r.At.Equal(reviewed) {
		t.Fatalf("at %v, want the review's %v (%s)", r.At, reviewed, r.Verdict)
	}
	if Passes(r, headA, time.Hour, now) {
		t.Fatal("a review older than max age passed on its check's newer time")
	}
}

// The live gate run for one head set the review's submitted_at and the
// check's completed_at to the same second; that pair must approve.
func TestFromGitHubEqualReviewAndCheckTimes(t *testing.T) {
	at := time.Date(2026, 12, 22, 4, 30, 47, 0, time.UTC)
	r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model}))
	if r.Verdict != Approve || r.Provenance != FromReviewer || !r.At.Equal(at) {
		t.Fatalf("got %s/%s at %v", r.Verdict, r.Provenance, r.At)
	}
}

// Run 0 approved; a re-run approved again two minutes later and that newer
// approval was dismissed. The older approval must not pair with the newer
// check.
func TestFromGitHubDismissedNewestReviewDenies(t *testing.T) {
	t0 := now.Add(-20 * time.Minute)
	t1 := t0.Add(2 * time.Minute)
	in := complete(GitHubInput{Head: headA,
		CheckRuns: []CheckRun{check("success", headA, t0.Add(time.Second)), check("success", headA, t1.Add(time.Second))},
		Reviews: []Review{
			review("APPROVED", headA, CogReviewAuthor, t0, marker("approve", headA)),
			review("DISMISSED", headA, CogReviewAuthor, t1, marker("approve", headA)),
		}, Model: model})
	r := FromGitHub(in)
	if r.Verdict != Comment || r.Provenance != Unreviewed || Passes(r, headA, time.Hour, now) {
		t.Fatalf("a dismissed newest approval let an older one pass: %s/%s", r.Verdict, r.Provenance)
	}
	in.Reviews[1].State = "APPROVED"
	if FromGitHub(in).Verdict != Approve {
		t.Fatal("control: the re-run's approval did not approve")
	}
}

// GitHub lists check runs newest first, so input order cannot settle a tie:
// a tie that disagrees denies in either order, and one that agrees stands.
func TestFromGitHubTiesFailClosed(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	appr := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))
	chg := review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))
	in := func(checks []CheckRun, reviews []Review) GitHubInput {
		return complete(GitHubInput{Head: headA, CheckRuns: checks, Reviews: reviews, Model: model})
	}
	fail, pass := check("failure", headA, at), check("success", headA, at)
	cases := map[string]GitHubInput{
		"checks failure,success / approve":  in([]CheckRun{fail, pass}, []Review{appr}),
		"checks success,failure / approve":  in([]CheckRun{pass, fail}, []Review{appr}),
		"checks failure,success / changes":  in([]CheckRun{fail, pass}, []Review{chg}),
		"checks success,failure / changes":  in([]CheckRun{pass, fail}, []Review{chg}),
		"reviews approve,changes / success": in([]CheckRun{pass}, []Review{appr, chg}),
		"reviews changes,approve / success": in([]CheckRun{pass}, []Review{chg, appr}),
		"reviews approve,changes / failure": in([]CheckRun{fail}, []Review{appr, chg}),
		"reviews changes,approve / failure": in([]CheckRun{fail}, []Review{chg, appr}),
		"reviews same state, marker differs": in([]CheckRun{pass}, []Review{appr,
			review("APPROVED", headA, CogReviewAuthor, at, marker("request_changes", headA))}),
	}
	for name, x := range cases {
		r := FromGitHub(x)
		if r.Verdict != Comment || r.Provenance != Unreviewed {
			t.Errorf("%s: got %s/%s", name, r.Verdict, r.Provenance)
		}
	}
	r := FromGitHub(in([]CheckRun{pass, pass}, []Review{appr, appr}))
	if r.Verdict != Approve || r.Provenance != FromReviewer {
		t.Fatalf("agreeing tie: got %s/%s", r.Verdict, r.Provenance)
	}
}

func TestMarkerFindingsMalformed(t *testing.T) {
	for _, body := range []string{"", "no marker", "<!-- cog-review:v1 {not json} -->", "<!-- cog-review:v1 {\"findings\":[]}"} {
		if got := markerFindings(body); got == nil || len(got) != 0 {
			t.Errorf("%q: got %+v", body, got)
		}
	}
	got := markerFindings(`<!-- cog-review:v1 {"findings":[{"file":"b.go","line":40,"issue":"i"}]} -->`)
	if len(got) != 1 || got[0].Line != "40" {
		t.Fatalf("numeric line: %+v", got)
	}
}

func TestCompare(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	gh := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)}, Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model}))
	local := localRecord()
	c := Compare(strings.ToUpper(headA), []Record{local, gh}, time.Hour, now)
	if !c.Agree || c.Head != headA || len(c.Results) != 2 || c.Status != Status {
		t.Fatalf("agreeing pair: %+v", c)
	}
	local.Verdict = RequestChanges
	if Compare(headA, []Record{local, gh}, time.Hour, now).Agree {
		t.Fatal("disagreeing pair agreed")
	}
	if Compare(headA, []Record{gh}, time.Hour, now).Agree {
		t.Fatal("a single record agreed with nothing")
	}
	other := localRecord()
	other.Head = headB
	if Compare(headA, []Record{other, gh}, time.Hour, now).Agree {
		t.Fatal("a record on another head counted as agreeing")
	}
	if c := Compare(headA, []Record{localRecord(), localRecord()}, time.Hour, now); c.Agree {
		t.Fatal("two records from the same source agreed")
	}
	// Both on headB, so both fail on headA: equal decisions, wrong commit.
	ghB := gh
	ghB.Head = headB
	if c := Compare(headA, []Record{other, ghB}, time.Hour, now); c.Agree {
		t.Fatal("records on another head agreed")
	}
	denial := localRecord()
	denial.Verdict = RequestChanges
	bogus := localRecord()
	bogus.Source = "slack"
	bogus.Verdict = RequestChanges
	if c := Compare(headA, []Record{denial, bogus}, time.Hour, now); c.Agree || c.Reason == "" {
		t.Fatalf("a bogus source counted: %+v", c)
	}
	unreviewed := FromGitHub(complete(GitHubInput{Head: headA, Model: model}))
	if unreviewed.Provenance != Unreviewed || unreviewed.Validate() != nil {
		t.Fatalf("fixture: %+v", unreviewed)
	}
	if c := Compare(headA, []Record{denial, unreviewed}, time.Hour, now); c.Agree || c.Reason == "" {
		t.Fatalf("an unreviewed record agreed with a denial: %+v", c)
	}
	ghDenial := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("failure", headA, at)},
		Reviews: []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))}, Model: model}))
	mech := localRecord()
	mech.Provenance, mech.Model, mech.Reviewers = FromMechanical, "", nil
	if c := Compare(headA, []Record{mech, ghDenial}, time.Hour, now); c.Agree || c.Reason == "" {
		t.Fatalf("a mechanical record counted as a source: %+v", c)
	}
	if c := Compare(headA, []Record{denial, ghDenial}, time.Hour, now); !c.Agree {
		t.Fatalf("control: two reviewed denials did not agree: %+v", c)
	}
}

func TestWriteShadow(t *testing.T) {
	root := t.TempDir()
	path, err := WriteShadow(root, localRecord())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, ".cog", "reviews-shadow", headA+".local.json")
	if path != want {
		t.Fatalf("wrote %s, want %s", path, want)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromLocal(raw); err != nil {
		t.Fatalf("written record does not read back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".cog", "reviews")); !os.IsNotExist(err) {
		t.Fatal("the live review store was touched")
	}
	bad := localRecord()
	bad.Status = "live"
	if _, err := WriteShadow(root, bad); err == nil {
		t.Fatal("wrote a non-prototype record")
	}
	nilEv := localRecord()
	nilEv.Evidence = nil
	if _, err := WriteShadow(root, nilEv); err == nil {
		t.Fatal("wrote a record with nil evidence (Normalize repaired it)")
	}
	entries, _ := os.ReadDir(filepath.Join(root, ".cog", "reviews-shadow"))
	if len(entries) != 1 {
		t.Fatalf("store holds %d entries, want 1 (no temp files left)", len(entries))
	}
}

func TestMissingDirs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b", "c")
	got := missingDirs(dir)
	want := []string{dir, filepath.Join(root, "a", "b"), filepath.Join(root, "a")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("missingDirs = %q, want %q", got, want)
	}
	if got := missingDirs(root); len(got) != 0 {
		t.Fatalf("existing dir: %q", got)
	}
	if _, err := WriteShadow(root, localRecord()); err != nil {
		t.Fatal(err)
	}
}

func TestWriteShadowRefusesSymlinks(t *testing.T) {
	for _, link := range []string{filepath.Join(".cog", "reviews-shadow"), ".cog"} {
		root, outside := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, link)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := WriteShadow(root, localRecord()); err == nil {
			t.Errorf("%s symlinked: wrote through the link", link)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Errorf("%s symlinked: %d entries written outside the store", link, len(entries))
		}
	}
}

func TestWriteShadowFailureRemovesTemp(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".cog", "reviews-shadow")
	// A non-empty directory where the record goes makes the rename fail.
	if err := os.MkdirAll(filepath.Join(dir, headA+".local.json", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteShadow(root, localRecord()); err == nil {
		t.Fatal("rename onto a directory succeeded")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp file %s left behind", e.Name())
		}
	}
}

func TestWorkflowDeclaration(t *testing.T) {
	w, err := LoadWorkflow(filepath.Join(repoRoot(t), ".cog", "workflows", "blind-review.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if w.Status != Status || w.Version != 1 || len(w.Steps) != 6 {
		t.Fatalf("decl %+v", w)
	}
	if w.RunsOn == nil || len(w.RunsOn.Prefer) != 2 || w.RunsOn.Prefer[0] != "kernel" {
		t.Fatalf("runs_on %+v", w.RunsOn)
	}
}

func TestWorkflowRefusesLiveDelivery(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), ".cog", "workflows", "blind-review.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	mutants := map[string]string{
		"live status":       strings.Replace(string(src), `status  = "prototype"`, `status  = "live"`, 1),
		"github delivery":   strings.Replace(string(src), `deliver "local" {`, `deliver "github" {`, 1),
		"live store":        strings.Replace(string(src), `path = ".cog/reviews-shadow"`, `path = ".cog/reviews"`, 1),
		"unknown attr":      strings.Replace(string(src), `version = 1`, "version = 1\n  required = true", 1),
		"bad needs":         strings.Replace(string(src), `needs = ["mechanical",`, `needs = ["later",`, 1),
		"duplicate needs":   strings.Replace(string(src), `needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["mechanical", "gates", "blind_a", "blind_b", "blind_a"]`, 1),
		"one blind twice":   strings.Replace(string(src), `needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["blind_a", "blind_a"]`, 1),
		"combine no gates":  strings.Replace(string(src), `needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["mechanical", "blind_a", "blind_b"]`, 1),
		"combine no mech":   strings.Replace(string(src), `needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["gates", "blind_a", "blind_b"]`, 1),
		"combine one blind": strings.Replace(string(src), `needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["mechanical", "gates", "blind_a"]`, 1),
		// The reviewer's probe: drop both checks and the combine's need of
		// them, and the workflow could approve with no CI at all.
		"no checks": strings.Replace(strings.Replace(strings.Replace(string(src),
			"  step \"mechanical\" {\n    uses = \"review/mechanical\"\n  }\n", "", 1),
			"  step \"gates\" {\n    uses     = \"review/gates\"\n    baseline = true\n  }\n", "", 1),
			`needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["blind_a", "blind_b"]`, 1),
		"no gates": strings.Replace(strings.Replace(string(src),
			"  step \"gates\" {\n    uses     = \"review/gates\"\n    baseline = true\n  }\n", "", 1),
			`needs = ["mechanical", "gates", "blind_a", "blind_b"]`, `needs = ["mechanical", "blind_a", "blind_b"]`, 1),
		"two gates": strings.Replace(string(src),
			"  step \"gates\" {\n    uses     = \"review/gates\"\n    baseline = true\n  }\n",
			"  step \"gates\" {\n    uses     = \"review/gates\"\n    baseline = true\n  }\n  step \"gates2\" {\n    uses     = \"review/gates\"\n  }\n", 1),
		"string version":     strings.Replace(string(src), `version = 1`, `version = "1"`, 1),
		"when without needs": strings.Replace(string(src), "    needs    = [\"combine\"]\n", "", 1),
		"when names other":   strings.Replace(string(src), `when     = "combine.flagged"`, `when     = "mechanical.flagged"`, 1),
		"when malformed":     strings.Replace(string(src), `when     = "combine.flagged"`, `when     = "combine"`, 1),
		"unknown reviewer":   strings.Replace(string(src), `reviewer = "opus"`, `reviewer = "gpt"`, 1),
		"empty reviewer tok": strings.Replace(string(src), `reviewer = "sonnet|local"`, `reviewer = "sonnet||local"`, 1),
		"second workflow":    string(src) + "\nworkflow \"other\" {\n}\n",
		"two labels":         strings.Replace(string(src), `workflow "blind-review" {`, `workflow "blind-review" "extra" {`, 1),
		"no label":           strings.Replace(string(src), `workflow "blind-review" {`, `workflow {`, 1),
		"unknown when field": strings.Replace(string(src), `when     = "combine.flagged"`, `when     = "combine.passed"`, 1),
		"unknown require":    strings.Replace(string(src), `require = ["git",`, `require = ["docker",`, 1),
		"unknown require rv": strings.Replace(string(src), `"reviewer:sonnet|local"`, `"reviewer:sonnet|gpt"`, 1),
		"unknown event":      strings.Replace(string(src), `"pr.opened"`, `"pr.merged"`, 1),
		"version 2":          strings.Replace(string(src), `version = 1`, `version = 2`, 1),
		"top-level attr":     "x = 1\n" + string(src),
		"top-level block":    string(src) + "\nnode \"x\" {\n}\n",
		"unknown uses":       strings.Replace(string(src), `uses = "review/mechanical"`, `uses = "github/post-review"`, 1),
		"blind no reviewer":  strings.Replace(string(src), "    uses     = \"review/ai\"\n    reviewer = \"sonnet|local\"\n", "    uses     = \"review/ai\"\n", 1),
		"blind opus":         strings.Replace(string(src), `reviewer = "sonnet|local"`, `reviewer = "sonnet|opus"`, 1),
		"reviewer on gates":  strings.Replace(string(src), "baseline = true", "baseline = true\n    reviewer = \"sonnet\"", 1),
		"one blind step": strings.Replace(strings.Replace(string(src),
			"  step \"blind_b\" {\n    uses     = \"review/ai\"\n    reviewer = \"sonnet|local\"\n  }\n", "", 1), `, "blind_b"`, ``, 1),
		"two outputs":      strings.Replace(string(src), `output "verdict" {`, "output \"extra\" {\n    schema = \"cog.review.verdict/v1\"\n  }\n  output \"verdict\" {", 1),
		"output schema":    strings.Replace(string(src), `schema = "cog.review.verdict/v1"`, `schema = "cog.review.verdict/v2"`, 1),
		"input type":       strings.Replace(string(src), `type = "commit"`, `type = "string"`, 1),
		"no runs_on":       regexp.MustCompile(`(?s)  runs_on \{.*?\n  \}\n`).ReplaceAllString(string(src), ""),
		"unknown prefer":   strings.Replace(string(src), `prefer  = ["kernel",`, `prefer  = ["laptop",`, 1),
		"empty on":         regexp.MustCompile(`on      = \[[^]]*\]`).ReplaceAllString(string(src), `on      = []`),
		"no reviewer step": regexp.MustCompile(`(?m)^\s*reviewer\s*=.*\n`).ReplaceAllString(string(src), ""),
	}
	dir := t.TempDir()
	for name, s := range mutants {
		if s == string(src) {
			t.Fatalf("%s: mutation did not apply", name)
		}
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".hcl")
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWorkflow(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestNothingImportsReviewShadow keeps the prototype out of every live path:
// the only package that may import it is its runner, the only package that
// may import the runner is the cog-review-shadow tool, and no GitHub
// workflow may name any of them.
func TestNothingImportsReviewShadow(t *testing.T) {
	root := repoRoot(t)
	const (
		self       = "github.com/myrgic/cogos/internal/reviewshadow"
		runnerPkg  = self + "/runner"
		runnerDir  = "internal/reviewshadow/runner"
		toolDir    = "cmd/cog-review-shadow"
		toolName   = "cog-review-shadow"
		sawRunner  = "runner-imports-prototype"
		sawToolUse = "tool-imports-runner"
	)
	seen := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "_legacy", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("%s: cannot parse, so cannot prove it does not import the prototype: %v", p, err)
			return nil
		}
		for _, im := range f.Imports {
			switch strings.Trim(im.Path.Value, `"`) {
			case self:
				if dir != runnerDir {
					t.Errorf("%s imports the shadow-only prototype; only %s may", p, runnerDir)
				}
				seen[sawRunner] = true
			case runnerPkg:
				if dir != toolDir {
					t.Errorf("%s imports the shadow-only runner; only %s may", p, toolDir)
				}
				seen[sawToolUse] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The walk must have reached the allowed importers, or it proved nothing.
	for _, k := range []string{sawRunner, sawToolUse} {
		if !seen[k] {
			t.Errorf("walk never saw the %s case; the guard is not looking where it should", k)
		}
	}
	wf, _ := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	if len(wf) == 0 {
		t.Fatal("found no GitHub workflows to check")
	}
	for _, p := range wf {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		for _, name := range []string{"reviewshadow", "reviews-shadow", toolName} {
			if strings.Contains(string(b), name) {
				t.Errorf("%s names the shadow-only prototype (%s)", p, name)
			}
		}
	}
}

// latestCheck must skip a check that is not completed even when everything
// else about it (name, app, head, a success conclusion, a completion time)
// says it is the gate's: removing the Status guard lets it approve.
func TestLatestCheckRequiresCompletedStatus(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	appr := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))
	running := check("success", headA, at)
	running.Status = "in_progress"
	if r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{running}, Reviews: []Review{appr}, Model: model})); r.Verdict == Approve || r.Provenance != Unreviewed {
		t.Fatalf("an in-progress check approved: %s/%s", r.Verdict, r.Provenance)
	}
	// A newer in-progress success must not displace a completed failure.
	fail := check("failure", headA, at)
	running.CompletedAt = at.Add(time.Minute)
	r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{fail, running},
		Reviews: []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))}, Model: model}))
	if r.Verdict != RequestChanges {
		t.Fatalf("an in-progress check displaced the completed one: %s", r.Verdict)
	}
	if _, ok := latestCheck([]CheckRun{running}, headA); ok {
		t.Fatal("latestCheck picked an in-progress check")
	}
}

// Two tied newest reviews with the same state and marker verdict but
// different marker heads are no settled latest review, in either order.
func TestLatestReviewTieComparesMarkerHead(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	onA := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))
	onB := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headB))
	for name, rs := range map[string][]Review{"A,B": {onA, onB}, "B,A": {onB, onA}} {
		if _, ok := latestReview(rs, headA); ok {
			t.Errorf("%s: a tie with different marker heads settled", name)
		}
		r := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)}, Reviews: rs, Model: model}))
		if r.Verdict != Comment || r.Provenance != Unreviewed {
			t.Errorf("%s: got %s/%s", name, r.Verdict, r.Provenance)
		}
	}
	// Marker heads that differ only in case are the same head.
	upper := review("APPROVED", headA, CogReviewAuthor, at, marker("approve", strings.ToUpper(headA)))
	if _, ok := latestReview([]Review{onA, upper}, headA); !ok {
		t.Fatal("control: a tie whose marker heads normalize equal did not settle")
	}
}

// A record that names a known source and reviewer provenance but does not
// validate must not count: removing Compare's Validate guard makes this pair
// agree.
func TestCompareRequiresValidRecords(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	ghDenial := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("failure", headA, at)},
		Reviews: []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, marker("request_changes", headA))}, Model: model}))
	for name, mut := range map[string]func(*Record){
		"live status":  func(r *Record) { r.Status = "live" },
		"no model":     func(r *Record) { r.Model = "" },
		"blank scope":  func(r *Record) { r.Scope = "  " },
		"nil evidence": func(r *Record) { r.Evidence = nil },
	} {
		bad := localRecord()
		bad.Verdict = RequestChanges
		mut(&bad)
		if bad.Validate() == nil || bad.Provenance != FromReviewer || !sources[bad.Source] {
			t.Fatalf("%s: fixture must fail Validate alone", name)
		}
		c := Compare(headA, []Record{bad, ghDenial}, time.Hour, now)
		if c.Agree || c.Reason == "" || len(c.Ignored) != 1 || len(c.Results) != 1 {
			t.Errorf("%s: an invalid record took part: %+v", name, c)
		}
	}
}

// Once two reviewed sources exist, an unreviewed or mechanical record beside
// them takes no part: it neither breaks their agreement nor its head check.
func TestCompareIgnoresNonReviewerRecords(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	gh := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model}))
	unreviewed := FromGitHub(complete(GitHubInput{Head: headA, Model: model}))
	mech := localRecord()
	mech.Provenance, mech.Model, mech.Reviewers = FromMechanical, "", nil
	elsewhere := FromGitHub(complete(GitHubInput{Head: headB, Model: model}))
	c := Compare(headA, []Record{localRecord(), gh, unreviewed, mech, elsewhere}, time.Hour, now)
	if !c.Agree || c.Reason != "" || len(c.Results) != 2 || len(c.Ignored) != 3 {
		t.Fatalf("non-reviewer records took part: %+v", c)
	}
	for _, r := range c.Ignored {
		if r.Provenance == FromReviewer {
			t.Fatalf("a reviewer record was ignored: %+v", r)
		}
	}
	denial := localRecord()
	denial.Verdict = RequestChanges
	if c := Compare(headA, []Record{denial, gh, unreviewed}, time.Hour, now); c.Agree {
		t.Fatal("control: a reviewed disagreement agreed")
	}
}

func TestWriteComparison(t *testing.T) {
	root := t.TempDir()
	at := now.Add(-10 * time.Minute)
	gh := FromGitHub(complete(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, marker("approve", headA))}, Model: model}))
	c := Compare(headA, []Record{localRecord(), gh}, time.Hour, now)
	path, err := WriteComparison(root, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, ".cog", "reviews-shadow", headA+".comparison.json"); path != want {
		t.Fatalf("wrote %s, want %s", path, want)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var back Comparison
	if err := json.Unmarshal(raw, &back); err != nil || !back.Agree || back.Head != headA || len(back.Results) != 2 {
		t.Fatalf("read back %+v (%v)", back, err)
	}
	for name, mut := range map[string]func(*Comparison){
		"live status":       func(c *Comparison) { c.Status = "live" },
		"schema":            func(c *Comparison) { c.Schema = "x" },
		"short head":        func(c *Comparison) { c.Head = "abc" },
		"no time":           func(c *Comparison) { c.At = time.Time{} },
		"nil results":       func(c *Comparison) { c.Results = nil },
		"agree alone":       func(c *Comparison) { c.Results = c.Results[:1] },
		"agree with reason": func(c *Comparison) { c.Reason = "x" },
	} {
		x := c
		x.Results = append([]Result{}, c.Results...)
		mut(&x)
		if _, err := WriteComparison(t.TempDir(), x); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, ".cog", "reviews-shadow"))
	if len(entries) != 1 {
		t.Fatalf("store holds %d entries, want 1", len(entries))
	}
}

func TestWriteComparisonRefusesSymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".cog"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".cog", "reviews-shadow")); err != nil {
		t.Fatal(err)
	}
	c := Compare(headA, nil, time.Hour, now)
	if _, err := WriteComparison(root, c); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("%d entries written outside the store", len(entries))
	}
}

func TestWriteStoreFileRefusesPaths(t *testing.T) {
	for _, name := range []string{"", "../x.json", "a/b.json", ".hidden", "."} {
		if _, err := writeStoreFile(t.TempDir(), name, []byte("{}")); err == nil {
			t.Errorf("%q: written", name)
		}
	}
}
