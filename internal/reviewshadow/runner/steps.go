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
	for _, line := range strings.Split(diff, "\n") {
		rest, ok := strings.CutPrefix(line, "diff --git ")
		if !ok {
			continue
		}
		if i := strings.LastIndex(rest, " b/"); i >= 0 {
			out = append(out, rest[i+3:])
		}
	}
	return out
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
func mechanical(pr PR) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !conventionalTitle.MatchString(pr.Title) {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the title does not follow Conventional Commits (type(scope): subject)", Severity: "major"})
	}
	files := changedFiles(pr.Diff)
	if strings.TrimSpace(pr.Diff) == "" || len(files) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "mechanical: the diff is empty", Severity: "major"})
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

// passingConclusions are the conclusions GitHub treats as passing a check.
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

// gates reads the CI checks GitHub already ran on the head: every check
// run except the live gate's own, at its newest rerun per app, check suite
// and name. Nothing is run locally. Every name in required must appear as a
// check run of the github-actions app, or that is a blocking finding. A
// check that has not completed, or concluded anything but success, neutral
// or skipped, is a major finding, except that with baseline set a check
// whose newest run of the same app and name on the base also failed is a
// minor finding (the failure was there before this change). Fails closed:
// an incomplete head list, or no checks at all, is a blocking finding.
func gates(pr PR, baseline bool, required []string) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !pr.HeadCheckRunsComplete {
		return append(out, reviewshadow.Finding{Issue: "gates: not every check run on the head was read", Severity: "blocking"})
	}
	head := latestByKey(pr.HeadCheckRuns)
	if len(head) == 0 {
		return append(out, reviewshadow.Finding{Issue: "gates: no CI check ran on the head", Severity: "blocking"})
	}
	present := map[string]bool{}
	for k := range head {
		if k.app == ciApp {
			present[k.name] = true
		}
	}
	if len(required) == 0 {
		out = append(out, reviewshadow.Finding{Issue: "gates: no required CI checks are known", Severity: "blocking"})
	}
	for _, n := range required {
		if !present[n] {
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: required CI check %q did not run on the head", n), Severity: "blocking"})
		}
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
	for _, k := range keys {
		c := head[k]
		switch {
		case c.Status != "completed":
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q has not completed (%s)", k.name, c.Status), Severity: "major"})
		case passingConclusions[c.Conclusion]:
		case baseFails[[2]string{k.app, k.name}]:
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q, as it does on the base", k.name, c.Conclusion), Severity: "minor"})
		default:
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q", k.name, c.Conclusion), Severity: "major"})
		}
	}
	return out
}

// CIChecks reads the check run names a GitHub Actions workflow file
// produces: each job's name, or its id when it has none. PROTOTYPE. It
// refuses a job whose check name it cannot predict (a matrix, or a name
// built from an expression), and a workflow with no jobs.
func CIChecks(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var wf struct {
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Strategy any    `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		return nil, fmt.Errorf("runner: %s: %w", path, err)
	}
	if len(wf.Jobs) == 0 {
		return nil, fmt.Errorf("runner: %s declares no jobs", path)
	}
	var out []string
	for id, j := range wf.Jobs {
		if j.Strategy != nil || strings.Contains(j.Name, "${{") {
			return nil, fmt.Errorf("runner: %s: job %q has a check name that cannot be predicted", path, id)
		}
		name := id
		if j.Name != "" {
			name = j.Name
		}
		if excludedChecks[name] {
			return nil, fmt.Errorf("runner: %s: job %q shares a name with the live gate's checks", path, id)
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}
