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

// changedFiles lists the paths a unified git diff touches, from its
// "diff --git a/<x> b/<y>" lines (the b side).
func changedFiles(diff string) []string {
	var out []string
	for _, p := range diffPaths(diff) {
		out = append(out, p[1])
	}
	return out
}

// diffPaths lists both sides of each "diff --git a/<x> b/<y>" line, so a
// rename or deletion shows where a file came from as well as where it went.
func diffPaths(diff string) [][2]string {
	var out [][2]string
	for _, line := range strings.Split(diff, "\n") {
		rest, ok := strings.CutPrefix(line, "diff --git ")
		if !ok {
			continue
		}
		if i := strings.LastIndex(rest, " b/"); i >= 0 {
			out = append(out, [2]string{strings.TrimPrefix(rest[:i], "a/"), rest[i+3:]})
		}
	}
	return out
}

// workflowsDir holds the repository's GitHub Actions workflows.
const workflowsDir = ".github/workflows/"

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
// have, or could be steered by its own input.
func unreviewable(pr PR, in BlindInput, maxDiff int) string {
	switch {
	case len(pr.Diff) > maxDiff:
		return fmt.Sprintf("diff is %d bytes, over the %d byte cap; a blind review of part of it would claim coverage it did not have", len(pr.Diff), maxDiff)
	case pr.ChangedFiles < 0:
		return "GitHub gave no changed-file count, so the diff cannot be checked for truncation"
	case pr.ChangedFiles >= CompareFileLimit:
		return fmt.Sprintf("the pull request changes %d files, at or above GitHub's compare limit of %d, so the diff may be cut", pr.ChangedFiles, CompareFileLimit)
	case diffFileCount(pr.Diff) != pr.ChangedFiles:
		return fmt.Sprintf("the diff holds %d files but the pull request changes %d, so the diff is incomplete", diffFileCount(pr.Diff), pr.ChangedFiles)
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
//   - A change under .github/workflows/ changes the CI that gates judges
//     (pull_request runs use the head's workflow files), so the shadow
//     verdict cannot stand on it: a blocking finding.
func mechanical(pr PR) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !conventionalTitle.MatchString(pr.Title) {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the title does not follow Conventional Commits (type(scope): subject)", Severity: "major"})
	}
	files := changedFiles(pr.Diff)
	if strings.TrimSpace(pr.Diff) == "" || len(files) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the diff is empty", Severity: "major"})
	}
	for _, p := range diffPaths(pr.Diff) {
		if strings.HasPrefix(p[0], workflowsDir) || strings.HasPrefix(p[1], workflowsDir) {
			out = append(out, reviewshadow.Finding{Issue: "mechanical: the change touches " + workflowsDir + ", so its own CI cannot vouch for it", Severity: "blocking"})
			break
		}
	}
	goSrc, goTest := false, false
	for _, f := range files {
		switch {
		case strings.HasSuffix(f, "_test.go"):
			goTest = true
		case strings.HasSuffix(f, ".go"):
			goSrc = true
		}
	}
	if goSrc && !goTest {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: Go source changed with no test changes", Severity: "minor"})
	}
	return out
}

// excludedChecks are the live gate's own check runs (pr-review.yml's
// cog-review verdict check and its review-agent and mechanical jobs). gates
// never reads them: the local verdict must not lean on the verdict it is
// compared with, and they must not count as CI having run.
var excludedChecks = map[string]bool{reviewshadow.CogReviewCheck: true, "review-agent": true, "mechanical": true}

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

// latestByKey keeps, for each (app, check suite, name) outside
// excludedChecks, the run with the highest id (GitHub ids grow, so that is
// the newest rerun).
func latestByKey(runs []CheckRun) map[checkKey]CheckRun {
	out := map[checkKey]CheckRun{}
	for _, c := range runs {
		if excludedChecks[c.Name] {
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

// ciSuite finds the check suite of the CI workflow's pull_request run on
// the head (the newest, if it ran more than once), or says why it cannot.
func ciSuite(pr PR) (int64, string) {
	if !pr.HeadWorkflowRunsComplete {
		return 0, "gates: not every workflow run on the head was read"
	}
	var best WorkflowRun
	for _, r := range pr.HeadWorkflowRuns {
		if r.Path == CIWorkflowFile && r.Event == "pull_request" && reviewshadow.NormalizeHead(r.HeadSHA) == pr.HeadSHA && r.ID > best.ID {
			best = r
		}
	}
	if best.ID == 0 || best.CheckSuiteID == 0 {
		return 0, "gates: no " + CIWorkflowFile + " pull_request run on the head"
	}
	return best.CheckSuiteID, ""
}

// gates reads the CI checks GitHub already ran on the head; nothing is run
// locally. The live gate's own checks never count.
//
//   - Every required check must come from the github-actions check suite
//     of the CI workflow's pull_request run on the head, and conclude
//     success. Missing is a blocking finding; not completed, skipped,
//     neutral or failed is major, except that with baseline set a failure
//     that the base's newest run of the same app and name shares is minor.
//   - Every other check, at its newest rerun per app, check suite and name,
//     must not fail (success, neutral and skipped pass), with the same
//     baseline rule.
//
// Fails closed: an incomplete head list, no checks at all, no required
// list, or no findable CI run is a blocking finding.
func gates(pr PR, baseline bool, required []RequiredCheck) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !pr.HeadCheckRunsComplete {
		return append(out, reviewshadow.Finding{Issue: "gates: not every check run on the head was read", Severity: "blocking"})
	}
	head := latestByKey(pr.HeadCheckRuns)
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
	failure := func(k checkKey, c CheckRun) reviewshadow.Finding {
		if baseFails[[2]string{k.app, k.name}] {
			return reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q, as it does on the base", k.name, c.Conclusion), Severity: "minor"}
		}
		return reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q", k.name, c.Conclusion), Severity: "major"}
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

	judged := map[checkKey]bool{}
	if len(required) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "gates: no required CI checks are known", Severity: "blocking"})
	}
	suite, why := ciSuite(pr)
	if why != "" && len(required) > 0 {
		out = append(out, reviewshadow.Finding{Issue: why, Severity: "blocking"})
	}
	for _, req := range required {
		if why != "" {
			break
		}
		found := false
		for _, k := range keys {
			if k.app != ciApp || k.suite != suite || !req.matches(k.name) {
				continue
			}
			found, judged[k] = true, true
			c := head[k]
			switch {
			case c.Status != "completed":
				out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required check %q has not completed (%s)", k.name, c.Status), Severity: "major"})
			case c.Conclusion == "success":
			case c.Conclusion == "skipped" || c.Conclusion == "neutral":
				out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required check %q concluded %q, not success", k.name, c.Conclusion), Severity: "major"})
			default:
				out = append(out, failure(k, c))
			}
		}
		if !found {
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required CI check %q did not run in the %s pull_request run on the head", req, CIWorkflowFile), Severity: "blocking"})
		}
	}
	for _, k := range keys {
		if judged[k] {
			continue
		}
		c := head[k]
		switch {
		case c.Status != "completed":
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q has not completed (%s)", k.name, c.Status), Severity: "major"})
		case passingConclusions[c.Conclusion]:
		default:
			out = append(out, failure(k, c))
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

// ParseCIChecks reads the checks a GitHub Actions workflow produces: each
// job's name, or its id when it has none, and for a job that calls a
// reusable workflow (uses:), a prefix match on "<name> / ". PROTOTYPE. It
// refuses a job whose check name it cannot predict (a matrix, or a name
// built from an expression), and a workflow with no jobs. filename is used
// only in messages.
func ParseCIChecks(src []byte, filename string) ([]RequiredCheck, error) {
	var wf struct {
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Uses     string `yaml:"uses"`
			Strategy any    `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return nil, fmt.Errorf("runner: %s: %w", filename, err)
	}
	if len(wf.Jobs) == 0 {
		return nil, fmt.Errorf("runner: %s declares no jobs", filename)
	}
	var out []RequiredCheck
	for id, j := range wf.Jobs {
		if j.Strategy != nil || strings.Contains(j.Name, "${{") {
			return nil, fmt.Errorf("runner: %s: job %q has a check name that cannot be predicted", filename, id)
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
	return out, nil
}
