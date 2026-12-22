package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

// StepStatus says what became of one declared step.
type StepStatus string

const (
	StepRan            StepStatus = "ran"
	StepFailed         StepStatus = "failed"
	StepSkipped        StepStatus = "skipped"
	StepNotImplemented StepStatus = "not_implemented"
)

// StepReport is one declared step's outcome, in declaration order.
type StepReport struct {
	Name     string                 `json:"name"`
	Uses     string                 `json:"uses"`
	Status   StepStatus             `json:"status"`
	Detail   string                 `json:"detail,omitempty"`
	Model    string                 `json:"model,omitempty"`
	Harness  string                 `json:"harness,omitempty"`
	Verdict  reviewshadow.Verdict   `json:"verdict,omitempty"`
	Escalate bool                   `json:"escalate,omitempty"`
	Flagged  bool                   `json:"flagged,omitempty"`
	Findings []reviewshadow.Finding `json:"findings,omitempty"`
}

// Options configures one run. PROTOTYPE.
type Options struct {
	// Root is the workspace whose .cog/reviews-shadow receives the records.
	Root   string
	Repo   string // owner/name
	Number int
	// Head, when set, must be the pull request's current head.
	Head   string
	DryRun bool // fetch and review, write nothing

	// The workflow declaration and the CI workflow are not options: Run
	// reads both at the pull request's base commit (WorkflowFile,
	// CIWorkflowFile), so neither the head nor a local checkout can change
	// what judges the head.

	// Reviewers maps each review/ai step's name to its blind reviewer.
	Reviewers map[string]Reviewer
	// GateModel is the live gate's effective reviewer model (node-local).
	GateModel    string
	AuthorFamily string

	MaxAge       time.Duration
	MaxDiffBytes int
	MaxPages     int
	Now          func() time.Time
	// Nonce draws the run's prompt nonce; nil means NewNonce.
	Nonce func() (string, error)
}

// Result is what one run produced.
type Result struct {
	DryRun bool   `json:"dry_run"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	// RequiredChecks are the checks the base's CI workflow requires.
	RequiredChecks []RequiredCheck         `json:"required_checks"`
	Steps          []StepReport            `json:"steps"`
	Local          reviewshadow.Record     `json:"local"`
	GitHub         reviewshadow.Record     `json:"github"`
	Comparison     reviewshadow.Comparison `json:"comparison"`
	Written        []string                `json:"written"`
}

// Step uses this runner knows.
const (
	usesMechanical = "review/mechanical"
	usesGates      = "review/gates"
	usesAI         = "review/ai"
	usesCombine    = "review/combine"
	usesEscalate   = "review/escalate"
)

// runnerName and harnessPrefix identify this runner on local records.
const (
	runnerName    = "cog-review-shadow"
	harnessPrefix = "cog-review-shadow/"
)

func (o Options) check() error {
	var errs []error
	if strings.TrimSpace(o.Root) == "" {
		errs = append(errs, errors.New("root is empty"))
	}
	if o.MaxAge <= 0 || o.MaxDiffBytes <= 0 || o.MaxPages <= 0 {
		errs = append(errs, errors.New("max age, max diff bytes and max pages must be positive"))
	}
	if o.Now == nil {
		errs = append(errs, errors.New("no clock"))
	}
	return errors.Join(errs...)
}

// checkPlan checks the workflow read at the base against the options: the
// steps it needs (exactly one mechanical, gates and combine step, a combine
// that needs every check and blind review once), a reviewer of an allowed
// class for every blind review, and a known CI requirement.
func (o Options) checkPlan(w reviewshadow.WorkflowDecl, required []RequiredCheck) error {
	var errs []error
	if w.Name != reviewshadow.Workflow {
		errs = append(errs, fmt.Errorf("workflow %q is not the loaded %q declaration", w.Name, reviewshadow.Workflow))
	}
	counts := map[string]int{}
	for _, s := range w.Steps {
		counts[s.Uses]++
	}
	for _, u := range []string{usesMechanical, usesGates, usesCombine} {
		if counts[u] != 1 {
			errs = append(errs, fmt.Errorf("workflow has %d %s steps, want exactly one", counts[u], u))
		}
	}
	for _, s := range w.Steps {
		needs := map[string]bool{}
		for _, n := range s.Needs {
			if needs[n] {
				errs = append(errs, fmt.Errorf("step %q needs %q twice", s.Name, n))
			}
			needs[n] = true
		}
		switch s.Uses {
		case usesCombine:
			for _, x := range w.Steps {
				if (x.Uses == usesAI || x.Uses == usesMechanical || x.Uses == usesGates) && !needs[x.Name] {
					errs = append(errs, fmt.Errorf("combine step %q does not need %q; it must need every check and blind review", s.Name, x.Name))
				}
			}
		case usesGates:
			if len(required) == 0 {
				errs = append(errs, fmt.Errorf("step %q: no required CI checks given", s.Name))
			}
		case usesAI:
			r, ok := o.Reviewers[s.Name]
			if !ok || r == nil {
				errs = append(errs, fmt.Errorf("step %q: no reviewer configured", s.Name))
				continue
			}
			if strings.TrimSpace(r.Model()) == "" {
				errs = append(errs, fmt.Errorf("step %q: reviewer names no model", s.Name))
			}
			allowed := false
			for _, tok := range strings.Split(s.Reviewer, "|") {
				if tok == r.Class() {
					allowed = true
				}
			}
			if !allowed {
				errs = append(errs, fmt.Errorf("step %q: reviewer class %q is not one of %q", s.Name, r.Class(), s.Reviewer))
			}
		case usesMechanical, usesEscalate:
		default:
			errs = append(errs, fmt.Errorf("step %q uses %q, which this runner does not know", s.Name, s.Uses))
		}
	}
	for name := range o.Reviewers {
		found := false
		for _, s := range w.Steps {
			found = found || (s.Name == name && s.Uses == usesAI)
		}
		if !found {
			errs = append(errs, fmt.Errorf("reviewer configured for %q, which is not a review/ai step", name))
		}
	}
	return errors.Join(errs...)
}

// stepOut is what a step left for the steps after it.
type stepOut struct {
	uses     string
	status   StepStatus
	detail   string
	findings []reviewshadow.Finding
	verdict  *ReviewerVerdict
	model    string
	harness  string
	flagged  bool
	record   *reviewshadow.Record
}

// Run executes the declared blind-review steps on one pull request head,
// builds the local record and the live gate's record, compares them, and,
// unless DryRun, writes all three to the shadow store. It never writes
// anywhere else and never sends anything to GitHub. PROTOTYPE.
func Run(ctx context.Context, api API, o Options) (Result, error) {
	if err := o.check(); err != nil {
		return Result{}, fmt.Errorf("runner: %w", err)
	}
	pr, err := Fetch(ctx, api, o.Repo, o.Number, o.Head, o.MaxPages)
	if err != nil {
		return Result{}, err
	}
	// What judges the head is read at the base: a pull request cannot
	// rewrite its own workflow or CI requirements.
	wf, err := reviewshadow.ParseWorkflow(pr.BaseWorkflow, WorkflowFile+"@"+pr.BaseSHA)
	if err != nil {
		return Result{}, fmt.Errorf("runner: %w", err)
	}
	required, err := ParseCIChecks(pr.BaseCI, CIWorkflowFile+"@"+pr.BaseSHA)
	if err != nil {
		return Result{}, err
	}
	if err := o.checkPlan(wf, required); err != nil {
		return Result{}, fmt.Errorf("runner: %w", err)
	}
	res := Result{DryRun: o.DryRun, Repo: pr.Repo, Number: pr.Number, Head: pr.HeadSHA, Base: pr.BaseSHA,
		RequiredChecks: required, Steps: []StepReport{}, Written: []string{}}
	newNonce := o.Nonce
	if newNonce == nil {
		newNonce = NewNonce
	}
	nonce, err := newNonce()
	if err != nil {
		return Result{}, fmt.Errorf("runner: nonce: %w", err)
	}
	blind := BlindInput{Title: pr.Title, Body: pr.Body, Diff: pr.Diff, Nonce: nonce}
	// Checked once, before any reviewer: input no blind reviewer may see.
	refusal := unreviewable(pr, blind, o.MaxDiffBytes)

	outs := map[string]*stepOut{}
	var local *reviewshadow.Record
	for _, s := range wf.Steps {
		out := &stepOut{uses: s.Uses, findings: []reviewshadow.Finding{}}
		switch s.Uses {
		case usesMechanical:
			out.status, out.findings = StepRan, mechanical(pr)
		case usesGates:
			out.status, out.findings = StepRan, gates(pr, s.Baseline, required)
			if s.Baseline && !pr.BaseCheckRunsComplete {
				out.detail = "not every check run on the base was read, so no failure is treated as a baseline failure"
			}
		case usesAI:
			r := o.Reviewers[s.Name]
			out.model, out.harness = r.Model(), r.Harness()
			if refusal != "" {
				out.status, out.detail = StepSkipped, refusal
				break
			}
			// Each reviewer gets the same BlindInput and nothing another
			// step produced.
			v, err := r.Review(ctx, blind)
			if err != nil {
				out.status, out.detail = StepFailed, clip(err.Error(), 500)
				break
			}
			out.status, out.verdict = StepRan, &v
			out.findings = v.Findings
		case usesCombine:
			rec := combine(s, outs, pr.HeadSHA, o)
			out.status, out.record, out.flagged = StepRan, &rec, rec.Escalate
			out.findings = nil
			local = &rec
		case usesEscalate:
			if !whenHolds(s.When, outs) {
				out.status, out.detail = StepSkipped, "nothing flagged"
				break
			}
			out.status = StepNotImplemented
			out.detail = "escalation is not wired in this prototype; the record keeps escalate set, so it cannot approve"
		}
		outs[s.Name] = out
		rep := StepReport{Name: s.Name, Uses: s.Uses, Status: out.status, Detail: out.detail, Model: out.model,
			Harness: out.harness, Flagged: out.flagged, Findings: out.findings}
		if out.verdict != nil {
			rep.Verdict, rep.Escalate = out.verdict.Verdict, out.verdict.Escalate
		}
		if out.record != nil {
			rep.Verdict = out.record.Normalize().Verdict
		}
		res.Steps = append(res.Steps, rep)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("runner: interrupted, nothing written: %w", err)
	}
	if local == nil {
		return Result{}, errors.New("runner: the combine step produced no record")
	}

	now := o.Now().UTC()
	res.Local = local.Normalize()
	res.GitHub = GitHubRecord(pr, o.GateModel, o.AuthorFamily)
	// Both records, and their comparison, name the pull request and the
	// base the head was judged against.
	for _, r := range []*reviewshadow.Record{&res.Local, &res.GitHub} {
		r.PR, r.Base, r.BaseRef = pr.Number, pr.BaseSHA, pr.BaseRef
	}
	res.Comparison = reviewshadow.Compare(pr.HeadSHA, []reviewshadow.Record{res.Local, res.GitHub}, o.MaxAge, now)
	res.Comparison.PR, res.Comparison.Base, res.Comparison.BaseRef = pr.Number, pr.BaseSHA, pr.BaseRef
	for _, r := range []reviewshadow.Record{res.Local, res.GitHub} {
		if err := r.Validate(); err != nil {
			return Result{}, fmt.Errorf("runner: built an invalid %s record: %w", r.Source, err)
		}
	}
	if o.DryRun {
		return res, nil
	}
	for _, r := range []reviewshadow.Record{res.Local, res.GitHub} {
		p, err := reviewshadow.WriteShadow(o.Root, r)
		if err != nil {
			return res, err
		}
		res.Written = append(res.Written, p)
	}
	p, err := reviewshadow.WriteComparison(o.Root, res.Comparison)
	if err != nil {
		return res, err
	}
	res.Written = append(res.Written, p)
	return res, nil
}

// whenHolds evaluates a step's when, which LoadWorkflow has already limited
// to <step>.flagged on a combine step in its needs. An empty when holds.
func whenHolds(when string, outs map[string]*stepOut) bool {
	if when == "" {
		return true
	}
	step, field, _ := strings.Cut(when, ".")
	o, ok := outs[step]
	return ok && field == "flagged" && o.flagged
}

// reviewerVerdict applies the record rules to one reviewer's verdict: an
// APPROVE with a blocking or major finding is REQUEST_CHANGES, and an
// escalated APPROVE is COMMENT.
func reviewerVerdict(v ReviewerVerdict) reviewshadow.Verdict {
	if v.Verdict != reviewshadow.Approve {
		return v.Verdict
	}
	for _, f := range v.Findings {
		if s := reviewshadow.NormalizeSeverity(f.Severity); s == "blocking" || s == "major" {
			return reviewshadow.RequestChanges
		}
	}
	if v.Escalate {
		return reviewshadow.Comment
	}
	return reviewshadow.Approve
}

// combine builds the local record from the steps the combine step needs.
// It approves only when every needed blind reviewer approved (and the
// record rules leave that standing after the mechanical and gate findings
// join the evidence); a flag from any reviewer sets escalate. Unless every
// needed step ran and at least two blind reviewers gave a verdict, the
// record is COMMENT with provenance unreviewed.
func combine(s reviewshadow.StepDecl, outs map[string]*stepOut, head string, o Options) reviewshadow.Record {
	evidence := []reviewshadow.Finding{}
	var models, harnesses, families []string
	var reviewers []string
	reviewed, blind, approvals, changes := true, 0, 0, 0
	escalate := false
	counted := map[string]bool{}
	for _, n := range s.Needs {
		// Each step counts once, however often it is named.
		if counted[n] {
			continue
		}
		counted[n] = true
		out := outs[n]
		if out == nil {
			reviewed = false
			continue
		}
		if out.uses != usesAI {
			if out.status != StepRan {
				reviewed = false
			}
			evidence = append(evidence, out.findings...)
			continue
		}
		blind++
		reviewers = append(reviewers, out.model)
		models = appendUnique(models, out.model)
		harnesses = appendUnique(harnesses, out.harness)
		families = appendUnique(families, reviewshadow.Family(out.model))
		if out.status != StepRan || out.verdict == nil {
			reviewed = false
			evidence = append(evidence, reviewshadow.Finding{
				Issue:    clip(fmt.Sprintf("%s: produced no verdict (%s): %s", n, out.status, out.detail), 600),
				Severity: "blocking",
			})
			continue
		}
		for _, f := range out.verdict.Findings {
			f.Issue = n + ": " + f.Issue
			// ParseVerdict refuses an unrated finding; a Reviewer that
			// bypasses it still cannot leave one unrated (or let it pass).
			if reviewshadow.NormalizeSeverity(f.Severity) == reviewshadow.Unrated {
				f.Severity = "blocking"
			}
			evidence = append(evidence, f)
		}
		escalate = escalate || out.verdict.Escalate
		switch reviewerVerdict(*out.verdict) {
		case reviewshadow.Approve:
			approvals++
		case reviewshadow.RequestChanges, reviewshadow.Blocking:
			changes++
		}
	}
	rec := reviewshadow.Record{
		Schema: reviewshadow.Schema, Status: reviewshadow.Status, Workflow: reviewshadow.Workflow,
		Source: reviewshadow.SourceLocal, Runner: runnerName, Head: head,
		Evidence: evidence, Model: strings.Join(models, "+"),
		Harness: harnessPrefix + strings.Join(harnesses, "+"),
		At:      o.Now().UTC(), Scope: "pr", Escalate: escalate,
		Reviewers: reviewers, AuthorFamily: o.AuthorFamily, ReviewerFamily: strings.Join(families, "+"),
	}
	switch {
	case !reviewed || blind < 2:
		rec.Verdict, rec.Provenance = reviewshadow.Comment, reviewshadow.Unreviewed
	case approvals == blind:
		rec.Verdict, rec.Provenance = reviewshadow.Approve, reviewshadow.FromReviewer
	case changes > 0:
		rec.Verdict, rec.Provenance = reviewshadow.RequestChanges, reviewshadow.FromReviewer
	default:
		rec.Verdict, rec.Provenance = reviewshadow.Comment, reviewshadow.FromReviewer
	}
	return rec
}

func appendUnique(xs []string, x string) []string {
	if x == "" {
		return xs
	}
	for _, y := range xs {
		if y == x {
			return xs
		}
	}
	return append(xs, x)
}

// clip shortens s to at most n bytes on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// LoadWorkflow loads the blind-review declaration through
// reviewshadow.LoadWorkflow, so callers of this package need not import the
// prototype themselves.
func LoadWorkflow(path string) (reviewshadow.WorkflowDecl, error) {
	return reviewshadow.LoadWorkflow(path)
}
