package runner

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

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

// excludedChecks are the live gate's own check runs. gates never reads them:
// the local verdict must not lean on the verdict it is compared with.
var excludedChecks = map[string]bool{reviewshadow.CogReviewCheck: true, "review-agent": true}

// passingConclusions are the conclusions GitHub treats as passing a check.
var passingConclusions = map[string]bool{"success": true, "neutral": true, "skipped": true}

// latestByName keeps, for each check name outside excludedChecks, the run
// with the highest id (GitHub ids grow, so that is the newest rerun).
func latestByName(runs []CheckRun) map[string]CheckRun {
	out := map[string]CheckRun{}
	for _, c := range runs {
		if excludedChecks[c.Name] {
			continue
		}
		if cur, ok := out[c.Name]; !ok || c.ID > cur.ID {
			out[c.Name] = c
		}
	}
	return out
}

// gates reads the CI checks GitHub already ran on the head: every check
// run except the live gate's own, at its newest rerun. Nothing is run
// locally. A check that has not completed, or concluded anything but
// success, neutral or skipped, is a major finding, except that with
// baseline set a check whose newest run on the base also failed is a minor
// finding (the failure was there before this change). Fails closed: an
// incomplete head list, or no checks at all, is a blocking finding.
func gates(pr PR, baseline bool) []reviewshadow.Finding {
	out := []reviewshadow.Finding{}
	if !pr.HeadCheckRunsComplete {
		return append(out, reviewshadow.Finding{Issue: "gates: not every check run on the head was read", Severity: "blocking"})
	}
	head := latestByName(pr.HeadCheckRuns)
	if len(head) == 0 {
		return append(out, reviewshadow.Finding{Issue: "gates: no CI check ran on the head", Severity: "blocking"})
	}
	var base map[string]CheckRun
	if baseline && pr.BaseCheckRunsComplete {
		base = latestByName(pr.BaseCheckRuns)
	}
	names := make([]string, 0, len(head))
	for n := range head {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := head[n]
		switch {
		case c.Status != "completed":
			out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q has not completed (%s)", n, c.Status), Severity: "major"})
		case passingConclusions[c.Conclusion]:
		default:
			b, onBase := base[n]
			if onBase && b.Status == "completed" && !passingConclusions[b.Conclusion] {
				out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q, as it does on the base", n, c.Conclusion), Severity: "minor"})
			} else {
				out = append(out, reviewshadow.Finding{Issue: fmt.Sprintf("gates: check %q concluded %q", n, c.Conclusion), Severity: "major"})
			}
		}
	}
	return out
}
