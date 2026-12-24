package runner

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

// conventionalTitle is the live gate's mechanical title rule, as
// .github/workflows/pr-review.yml's mechanical job states it.
var conventionalTitle = regexp.MustCompile(`^(feat|fix|docs|ci|chore|refactor|perf|test|build|style|revert)(\([a-z0-9._/-]+\))?!?: .+`)

// ciControlled are the path prefixes that hold CI behaviour gates relies
// on (the GitHub workflows and their configuration, and the CI scripts) and
// the workflow declarations that decide how later pull requests are judged.
var ciControlled = []string{".github/", "scripts/ci/", ".cog/workflows/"}

// touchesCI reports whether path lies under ciControlled.
func touchesCI(path string) bool {
	for _, p := range ciControlled {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// diffHeadersTouchCI reports whether any "diff --git" header names a path
// under ciControlled, or is not the plain form "diff --git a/<x> b/<y>":
// git quotes a path holding a quote, a tab, a backslash or non-ASCII, and
// such a header cannot be read safely here, so it counts as touching CI.
func diffHeadersTouchCI(diff string) bool {
	for _, line := range strings.Split(diff, "\n") {
		rest, ok := strings.CutPrefix(line, "diff --git ")
		if !ok {
			continue
		}
		if strings.ContainsAny(rest, "\"\t\\") || !strings.HasPrefix(rest, "a/") || !strings.Contains(rest, " b/") {
			return true
		}
		for _, r := range rest {
			if r > 0x7e || r < 0x20 {
				return true
			}
		}
		// Either side, read both ways a path holding " b/" could split.
		if touchesCI(rest[2:]) {
			return true
		}
		for _, p := range ciControlled {
			if strings.Contains(rest, " b/"+p) {
				return true
			}
		}
	}
	return false
}

// CompareFileLimit is the file count at which GitHub's compare API may
// leave files out of a diff. A pull request at or above it is not reviewed.
const CompareFileLimit = 300

// diffFileCount counts the "diff --git" headers in a unified diff: one per
// file.
func diffFileCount(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			n++
		}
	}
	return n
}

// unreviewable says why no blind reviewer may see this input, or "" when
// one may. Each reason means a review would claim coverage it did not
// have, could be steered by its own input, or would be judged by rules the
// author chose.
func unreviewable(pr PR, in BlindInput, maxDiff int) string {
	switch {
	case pr.BaseRef == "" || pr.BaseRef != pr.DefaultBranch:
		return fmt.Sprintf("the pull request targets %q, not the default branch %q, so the workflow and CI rules read at its base were chosen by its author", pr.BaseRef, pr.DefaultBranch)
	case !pr.BaseOnDefault:
		return fmt.Sprintf("the base commit %s is not on the default branch %q, so the rules read at it were not merged there", pr.BaseSHA, pr.DefaultBranch)
	case len(pr.Diff) > maxDiff:
		return fmt.Sprintf("diff is %d bytes, over the %d byte cap; a blind review of part of it would claim coverage it did not have", len(pr.Diff), maxDiff)
	case pr.ChangedFiles < 0:
		return "GitHub gave no changed-file count, so the diff cannot be checked for truncation"
	case pr.ChangedFiles >= CompareFileLimit:
		return fmt.Sprintf("the pull request changes %d files, at or above GitHub's compare limit of %d, so the diff may be cut", pr.ChangedFiles, CompareFileLimit)
	case diffFileCount(pr.Diff) != pr.ChangedFiles:
		return fmt.Sprintf("the diff holds %d files but the pull request changes %d, so the diff is incomplete", diffFileCount(pr.Diff), pr.ChangedFiles)
	case !pr.FilesComplete || len(pr.Files) != pr.ChangedFiles:
		return fmt.Sprintf("the files list holds %d files (complete: %v) but the pull request changes %d", len(pr.Files), pr.FilesComplete, pr.ChangedFiles)
	}
	if part := NonceClash(in); part != "" {
		return "the " + part + " contains this run's nonce, so it could forge the end of its data block"
	}
	return ""
}

// mechanical runs the deterministic checks the live gate's mechanical job
// runs, plus one it cannot need: the diff must not be empty.
//
//   - The title must follow Conventional Commits (the live gate fails on
//     this): a major finding.
//   - Go source changed with no _test.go change (the live gate only warns):
//     a minor finding, which does not block.
//   - An empty diff gives a blind reviewer nothing to judge: a major
//     finding.
//   - A change under .github/ or scripts/ci/ changes the CI that gates
//     judges (pull_request runs use the workflow files and scripts of the
//     merge commit, so the pull request's own versions), and a change under
//     .cog/workflows/ changes how later pull requests are judged, so the
//     shadow verdict cannot stand on either: a blocking finding. The paths come from
//     the pull request files API (old and new path of a rename) and from
//     the diff headers; a header that is quoted or cannot be parsed counts
//     as such a change. Other files CI runs that the pull request controls
//     (the Makefile, other scripts, the linter config) are left to the
//     blind reviewers.
//   - A files list that is incomplete is a blocking finding.
func mechanical(pr PR) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !conventionalTitle.MatchString(pr.Title) {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the title does not follow Conventional Commits (type(scope): subject)", Severity: "major"})
	}
	if !pr.FilesComplete {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: not every changed file was read", Severity: "blocking"})
	}
	if strings.TrimSpace(pr.Diff) == "" || len(pr.Files) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the diff is empty", Severity: "major"})
	}
	touches := diffHeadersTouchCI(pr.Diff)
	for _, f := range pr.Files {
		touches = touches || touchesCI(f.Filename) || touchesCI(f.PreviousFilename)
	}
	if touches {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the change touches " + strings.Join(ciControlled, " or ") + " (or a diff header could not be read), so the CI and rules it changes cannot vouch for it", Severity: "blocking"})
	}
	goSrc, goTest := false, false
	for _, f := range pr.Files {
		switch {
		case strings.HasSuffix(f.Filename, "_test.go"):
			goTest = true
		case strings.HasSuffix(f.Filename, ".go"):
			goSrc = true
		}
	}
	if goSrc && !goTest {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: Go source changed with no test changes", Severity: "minor"})
	}
	return out
}

// excludedChecks are the names of the live gate's own check runs
// (pr-review.yml's cog-review verdict check and its review-agent and
// mechanical jobs). gates does not read them, so the local verdict does not
// lean on the verdict it is compared with and they do not count as CI; see
// liveGateCheck for which runs under these names are the live gate's.
var excludedChecks = map[string]bool{reviewshadow.CogReviewCheck: true, "review-agent": true, "mechanical": true}

// liveGateCheck reports whether a check run is the live gate's own: a
// github-actions check under one of excludedChecks' names in the check
// suite of a pr-review.yml run on the head. The cog-review verdict check is
// written through the API, so it may sit in a suite no workflow run names;
// a github-actions cog-review check outside any other workflow run's suite
// counts as the live gate's too. Any other same-named check (another app,
// another workflow's suite) is judged like any other check.
func liveGateCheck(pr PR, c CheckRun) bool {
	if !excludedChecks[c.Name] || c.App.Slug != ciApp {
		return false
	}
	other := false
	for _, r := range pr.HeadWorkflowRuns {
		if r.CheckSuiteID != c.CheckSuite.ID {
			continue
		}
		if r.Path == LiveGateWorkflowFile {
			return true
		}
		other = true
	}
	return c.Name == reviewshadow.CogReviewCheck && !other
}

// ciApp is the app whose check runs count as CI.
const ciApp = "github-actions"

// passingConclusions are the conclusions that let a check that is not
// required pass. A required check must conclude success.
var passingConclusions = map[string]bool{"success": true, "neutral": true, "skipped": true}

// checkKey names one check within one check suite of one app. A workflow
// run is one check suite, and a rerun of its job lands in the same suite,
// so the newest run per key is that job's current result; the same name in
// another suite (another workflow, or another event's run) is another key
// and must pass on its own.
type checkKey struct {
	app   string
	suite int64
	name  string
}

// latestByKey keeps, for each (app, check suite, name), the run with the
// highest id (GitHub ids grow, so that is the newest rerun), leaving out the
// live gate's own checks.
func latestByKey(pr PR) map[checkKey]CheckRun {
	out := map[checkKey]CheckRun{}
	for _, c := range pr.HeadCheckRuns {
		if liveGateCheck(pr, c) {
			continue
		}
		k := checkKey{app: c.App.Slug, suite: c.CheckSuite.ID, name: c.Name}
		if cur, ok := out[k]; !ok || c.ID > cur.ID {
			out[k] = c
		}
	}
	return out
}

// RequiredCheck is one check the CI workflow must report on the head. For
// a job that calls a reusable workflow (Prefix), GitHub names its check
// runs "<Name> / <called job>", and at least one such run is required.
type RequiredCheck struct {
	Name   string `json:"name"`
	Prefix bool   `json:"prefix,omitempty"`
}

func (r RequiredCheck) matches(name string) bool {
	if r.Prefix {
		return strings.HasPrefix(name, r.Name+" / ")
	}
	return name == r.Name
}

func (r RequiredCheck) String() string {
	if r.Prefix {
		return r.Name + " / *"
	}
	return r.Name
}

// ciRun finds the CI workflow's pull_request run on the head made for this
// pull request against the default branch (the newest, if more than one),
// or says why it cannot. A run GitHub ties to no pull request (as it does
// for a fork's) or only to another pull request or base never counts: its
// jobs could come from another branch's ci.yml.
func ciRun(pr PR) (WorkflowRun, string) {
	if !pr.HeadWorkflowRunsComplete {
		return WorkflowRun{}, "gates: not every workflow run on the head was read"
	}
	var best WorkflowRun
	unmatched := false
	for _, r := range pr.HeadWorkflowRuns {
		if r.Path != CIWorkflowFile || r.Event != "pull_request" || reviewshadow.NormalizeHead(r.HeadSHA) != pr.HeadSHA {
			continue
		}
		ours := false
		for _, p := range r.PullRequests {
			ours = ours || (p.Number == pr.Number && pr.DefaultBranch != "" && p.Base.Ref == pr.DefaultBranch)
		}
		if !ours {
			unmatched = true
			continue
		}
		if r.ID > best.ID {
			best = r
		}
	}
	switch {
	case best.ID != 0 && best.CheckSuiteID != 0:
		return best, ""
	case unmatched:
		return WorkflowRun{}, fmt.Sprintf("gates: no %s pull_request run on the head is tied to pull request #%d against %q (a fork's run names no pull request)", CIWorkflowFile, pr.Number, pr.DefaultBranch)
	}
	return WorkflowRun{}, "gates: no " + CIWorkflowFile + " pull_request run on the head"
}

// latestJobs keeps, per job name, the job of the highest attempt (then the
// highest id), as GitHub's filter=latest would.
func latestJobs(jobs []Job) map[string]Job {
	out := map[string]Job{}
	for _, j := range jobs {
		cur, ok := out[j.Name]
		if !ok || j.RunAttempt > cur.RunAttempt || (j.RunAttempt == cur.RunAttempt && j.ID > cur.ID) {
			out[j.Name] = j
		}
	}
	return out
}

// gates reads the CI checks GitHub already ran on the head; nothing is run
// locally. The live gate's own checks never count.
//
//   - Required checks are judged from the jobs of the CI workflow's
//     pull_request run on the head (each job name at its latest attempt):
//     every required job must have run and concluded success, and its
//     check run (same id as the job) must be in that run's github-actions
//     check suite under the same name. A required job that is missing, or
//     a job with no such check run, is a blocking finding; one not
//     completed, skipped, neutral or failed is major, whatever the base
//     shows. A check run in that suite under a required name that is no
//     job of the run is blocking: something else wrote it.
//   - Every other check, at its newest rerun per app, check suite and name,
//     must not fail (success, neutral and skipped pass). With baseline
//     set, a failure that the base's newest run of the same app and name
//     shares is minor rather than major; this never applies to a required
//     check.
//
// Fails closed: an incomplete head list, no checks at all, no required
// list, no findable CI run, or an unread job list is a blocking finding.
func gates(pr PR, baseline bool, required []RequiredCheck) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !pr.HeadCheckRunsComplete {
		return append(out, reviewshadow.Finding{Issue: "gates: not every check run on the head was read", Severity: "blocking"})
	}
	head := latestByKey(pr)
	if len(head) == 0 {
		return append(out, reviewshadow.Finding{Issue: "gates: no CI check ran on the head", Severity: "blocking"})
	}
	// Baseline: the newest base run per app and name, failing or not.
	var baseFails map[[2]string]bool
	if baseline && pr.BaseCheckRunsComplete {
		baseFails = map[[2]string]bool{}
		newest := map[[2]string]CheckRun{}
		for _, c := range pr.BaseCheckRuns {
			k := [2]string{c.App.Slug, c.Name}
			if cur, ok := newest[k]; !ok || c.ID > cur.ID {
				newest[k] = c
			}
		}
		for k, c := range newest {
			baseFails[k] = c.Status == "completed" && !passingConclusions[c.Conclusion]
		}
	}
	keys := make([]checkKey, 0, len(head))
	for k := range head {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.name != b.name {
			return a.name < b.name
		}
		if a.app != b.app {
			return a.app < b.app
		}
		return a.suite < b.suite
	})
	isRequired := func(name string) bool {
		for _, r := range required {
			if r.matches(name) {
				return true
			}
		}
		return false
	}

	if len(required) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "gates: no required CI checks are known", Severity: "blocking"})
	}
	run, why := ciRun(pr)
	switch {
	case why != "":
	case pr.CIRun == nil || pr.CIRun.ID != run.ID:
		why = "gates: the jobs of the " + CIWorkflowFile + " pull_request run were not read"
	case !pr.CIJobsComplete:
		why = "gates: not every job of the " + CIWorkflowFile + " pull_request run was read"
	}
	if why != "" && len(required) > 0 {
		out = append(out, reviewshadow.Finding{Issue: why, Severity: "blocking"})
	}
	if why == "" {
		jobIDs := map[int64]bool{}
		for _, j := range pr.CIJobs {
			jobIDs[j.ID] = true
		}
		byID := map[int64]CheckRun{}
		for _, c := range pr.HeadCheckRuns {
			byID[c.ID] = c
		}
		latest := latestJobs(pr.CIJobs)
		names := make([]string, 0, len(latest))
		for n := range latest {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, req := range required {
			found := false
			for _, n := range names {
				if !req.matches(n) {
					continue
				}
				found = true
				j := latest[n]
				c, ok := byID[j.ID]
				switch {
				case !ok || c.Name != j.Name || c.App.Slug != ciApp || c.CheckSuite.ID != run.CheckSuiteID:
					out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required job %q has no check run of its own in the %s run's check suite", n, CIWorkflowFile), Severity: "blocking"})
				case c.Status != j.Status || c.Conclusion != j.Conclusion:
					out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required job %q (%s/%s) and its check run (%s/%s) disagree", n, j.Status, j.Conclusion, c.Status, c.Conclusion), Severity: "blocking"})
				case j.Status != "completed":
					out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required job %q has not completed (%s)", n, j.Status), Severity: "major"})
				case j.Conclusion != "success":
					out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required job %q concluded %q, not success", n, j.Conclusion), Severity: "major"})
				}
			}
			if !found {
				out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required job %q did not run in the %s pull_request run on the head", req, CIWorkflowFile), Severity: "blocking"})
			}
		}
		// Any check run in the CI suite under a required name must be one
		// of the run's jobs, from some attempt.
		var stray []string
		for _, c := range pr.HeadCheckRuns {
			if c.App.Slug == ciApp && c.CheckSuite.ID == run.CheckSuiteID && isRequired(c.Name) && !jobIDs[c.ID] {
				stray = append(stray, fmt.Sprintf("%q (%d)", c.Name, c.ID))
			}
		}
		sort.Strings(stray)
		for _, x := range stray {
			out = append(out, reviewshadow.Finding{Issue: "gates: check run " + x + " sits in the " + CIWorkflowFile + " run's check suite under a required name but is no job of that run", Severity: "blocking"})
		}
	}
	for _, k := range keys {
		// The CI run's required checks were judged from its jobs above.
		if why == "" && k.app == ciApp && k.suite == run.CheckSuiteID && isRequired(k.name) {
			continue
		}
		c := head[k]
		switch {
		case c.Status != "completed":
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q has not completed (%s)", k.name, c.Status), Severity: "major"})
		case passingConclusions[c.Conclusion]:
		case baseFails[[2]string{k.app, k.name}] && !isRequired(k.name):
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q, as it does on the base", k.name, c.Conclusion), Severity: "minor"})
		default:
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q", k.name, c.Conclusion), Severity: "major"})
		}
	}
	return out
}

// CIChecks reads the checks a GitHub Actions workflow file requires, from
// disk; see ParseCIChecks.
func CIChecks(path string) ([]RequiredCheck, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseCIChecks(raw, path)
}

// ParseCIChecks reads the checks a GitHub Actions workflow produces on a
// pull request: each job's name, or its id when it has none, and for a job
// that calls a reusable workflow (uses:), a prefix match on "<name> / ".
// PROTOTYPE. It refuses, so the operator hears of it at once rather than as
// a gates finding on every pull request: a workflow that does not run on
// pull_request, a job whose check name it cannot predict (a matrix, or a
// name built from an expression), a job whose if: plainly excludes
// pull_request (if: false, an event_name other than pull_request, or
// event_name != 'pull_request'), a job named like the live gate's checks,
// and a workflow with no jobs. filename is used only in messages.
func ParseCIChecks(src []byte, filename string) ([]RequiredCheck, error) {
	var wf struct {
		On   any `yaml:"on"`
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Uses     string `yaml:"uses"`
			If       any    `yaml:"if"`
			Strategy any    `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return nil, fmt.Errorf("runner: %s: %w", filename, err)
	}
	if !onPullRequest(wf.On) {
		return nil, fmt.Errorf("runner: %s does not run on pull_request, so no job of it can pass gates", filename)
	}
	if len(wf.Jobs) == 0 {
		return nil, fmt.Errorf("runner: %s declares no jobs", filename)
	}
	var out []RequiredCheck
	for id, j := range wf.Jobs {
		if j.Strategy != nil || strings.Contains(j.Name, "${{") {
			return nil, fmt.Errorf("runner: %s: job %q has a check name that cannot be predicted", filename, id)
		}
		if excludesPullRequest(j.If) {
			return nil, fmt.Errorf("runner: %s: job %q has if: %v, which never runs on pull_request, so it could never pass gates", filename, id, j.If)
		}
		name := id
		if j.Name != "" {
			name = j.Name
		}
		if excludedChecks[name] {
			return nil, fmt.Errorf("runner: %s: job %q shares a name with the live gate's checks", filename, id)
		}
		out = append(out, RequiredCheck{Name: name, Prefix: j.Uses != ""})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	// Jobs are judged one per name, so two jobs that share a name (a job's
	// id against another's name included, in any case) would let one hide
	// the other's failure; so would a job named under a reusable job's
	// "<name> / " prefix.
	for i, a := range out {
		for _, b := range out[i+1:] {
			if strings.EqualFold(a.Name, b.Name) {
				return nil, fmt.Errorf("runner: %s: two jobs share the check name %q, so one could hide the other", filename, a.Name)
			}
		}
		for _, b := range out {
			if a.Prefix && b != a && len(b.Name) >= len(a.Name)+3 && strings.EqualFold(b.Name[:len(a.Name)+3], a.Name+" / ") {
				return nil, fmt.Errorf("runner: %s: job %q is named under reusable job %q, so one could hide the other", filename, b.Name, a.Name)
			}
		}
	}
	return out, nil
}

// onPullRequest reports whether a workflow's on: (a string, a list or a
// map) names pull_request.
func onPullRequest(on any) bool {
	switch v := on.(type) {
	case string:
		return v == "pull_request"
	case []any:
		for _, e := range v {
			if e == "pull_request" {
				return true
			}
		}
	case map[string]any:
		_, ok := v["pull_request"]
		return ok
	}
	return false
}

var eventNameRe = regexp.MustCompile(`github\.event_name(==|!=)['"]([a-z_]+)['"]`)

// excludesPullRequest reports whether a job's if: plainly never holds on a
// pull_request event: false, or a condition on github.event_name that
// names only other events (or says != 'pull_request') and does not
// mention pull_request otherwise. Anything subtler is left to gates.
func excludesPullRequest(cond any) bool {
	switch v := cond.(type) {
	case nil:
		return false
	case bool:
		return !v
	case string:
		c := strings.NewReplacer(" ", "", "\t", "", "\n", "", "${{", "", "}}", "").Replace(v)
		if c == "false" {
			return true
		}
		ms := eventNameRe.FindAllStringSubmatch(c, -1)
		if len(ms) == 0 {
			return false
		}
		for _, m := range ms {
			if m[1] == "!=" && m[2] == "pull_request" {
				return !strings.Contains(c, "||")
			}
			if m[1] == "==" && m[2] == "pull_request" {
				return false
			}
		}
		// Only == other events: excludes pull_request unless joined by an
		// or with something else.
		return !strings.Contains(c, "||") || len(ms) == strings.Count(c, "||")+1
	}
	return false
}
