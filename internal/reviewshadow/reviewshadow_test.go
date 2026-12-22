package reviewshadow

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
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
		"no scope":         func(r *Record) { r.Scope = "" },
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

func TestMechanicalProvenancePasses(t *testing.T) {
	r := localRecord()
	r.Provenance = FromMechanical
	if !Passes(r, headA, time.Hour, now) {
		t.Fatal("a mechanical approve did not pass")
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
		"not json":     []byte("{"),
		"unknown key":  []byte(strings.Replace(string(mustJSON(t, base)), `"schema"`, `"approved_by_operator":true,"schema"`, 1)),
		"trailing":     append(mustJSON(t, base), []byte(` {}`)...),
		"github label": mustJSON(t, func() Record { r := base; r.Source = SourceGitHub; return r }()),
		"materialized": mustJSON(t, func() Record { r := base; r.Provenance = Materialized; return r }()),
		"no evidence":  []byte(strings.Replace(string(mustJSON(t, base)), `"evidence":[],`, ``, 1)),
		"unrated":      mustJSON(t, func() Record { r := base; r.Evidence = []Finding{{Issue: "x"}}; return r }()),
		"bad head":     mustJSON(t, func() Record { r := base; r.Head = "deadbeef"; return r }()),
	}
	for name, raw := range cases {
		if _, err := FromLocal(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func check(conclusion, head string, at time.Time) CheckRun {
	return CheckRun{Name: CogReviewCheck, HeadSHA: head, Status: "completed", Conclusion: conclusion, CompletedAt: at}
}

func review(state, head, login string, at time.Time, body string) Review {
	r := Review{State: state, CommitID: head, Body: body, SubmittedAt: at}
	r.User.Login = login
	return r
}

const markerBody = "### cog-review\n\nlooks fine\n\n<!-- cog-review:v1 {\"verdict\":\"approve\",\"head_sha\":\"x\",\"findings\":[{\"file\":\"a.go\",\"line\":\"12\",\"issue\":\"nit\",\"scenario\":\"s\"}],\"unverified_notes\":[]} -->"

func TestFromGitHubApprove(t *testing.T) {
	at := now.Add(-10 * time.Minute)
	r := FromGitHub(GitHubInput{
		Head:      headA,
		CheckRuns: []CheckRun{check("success", headA, at)},
		Reviews:   []Review{review("APPROVED", headA, CogReviewAuthor, at, markerBody)},
		Model:     model, AuthorFamily: "claude",
	})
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
	appr := review("APPROVED", headA, CogReviewAuthor, at, "")
	cases := map[string]GitHubInput{
		"no check":             {Head: headA, Reviews: []Review{appr}, Model: model},
		"check on other head":  {Head: headA, CheckRuns: []CheckRun{check("success", headB, at)}, Reviews: []Review{appr}, Model: model},
		"check not completed":  {Head: headA, CheckRuns: []CheckRun{{Name: CogReviewCheck, HeadSHA: headA, Status: "in_progress", Conclusion: "success"}}, Reviews: []Review{appr}, Model: model},
		"other check name":     {Head: headA, CheckRuns: []CheckRun{{Name: "mechanical", HeadSHA: headA, Status: "completed", Conclusion: "success", CompletedAt: at}}, Reviews: []Review{appr}, Model: model},
		"success no review":    {Head: headA, CheckRuns: []CheckRun{ok}, Model: model},
		"review by a person":   {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("APPROVED", headA, "someone", at, "")}, Model: model},
		"review on other head": {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("APPROVED", headB, CogReviewAuthor, at, "")}, Model: model},
		"failure with approve": {Head: headA, CheckRuns: []CheckRun{check("failure", headA, at)}, Reviews: []Review{appr}, Model: model},
		"success with changes": {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("CHANGES_REQUESTED", headA, CogReviewAuthor, at, "")}, Model: model},
		"unnamed model":        {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{appr}},
		"neutral check":        {Head: headA, CheckRuns: []CheckRun{check("neutral", headA, at)}, Reviews: []Review{appr}, Model: model},
		"dismissed review":     {Head: headA, CheckRuns: []CheckRun{ok}, Reviews: []Review{review("DISMISSED", headA, CogReviewAuthor, at, "")}, Model: model},
	}
	for name, in := range cases {
		r := FromGitHub(in)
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
	r := FromGitHub(GitHubInput{
		Head:      headA,
		CheckRuns: []CheckRun{check("success", headA, early), check("failure", headA, late)},
		Reviews: []Review{
			review("APPROVED", headA, CogReviewAuthor, early, ""),
			review("CHANGES_REQUESTED", headA, CogReviewAuthor, late, ""),
		},
		Model: model,
	})
	if r.Verdict != RequestChanges || r.Provenance != FromReviewer {
		t.Fatalf("latest verdict not used: %+v", r)
	}
}

func TestFromGitHubInfraErrorIsUnreviewed(t *testing.T) {
	r := FromGitHub(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("failure", headA, now)}, Model: model})
	if r.Verdict != Comment || r.Provenance != Unreviewed {
		t.Fatalf("got %+v", r)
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
	gh := FromGitHub(GitHubInput{Head: headA, CheckRuns: []CheckRun{check("success", headA, at)}, Reviews: []Review{review("APPROVED", headA, CogReviewAuthor, at, "")}, Model: model})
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
	entries, _ := os.ReadDir(filepath.Join(root, ".cog", "reviews-shadow"))
	if len(entries) != 1 {
		t.Fatalf("store holds %d entries, want 1 (no temp files left)", len(entries))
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
		"live status":     strings.Replace(string(src), `status  = "prototype"`, `status  = "live"`, 1),
		"github delivery": strings.Replace(string(src), `deliver "local" {`, `deliver "github" {`, 1),
		"live store":      strings.Replace(string(src), `path = ".cog/reviews-shadow"`, `path = ".cog/reviews"`, 1),
		"unknown attr":    strings.Replace(string(src), `version = 1`, "version = 1\n  required = true", 1),
		"bad needs":       strings.Replace(string(src), `needs = ["mechanical",`, `needs = ["later",`, 1),
		"string version":  strings.Replace(string(src), `version = 1`, `version = "1"`, 1),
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
// no other package may import it, and no GitHub workflow may name it.
func TestNothingImportsReviewShadow(t *testing.T) {
	root := repoRoot(t)
	const self = "github.com/myrgic/cogos/internal/reviewshadow"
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
			if p == filepath.Join(root, "internal", "reviewshadow") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		for _, im := range f.Imports {
			if strings.Trim(im.Path.Value, `"`) == self {
				t.Errorf("%s imports the shadow-only prototype", p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wf, _ := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	for _, p := range wf {
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "reviewshadow") || strings.Contains(string(b), "reviews-shadow") {
			t.Errorf("%s names the shadow-only prototype", p)
		}
	}
}
