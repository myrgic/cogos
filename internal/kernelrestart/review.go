package kernelrestart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	repoSlug = "myrgic/cogos"
	// RepoURL is the only place a build's source comes from.
	RepoURL = "https://github.com/" + repoSlug + ".git"

	reviewBotLogin = "github-actions[bot]"
	actionsAppID   = 15368 // GitHub Actions, the app that runs the checks

	// ciWorkflow is the workflow whose run on main says that a build's tests
	// passed.
	ciWorkflow = ".github/workflows/ci.yml"

	// maxMerges bounds one deploy. Unauthenticated reads are capped at 60 an
	// hour, a dry run and a real run both check, and each check costs five and
	// three more for each merge under the review gate's proof, or two under
	// the ledger's, four when the review's base is not the merge's first parent
	// (three more when it falls back to the gate's). An old
	// pull request or one with over a hundred reviews costs a read more, so a
	// check that needs those may have to wait.
	maxMerges = 8

	// maxFiles is where GitHub starts to cut a commit's list of files.
	maxFiles = 300
)

// gatePaths is what decides a review: the review gate and CI. On a pull request
// GitHub runs the pull request's own copy of a workflow, so one that edits
// these could write its own approval and checks. The gate never approves such a
// pull request (GATE_PATHS in .github/workflows/pr-review.yml, keep the two the
// same), which makes an approval on one a sign of just that.
var gatePaths = regexp.MustCompile(`^(\.github/|scripts/ci/|\.cog/workflows/|(docs/)?CODEOWNERS$)`)

// ledgerGatePaths is what a record in the review ledger cannot vouch for: all of
// gatePaths, and the code that keeps the ledger, writes it, decides who may
// write it, carries and issues the scope it is written under, decides a
// restart, and builds the kernel. A merge that changes any of it has to go live
// by hand when the ledger is its only proof. It is a backstop, not the guard:
// code anywhere in the kernel's process can reach the same state, which is
// what the review is for (ledger.go).
var ledgerGatePaths = regexp.MustCompile(`^(\.github/|scripts/ci/|\.cog/workflows/|(docs/)?CODEOWNERS$|internal/kernelrestart/|pkg/filelock/|cmd/cogos/|` +
	`(.*/)?(go\.mod|go\.sum|go\.work|go\.work\.sum|GNUmakefile|[Mm]akefile)$|` +
	`internal/engine/(mcp_stage_restart|mcp_stage_review|cli_review_scope|serve_stage_ui_oauth_door|serve_oauth_store|serve_oauth_authorize|` +
	`mcp_stage_keys|stage_key_scope|stage_empty_backend|mcp_tool_sets|mcp_stage_post|mcp_stage_log)[^/]*\.go$|` +
	`internal/engine/(cli|config)(_test)?\.go$)`)

// What the tripwire looks for (addsHiddenCode).
var (
	initPkgRe = regexp.MustCompile(`^internal/(engine|kernelrestart)/[^/]+\.go$`)
	// Files the Go build compiles that are not Go: assembly, cgo's C and the
	// like, and object files.
	nativeRe = regexp.MustCompile(`\.(s|S|sx|c|h|cc|cpp|cxx|hh|hpp|hxx|m|f|F|for|f90|F90|swig|swigcxx|syso)$`)
)

// blockedCommits must never be a deploy's target. They stay in main's history,
// so this is about building them, not about descending from them.
var blockedCommits = map[string]bool{
	"f0889986d6893c1f93c9b2820a95b2448f0e1cd7": true,
	"2fe3f1eb0fd5068337e1e456a810346c2566bfef": true,
	"3d49c5c9f724484f3b51abfc79151a687ac5b5f0": true,
}

// Blocked reports whether commit is on the never-deploy list.
func Blocked(commit string) bool { return blockedCommits[commit] }

var (
	ciJobs   = []string{"lint", "build", "test", "e2e"}
	prChecks = []string{"lint", "build", "test", "e2e", gateCheck}
	// ledgerChecks are the checks a pull request's head needs under the
	// ledger's proof: CI's, without the review gate.
	ledgerChecks = []string{"lint", "build", "test", "e2e"}
)

const gateCheck = "cog-review"

// Refusal is why a commit may not go live. Its text is for the caller.
type Refusal struct {
	Msg string
	// Later says that the same request may pass once checks have finished or
	// GitHub answers again.
	Later bool
}

func (r *Refusal) Error() string { return r.Msg }

func refuse(format string, a ...any) error { return &Refusal{Msg: fmt.Sprintf(format, a...)} }

// GitHub reads the public record of the kernel's repository. It holds no
// credential, so it can only read.
type GitHub struct {
	BaseURL string // default https://api.github.com
	Client  *http.Client
	// Ledger is the kernel's own review ledger, the second proof of review;
	// nil accepts only the review gate's. Its review-proof file says which
	// proofs count (ReviewLedger.Proof).
	Ledger *ReviewLedger
	// LiveGrant reports whether the OAuth grant id is live in the kernel's
	// OAuth store, not revoked or expired; a record of any other grant does
	// not count. Nil: none is live.
	LiveGrant func(id string) bool
	Now       func() time.Time // default time.Now
}

type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Verification struct {
			Verified bool `json:"verified"`
		} `json:"verification"`
	} `json:"commit"`
	Committer struct {
		Login string `json:"login"`
	} `json:"committer"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

type ghFiles struct {
	SHA   string `json:"sha"`
	Files []struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename"`
		Status           string `json:"status"`
		Additions        int    `json:"additions"`
		Patch            string `json:"patch"`
	} `json:"files"`
}

type ghCompare struct {
	Status       string     `json:"status"`
	BaseCommit   ghCommit   `json:"base_commit"`
	MergeBase    ghCommit   `json:"merge_base_commit"`
	TotalCommits int        `json:"total_commits"`
	Commits      []ghCommit `json:"commits"`
}

type ghPull struct {
	Number         int        `json:"number"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Head           struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type ghChecks struct {
	TotalCount int `json:"total_count"`
	CheckRuns  []struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		App        struct {
			ID int64 `json:"id"`
		} `json:"app"`
	} `json:"check_runs"`
}

type ghRuns struct {
	TotalCount   int `json:"total_count"`
	WorkflowRuns []struct {
		ID             int64  `json:"id"`
		Path           string `json:"path"`
		Event          string `json:"event"`
		HeadBranch     string `json:"head_branch"`
		HeadSHA        string `json:"head_sha"`
		Status         string `json:"status"`
		Conclusion     string `json:"conclusion"`
		RunAttempt     int    `json:"run_attempt"`
		HeadRepository struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
	} `json:"workflow_runs"`
}

type ghJobs struct {
	TotalCount int `json:"total_count"`
	Jobs       []struct {
		RunID      int64  `json:"run_id"`
		RunAttempt int    `json:"run_attempt"`
		RunnerID   int64  `json:"runner_id"` // none on a posted check
		HeadSHA    string `json:"head_sha"`
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"jobs"`
}

type ghReview struct {
	User struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
}

// Verify decides whether target may replace the build of live (a commit id,
// possibly short). It needs all of:
//
//   - target is on main, ahead of live, and not blocked
//   - main's CI ran on target itself, and its tests passed in that run
//   - every merge from live to target was made by GitHub from a pull request
//     into main, and is proven reviewed in one of two ways:
//     (a) its last commit passed every required check, its newest verdict from
//     the review gate, on that same commit, is an approval, and the merge did
//     not change the review gate or CI; or
//     (b) the review ledger holds an approval of exactly this repository, pull
//     request and last commit, written under an OAuth grant that is still live
//     (LiveGrant) and still holds the review:record scope; the merge is a
//     merge commit whose second parent is that commit and whose first parent
//     the commit parts from where it parts from the record's base_sha; the
//     commit and main passed CI's checks; and the merge did not change the
//     review gate, CI, the ledger or the restart code (ledgerGatePaths), nor
//     add what the tripwire addsHiddenCode looks for.
//
// The review-proof file beside the ledger (ReviewLedger.Proof, set with
// `cogos review-proof`) says which of the two count; with none, both do.
// Anything Verify cannot read is a refusal, that file and a review ledger that
// does not read back whole included. The ledger's own trust, and how far one
// seat can vouch for itself there, is in ledger.go.
//
// The approval and the checks on a pull request are as good as the record.
// GitHub gives every workflow in the repository the same identity, so whoever
// may push a workflow file to any branch can write them onto a commit. Only the
// repository's settings can close that; branch protection rests on the same
// record. That main's tests ran is read from the runs instead, see testsRan.
func (g *GitHub) Verify(ctx context.Context, live, target string) ([]Merge, error) {
	if !ValidCommit(target) {
		return nil, refuse("the commit must be the full 40-character id")
	}
	if Blocked(target) {
		return nil, refuse("commit %s is on the never-deploy list", target[:7])
	}
	ledger := approvals{gate: true, live: g.LiveGrant}
	proof := ProofBoth
	if g.Ledger != nil {
		var err error
		if proof, err = g.Ledger.Proof(); err != nil {
			return nil, refuse("which proofs of review count cannot be told (%v); nothing goes live until it is set again with review-proof", err)
		}
		ledger.gate = proof != ProofLedger
	}
	var onMain ghCompare
	if err := g.get(ctx, "/compare/"+target+"...refs/heads/main?per_page=1", &onMain); err != nil {
		return nil, err
	}
	if onMain.BaseCommit.SHA != target || (onMain.Status != "ahead" && onMain.Status != "identical") {
		return nil, refuse("commit %s is not on main", target[:7])
	}
	// Without a page asked for, GitHub lists up to 250 commits here, not 30.
	var cmp ghCompare
	if err := g.get(ctx, "/compare/"+live+"..."+target, &cmp); err != nil {
		return nil, err
	}
	base := cmp.BaseCommit.SHA
	if !ValidCommit(base) || !strings.HasPrefix(base, live) {
		return nil, refuse("GitHub does not know the live build's commit %s", live)
	}
	if cmp.Status != "ahead" {
		return nil, refuse("commit %s is not ahead of the live build %s; this only goes forward", target[:7], live)
	}
	if cmp.TotalCommits > len(cmp.Commits) {
		return nil, refuse("too many commits since the live build to check in one go; pick an earlier commit first")
	}
	bySHA := make(map[string]ghCommit, len(cmp.Commits))
	for _, c := range cmp.Commits {
		bySHA[c.SHA] = c
	}
	var line []ghCommit // target and its first parents down to live, newest first
	for sha := target; sha != base; {
		c, ok := bySHA[sha]
		if !ok || len(c.Parents) == 0 {
			return nil, refuse("the live build %s is not on the line of merges that leads to this commit", live)
		}
		delete(bySHA, sha) // each commit once, so a malformed answer cannot loop
		if line = append(line, c); len(line) > maxMerges {
			return nil, refuse("more than %d merges since the live build; pick an earlier commit first", maxMerges)
		}
		sha = c.Parents[0].SHA
	}
	if err := g.testsRan(ctx, target); err != nil {
		return nil, err
	}
	if g.Ledger != nil && proof != ProofGitHub {
		var err error
		if ledger.recs, err = g.Ledger.Records(); err == nil {
			ledger.grants, err = (&ReviewScopes{dir: g.Ledger.dir}).read()
		}
		if err != nil {
			return nil, refuse("no review can be checked: %v", err)
		}
		ledger.now = time.Now()
		if g.Now != nil {
			ledger.now = g.Now()
		}
	}
	var recent []ghPull
	if err := g.get(ctx, "/pulls?state=closed&base=main&sort=updated&direction=desc&per_page=100", &recent); err != nil {
		return nil, err
	}
	merges := make([]Merge, 0, len(line))
	for i := len(line) - 1; i >= 0; i-- {
		pr, err := g.reviewedMerge(ctx, line[i], recent, ledger)
		if err != nil {
			return nil, err
		}
		merges = append(merges, Merge{PR: pr, Commit: line[i].SHA})
	}
	return merges, nil
}

// approvals is what the ledger's proof reads once for all merges.
type approvals struct {
	recs   []ReviewRecord
	grants []ScopeGrant
	now    time.Time
	live   func(string) bool
	gate   bool // the review gate's proof counts too
}

// reviewedMerge returns the pull request c merged, once it is proven reviewed.
func (g *GitHub) reviewedMerge(ctx context.Context, c ghCommit, recent []ghPull, ledger approvals) (int, error) {
	short := c.SHA[:7]
	// GitHub signs the merges it makes itself. A merge made elsewhere and
	// pushed could hold changes that no pull request showed.
	if !c.Commit.Verification.Verified || c.Committer.Login != "web-flow" {
		return 0, refuse("commit %s on main was not merged by GitHub from a pull request", short)
	}
	pr := mergedPull(recent, c.SHA)
	if pr == nil {
		var of []ghPull
		if err := g.get(ctx, "/commits/"+c.SHA+"/pulls", &of); err != nil {
			return 0, err
		}
		if pr = mergedPull(of, c.SHA); pr == nil {
			return 0, refuse("commit %s on main has no merged pull request", short)
		}
	}
	head := pr.Head.SHA
	if !ValidCommit(head) || len(c.Parents) > 2 || (len(c.Parents) == 2 && c.Parents[1].SHA != head) {
		return 0, refuse("PR %d was not merged at its last commit", pr.Number)
	}
	gate := ledger.gate
	if rec := approvalFor(ledger.recs, ledger.grants, ledger.live, repoSlug, pr.Number, head, ledger.now); rec != nil {
		err := g.ledgerProof(ctx, c, pr.Number, rec)
		if err == nil || (gate && g.gateProof(ctx, c.SHA, pr.Number, head) == nil) {
			return pr.Number, nil
		}
		return 0, err // the ledger's reason, since a record was there
	}
	if !gate {
		return 0, refuse("PR %d has no review in the kernel's review ledger that counts now, and only the ledger's proof is on", pr.Number)
	}
	return pr.Number, g.gateProof(ctx, c.SHA, pr.Number, head)
}

// ledgerProof is proof (b) of Verify for merge c of pull request pr.
func (g *GitHub) ledgerProof(ctx context.Context, c ghCommit, pr int, rec *ReviewRecord) error {
	// A squash or a rebase makes a new commit that no review saw.
	if len(c.Parents) != 2 || c.Parents[1].SHA != rec.HeadSHA {
		return refuse("PR %d was not merged with a merge commit, so its reviewed head cannot be tied to main; merge with merge_method=merge", pr)
	}
	// The review saw the head's change from where it parts from base_sha. The
	// merge lands its change from where it parts from main. Unless the two are
	// the same commit, the review did not see what lands: a stacked base hides
	// what it holds, and an old one hides what the head takes out again.
	if p := c.Parents[0].SHA; rec.BaseSHA != p {
		mbs := [2]string{}
		for i, from := range []string{rec.BaseSHA, p} {
			var cmp ghCompare
			if err := g.get(ctx, "/compare/"+from+"..."+rec.HeadSHA+"?per_page=1", &cmp); err != nil {
				return err
			}
			if cmp.BaseCommit.SHA != from || !ValidCommit(cmp.MergeBase.SHA) {
				return refuse("GitHub did not tell where PR %d parts from %s", pr, from[:7])
			}
			mbs[i] = cmp.MergeBase.SHA
		}
		if mbs[0] != mbs[1] {
			return refuse("PR %d was reviewed against %s, which does not show what its merge lands", pr, rec.BaseSHA[:7])
		}
	}
	// Not evidence that tests ran, since any workflow can post these; main's
	// own run on the target is (testsRan).
	if err := g.checksPassed(ctx, rec.HeadSHA, ledgerChecks, fmt.Sprintf("PR %d", pr)); err != nil {
		return err
	}
	return g.leavesTheGateAlone(ctx, c.SHA, pr, ledgerGatePaths, "the review gate, CI or the restart code", true)
}

// gateProof is proof (a) of Verify: the review gate's, as it was before the
// ledger.
func (g *GitHub) gateProof(ctx context.Context, merge string, pr int, head string) error {
	if err := g.checksPassed(ctx, head, prChecks, fmt.Sprintf("PR %d", pr)); err != nil {
		return err
	}
	verdict := ""
	for page := 1; ; page++ {
		var rs []ghReview
		if err := g.get(ctx, fmt.Sprintf("/pulls/%d/reviews?per_page=100&page=%d", pr, page), &rs); err != nil {
			return err
		}
		for _, r := range rs { // oldest first
			if r.User.Login == reviewBotLogin && r.User.Type == "Bot" && r.CommitID == head && r.State != "COMMENTED" {
				verdict = r.State
			}
		}
		if len(rs) < 100 {
			break
		}
		if page == 5 {
			return refuse("PR %d has too many reviews to read", pr)
		}
	}
	if verdict != "APPROVED" {
		return refuse("PR %d has no approval from the review gate on its last commit", pr)
	}
	return g.leavesTheGateAlone(ctx, merge, pr, gatePaths, "the review gate or CI", false)
}

// leavesTheGateAlone looks at what merge changed on main, not at what the pull
// request says it changed. With added set it also refuses what addsHiddenCode
// finds.
func (g *GitHub) leavesTheGateAlone(ctx context.Context, merge string, pr int, paths *regexp.Regexp, what string, added bool) error {
	var got ghFiles
	if err := g.get(ctx, "/commits/"+merge, &got); err != nil {
		return err
	}
	if got.SHA != merge || got.Files == nil || len(got.Files) >= maxFiles {
		return refuse("PR %d changes too many files to check", pr)
	}
	for _, f := range got.Files {
		if paths.MatchString(f.Filename) || paths.MatchString(f.PreviousFilename) {
			return refuse("PR %d changes %s itself, so its review does not count here; it has to go live by hand", pr, what)
		}
	}
	for _, f := range got.Files {
		if why := addsHiddenCode(f.Filename, f.PreviousFilename, f.Status, f.Additions, f.Patch); added && why != "" {
			return refuse("PR %d %s, so its record does not count here; it has to go live by hand", pr, why)
		}
	}
	return nil
}

// addsHiddenCode is a tripwire on one file of a merge, best effort: it names a
// file of a compiled kind other than Go, a go:linkname directive added
// anywhere, an added import "C", a func init added to package engine or
// kernelrestart, a new Go file that does not read as Go source (such as a
// symbolic link), a Go file moved into one of those packages, and a change that
// GitHub does not show in full. Added lines are read without CRs, comments and
// white space, and joined, so func and init on two lines are still found. It
// is a backstop for the review and does not stand in for it: Go has other ways
// to run code at load, such as a package variable's initializer, and other
// files may call exported code.
func addsHiddenCode(name, previous, status string, additions int, patch string) string {
	switch {
	case status == "removed":
		return ""
	case nativeRe.MatchString(name):
		return "adds or changes " + name + ", which the Go build compiles"
	case status == "renamed" && initPkgRe.MatchString(name) && path.Dir(previous) != path.Dir(name):
		return "moves " + name + " into package engine or kernelrestart"
	case patch == "":
		if status == "renamed" && additions == 0 {
			return ""
		}
		return "changes " + name + " in a way that GitHub does not show"
	}
	var added []string
	for _, l := range strings.Split(patch, "\n") {
		if strings.HasPrefix(l, "+") {
			added = append(added, l[1:])
		}
	}
	if len(added) != additions {
		return "changes " + name + " more than GitHub shows"
	}
	if !strings.HasSuffix(name, ".go") {
		return ""
	}
	raw := strings.ReplaceAll(strings.Join(added, "\n"), "\r", "")
	if strings.Contains(raw, "go:linkname") {
		return "adds a go:linkname line to " + name
	}
	// Two readings, so that a string or a comment opened in a line that the
	// patch does not show cannot hide the rest from both.
	code, bare := goTokens(raw, true), goTokens(raw, false)
	switch {
	case strings.Contains(code, `"C"`) || strings.Contains(bare, `"C"`):
		return "adds import \"C\" to " + name
	case initPkgRe.MatchString(name) && (strings.Contains(code, "funcinit(") || strings.Contains(bare, "funcinit(")):
		return "adds a func init to " + name
	case status == "added" && !strings.HasPrefix(code, "package"):
		return "adds " + name + ", which does not read as Go source"
	}
	return ""
}

// goTokens is src without comments and white space. With strings set, string
// and rune literals are kept whole and comment marks inside them count for
// nothing; without it, only block comments are taken out and quotes are not
// read at all.
func goTokens(src string, strs bool) string {
	var b strings.Builder
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			if end := strings.Index(src[i+2:], "*/"); end >= 0 {
				i += end + 3
			} else {
				i = len(src)
			}
		case !strs:
			if c != ' ' && c != '\t' && c != '\n' && c != '\f' && c != '\v' {
				b.WriteByte(c)
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '"' || c == '`' || c == '\'':
			j := i + 1
			for j < len(src) && src[j] != c {
				if src[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			b.WriteString(src[i:min(j+1, len(src))])
			i = j
		case c != ' ' && c != '\t' && c != '\n' && c != '\f' && c != '\v':
			b.WriteByte(c)
		}
	}
	return b.String()
}

func mergedPull(ps []ghPull, sha string) *ghPull {
	for i, p := range ps {
		if p.MergeCommitSHA == sha && p.MergedAt != nil && p.Base.Ref == "main" && p.Base.Repo.FullName == repoSlug {
			return &ps[i]
		}
	}
	return nil
}

// testsRan wants main's own CI to have run on target, with each of ciJobs passed
// in that run. It does not look at the checks on target, since any workflow can
// post a check of any name on any commit. GitHub alone writes down which
// workflow file ran, for which event, and how the run ended. For a push it runs
// the file as it is in the pushed commit, and leavesTheGateAlone keeps changes
// to that file out of what goes live.
//
// GitHub gives a push of a tag called main the same event and branch as a push
// to main. A rerun keeps its run, so main has one run for each commit, and a
// second one is a refusal, not a second chance. What is left: a workflow on any
// branch can ask for the right to delete runs, so whoever may push can remove
// main's run and leave only the tag's. That is the same workflow on the same
// commit, but with a cache that the tag may have filled before.
func (g *GitHub) testsRan(ctx context.Context, target string) error {
	what := "main at " + target[:7]
	var runs ghRuns
	if err := g.get(ctx, "/actions/runs?event=push&branch=main&per_page=100&head_sha="+target, &runs); err != nil {
		return err
	}
	if runs.TotalCount > len(runs.WorkflowRuns) {
		return refuse("%s has too many CI runs to read", what)
	}
	found, at := 0, 0
	for i, r := range runs.WorkflowRuns {
		if r.Path == ciWorkflow && r.Event == "push" && r.HeadBranch == "main" && r.HeadSHA == target && r.HeadRepository.FullName == repoSlug {
			found, at = found+1, i
		}
	}
	switch {
	case found == 0: // it starts some seconds after the merge
		return &Refusal{Msg: "there is no CI run on " + what + " yet", Later: true}
	case found > 1:
		return refuse("there is more than one CI run on %s, so main's own cannot be told", what)
	}
	run := runs.WorkflowRuns[at]
	switch {
	case run.Status != "completed":
		return &Refusal{Msg: "CI on " + what + " has not finished", Later: true}
	case run.Conclusion != "success":
		return refuse("CI did not pass on %s", what)
	}
	var got ghJobs
	// All attempts: of two jobs with one name, "latest" shows only the newer,
	// which can be a posted check.
	if err := g.get(ctx, fmt.Sprintf("/actions/runs/%d/jobs?filter=all&per_page=100", run.ID), &got); err != nil {
		return err
	}
	if got.TotalCount > len(got.Jobs) {
		return refuse("CI on %s has too many jobs to read", what)
	}
	for _, name := range ciJobs {
		seen, passed := 0, true
		for _, j := range got.Jobs {
			// GitHub lists checks that a workflow posted among the jobs. Only
			// a job that ran has a runner.
			if j.Name != name || j.RunnerID == 0 || j.RunID != run.ID || j.RunAttempt != run.RunAttempt || j.HeadSHA != target {
				continue
			}
			seen++
			// A run counts as passed when it skipped a job, so ask each one.
			passed = passed && j.Status == "completed" && j.Conclusion == "success"
		}
		switch {
		case seen != 1:
			return refuse("CI on %s did not run the %s job exactly once", what, name)
		case !passed:
			return refuse("CI on %s did not pass the %s job", what, name)
		}
	}
	return nil
}

// checksPassed wants each named check on sha to have passed. CI runs twice on a
// commit, for the push and for the pull request, and both count. The review
// gate runs again whenever the pull request is touched, also while it is a
// draft, so of its runs only the newest counts.
func (g *GitHub) checksPassed(ctx context.Context, sha string, names []string, what string) error {
	var got ghChecks
	if err := g.get(ctx, "/commits/"+sha+"/check-runs?filter=latest&per_page=100", &got); err != nil {
		return err
	}
	if got.TotalCount > len(got.CheckRuns) {
		return refuse("%s has too many check results to read", what)
	}
	for _, name := range names {
		var newest int64
		finished, passed := true, true
		for _, r := range got.CheckRuns { // the newest of each suite
			if r.Name != name || r.App.ID != actionsAppID || r.HeadSHA != sha {
				continue
			}
			if name == gateCheck {
				if r.ID < newest {
					continue
				}
				finished, passed = true, true
			}
			newest = max(newest, r.ID)
			finished = finished && r.Status == "completed"
			passed = passed && (r.Status != "completed" || r.Conclusion == "success")
		}
		switch {
		case newest == 0:
			return refuse("%s never ran the %s check", what, name)
		case !passed:
			return refuse("%s did not pass the %s check", what, name)
		case !finished:
			return &Refusal{Msg: fmt.Sprintf("the %s check on %s has not finished", name, what), Later: true}
		}
	}
	return nil
}

func (g *GitHub) get(ctx context.Context, path string, out any) error {
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+repoSlug+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cogos-kernel")
	client := http.Client{Timeout: 30 * time.Second}
	if g.Client != nil {
		client = *g.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return &Refusal{Msg: "GitHub could not be reached, so the review could not be checked", Later: true}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusTooManyRequests:
		return &Refusal{Msg: "GitHub's hourly limit is used up, so the review could not be checked", Later: true}
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusUnprocessableEntity:
		return refuse("GitHub does not know this commit")
	default:
		return &Refusal{Msg: fmt.Sprintf("GitHub answered %d, so the review could not be checked", resp.StatusCode), Later: true}
	}
	const maxBody = 32 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err == nil && len(b) > maxBody {
		err = errors.New("answer too large")
	}
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		return &Refusal{Msg: "GitHub's answer could not be read, so the review could not be checked", Later: true}
	}
	return nil
}
