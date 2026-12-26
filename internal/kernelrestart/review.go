package kernelrestart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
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

	// maxMerges bounds one deploy, and maxReads one check. Unauthenticated
	// reads are capped at 60 an hour, and a dry run and the real run after it
	// both check, so one check reads at most half of that. A check costs five
	// reads, and for each merge:
	//   - under the review gate's proof, three: checks, reviews, files;
	//   - under the ledger's, two: checks, files; five when the review's base
	//     is not the merge's first parent (three compares). Where both proofs
	//     count, a merge with a record has the gate's reviews read too,
	//     three or six;
	//   - a read more for a pull request that is not among the hundred last
	//     closed, and one for each hundred reviews past the first.
	// The files are read once for both proofs. So eight merges fit under the
	// gate's proof (29), and three to eight under the ledger's; a check that
	// would read more than maxReads stops, and is refused: pick an earlier
	// commit first.
	maxMerges = 8
	maxReads  = 30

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
// write it, carries and issues the scope it is written under (the OAuth store,
// its tokens, clients, consent and grants, the node's root grant), lists the
// stage tools, issues seat keys (the IRC and stage UI ones), sets or checks
// who a caller is at the stage UI's doors (native doors, connector, guard),
// finds the workspace whose OAuth store a restart reads (cli_maintenance),
// decides a restart, and builds the kernel, .gitattributes at any depth
// included, since it changes what a checkout writes, and the providers'
// registration that cmd/cogos's load calls (internal/providers/all), which
// sets engine's hooks. mcp_server.go, which declares the restart hook that
// mcp_stage_restart.go fills, is not in it: most changes to the server touch
// it. It could fill the hook too, which
// changes the dry run and who may ask for a restart, never what the updater
// checks again. A merge that changes any of it has to go live by hand when the
// ledger is its only proof, as GitHub lists its files and as the merge itself
// shows them (content.go). It is a backstop, not the guard:
// code anywhere in the kernel's process can reach the same state, which is
// what the review is for (ledger.go).
var ledgerGatePaths = regexp.MustCompile(`^(\.github/|scripts/ci/|\.cog/workflows/|(docs/)?CODEOWNERS$|internal/kernelrestart/|pkg/filelock/|cmd/cogos/|internal/providers/all/|` +
	`(.*/)?(go\.mod|go\.sum|go\.work|go\.work\.sum|GNUmakefile|[Mm]akefile|\.gitattributes)$|(.*/)?vendor/|` +
	`internal/engine/(mcp_stage_restart|mcp_stage_review|cli_review_scope|serve_stage_ui_oauth_door|serve_oauth|serve_grant_auth|serve_identity_grants|` +
	`mcp_stage_keys|stage_key_scope|stage_empty_backend|mcp_tool_sets|mcp_stage_post|mcp_stage_log|mcp_stage_tools|cli_maintenance|` +
	`boot_node_root_grant|serve_stage_irc_keys|serve_stage_ui_keys|serve_stage_ui_native_doors|serve_stage_ui_connector|serve_stage_ui_guard)[^/]*\.go$|` +
	`internal/engine/(cli|config)(_test)?\.go$)`)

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

// Verify decides whether target may replace the build of live, both full
// commit ids. It needs all of:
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
//     merge commit whose second parent is that commit; the record's base_sha
//     is on main before the merge, and the commit parts from the merge's first
//     parent where it parts from base_sha; the commit and main passed CI's
//     checks; and the merge did not change the review gate, CI, the ledger or
//     the restart code (ledgerGatePaths). Such a merge comes back with Ledger
//     set, and the build checks what it changes on its sources (content.go).
//
// The review-proof file beside the ledger (ReviewLedger.Proof, set with
// `cogos review-proof`) says which of the two count; with none, both do. Where
// both count, (b) does not carry a merge whose newest verdict from the review
// gate on its last commit asks for changes.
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
	// The live build by its full id: GitHub reads a short one as a branch or a
	// tag of that name first, which anyone who may push can make.
	if !ValidCommit(live) {
		return nil, refuse("the live build must be named by its full commit")
	}
	if Blocked(target) {
		return nil, refuse("commit %s is on the never-deploy list", target[:7])
	}
	ctx = context.WithValue(ctx, readsKey{}, new(int))
	ledger := approvals{gate: true, live: g.LiveGrant}
	proof := ProofBoth
	switch {
	case g.Ledger == nil:
	case g.Ledger.absent():
		// A host that has never restarted, or kept a review, has no
		// directory beside the builds: the review gate's proof alone, as
		// before the ledger.
		proof = ProofGitHub
		ledger.gate = true
	default:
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
	if base != live {
		return nil, refuse("GitHub does not know the live build's commit %s", live[:7])
	}
	if cmp.Status != "ahead" {
		return nil, refuse("commit %s is not ahead of the live build %s; this only goes forward", target[:7], live[:7])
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
			return nil, refuse("the live build %s is not on the line of merges that leads to this commit", live[:7])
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
			ledger.grants, err = readScopes(g.Ledger.dir)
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
		pr, byLedger, err := g.reviewedMerge(ctx, line[i], recent, ledger)
		if err != nil {
			return nil, err
		}
		merges = append(merges, Merge{PR: pr, Commit: line[i].SHA, Ledger: byLedger})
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

// reviewedMerge returns the pull request c merged, once it is proven reviewed,
// and whether the ledger's proof is what proves it.
func (g *GitHub) reviewedMerge(ctx context.Context, c ghCommit, recent []ghPull, ledger approvals) (int, bool, error) {
	short := c.SHA[:7]
	// GitHub signs the merges it makes itself. A merge made elsewhere and
	// pushed could hold changes that no pull request showed.
	if !c.Commit.Verification.Verified || c.Committer.Login != "web-flow" {
		return 0, false, refuse("commit %s on main was not merged by GitHub from a pull request", short)
	}
	pr := mergedPull(recent, c.SHA)
	if pr == nil {
		var of []ghPull
		if err := g.get(ctx, "/commits/"+c.SHA+"/pulls", &of); err != nil {
			return 0, false, err
		}
		if pr = mergedPull(of, c.SHA); pr == nil {
			return 0, false, refuse("commit %s on main has no merged pull request", short)
		}
	}
	head := pr.Head.SHA
	if !ValidCommit(head) || len(c.Parents) > 2 || (len(c.Parents) == 2 && c.Parents[1].SHA != head) {
		return 0, false, refuse("PR %d was not merged at its last commit", pr.Number)
	}
	rec := approvalFor(ledger.recs, ledger.grants, ledger.live, repoSlug, pr.Number, head, ledger.now)
	if rec == nil && !ledger.gate {
		return 0, false, refuse("PR %d has no review in the kernel's review ledger that counts now, and only the ledger's proof is on", pr.Number)
	}
	// Both proofs read the same checks on the head, and the same files of the
	// merge, so each is read once.
	checks, err := g.readChecks(ctx, head, fmt.Sprintf("PR %d", pr.Number))
	if err != nil {
		return 0, false, err
	}
	files, gate := &mergeFiles{sha: c.SHA}, &gateVerdict{}
	// The review gate's proof, where it counts, is taken as it always was, and
	// then the ledger's content check is not run. The ledger's proof is for a
	// merge that the gate does not vouch for.
	var gateErr error
	if ledger.gate {
		if gateErr = g.gateProof(ctx, files, gate, pr.Number, head, checks); gateErr == nil {
			return pr.Number, false, nil
		}
	}
	if rec == nil {
		return 0, false, gateErr
	}
	// Where the gate's proof counts too, a record does not overrule it: its
	// newest verdict on the head, if that asks for changes, stands.
	if ledger.gate {
		v, err := g.verdictOn(ctx, gate, pr.Number, head)
		if err != nil {
			return 0, false, err
		}
		if v == "CHANGES_REQUESTED" {
			return 0, false, refuse("PR %d has changes asked for by the review gate on its last commit, which a review ledger record does not overrule", pr.Number)
		}
	}
	if err := g.ledgerProof(ctx, c, files, pr.Number, rec, checks); err != nil {
		return 0, false, err // the ledger's reason, since a record was there
	}
	return pr.Number, true, nil
}

// ledgerProof is proof (b) of Verify for merge c of pull request pr.
func (g *GitHub) ledgerProof(ctx context.Context, c ghCommit, files *mergeFiles, pr int, rec *ReviewRecord, checks ghChecks) error {
	// A squash or a rebase makes a new commit that no review saw.
	if len(c.Parents) != 2 || c.Parents[1].SHA != rec.HeadSHA {
		return refuse("PR %d was not merged with a merge commit, so its reviewed head cannot be tied to main; merge with merge_method=merge", pr)
	}
	// The review saw the head's change from where it parts from base_sha. The
	// merge lands its change from where it parts from main. Unless the two are
	// the same commit, the review did not see what lands: a stacked base hides
	// what it holds, and an old one hides what the head takes out again.
	if p := c.Parents[0].SHA; rec.BaseSHA != p {
		var onMain ghCompare
		if err := g.get(ctx, "/compare/"+rec.BaseSHA+"..."+p+"?per_page=1", &onMain); err != nil {
			return err
		}
		if onMain.BaseCommit.SHA != rec.BaseSHA || onMain.Status != "ahead" {
			return refuse("PR %d was reviewed against %s, which is not on main before its merge", pr, rec.BaseSHA[:7])
		}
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
	if err := checksIn(checks, rec.HeadSHA, ledgerChecks, fmt.Sprintf("PR %d", pr)); err != nil {
		return err
	}
	return g.leavesTheGateAlone(ctx, files, pr, ledgerGatePaths, "the review gate, CI or the restart code")
}

// gateProof is proof (a) of Verify: the review gate's, as it was before the
// ledger.
func (g *GitHub) gateProof(ctx context.Context, files *mergeFiles, gate *gateVerdict, pr int, head string, checks ghChecks) error {
	if err := checksIn(checks, head, prChecks, fmt.Sprintf("PR %d", pr)); err != nil {
		return err
	}
	verdict, err := g.verdictOn(ctx, gate, pr, head)
	if err != nil {
		return err
	}
	if verdict != "APPROVED" {
		return refuse("PR %d has no approval from the review gate on its last commit", pr)
	}
	return g.leavesTheGateAlone(ctx, files, pr, gatePaths, "the review gate or CI")
}

// gateVerdict is the review gate's newest verdict on a head, read once.
type gateVerdict struct {
	read  bool
	state string // "" for none
}

// verdictOn is the state of the review gate's newest review of head on pr that
// is not a comment.
func (g *GitHub) verdictOn(ctx context.Context, v *gateVerdict, pr int, head string) (string, error) {
	if v.read {
		return v.state, nil
	}
	verdict := ""
	for page := 1; ; page++ {
		var rs []ghReview
		if err := g.get(ctx, fmt.Sprintf("/pulls/%d/reviews?per_page=100&page=%d", pr, page), &rs); err != nil {
			return "", err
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
			return "", refuse("PR %d has too many reviews to read", pr)
		}
	}
	v.read, v.state = true, verdict
	return verdict, nil
}

// mergeFiles is what a merge changed on main, read once for both proofs.
type mergeFiles struct {
	sha  string
	read bool
	got  ghFiles
}

// leavesTheGateAlone looks at what the merge changed on main, not at what the
// pull request says it changed.
func (g *GitHub) leavesTheGateAlone(ctx context.Context, files *mergeFiles, pr int, paths *regexp.Regexp, what string) error {
	if !files.read {
		if err := g.get(ctx, "/commits/"+files.sha, &files.got); err != nil {
			return err
		}
		files.read = true
	}
	got := files.got
	if got.SHA != files.sha || got.Files == nil || len(got.Files) >= maxFiles {
		return refuse("PR %d changes too many files to check", pr)
	}
	for _, f := range got.Files {
		if paths.MatchString(f.Filename) || paths.MatchString(f.PreviousFilename) {
			return refuse("PR %d changes %s itself, so its review does not count here; it has to go live by hand", pr, what)
		}
	}
	return nil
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

// readChecks reads the latest check results on sha, all of them or none.
func (g *GitHub) readChecks(ctx context.Context, sha, what string) (ghChecks, error) {
	var got ghChecks
	if err := g.get(ctx, "/commits/"+sha+"/check-runs?filter=latest&per_page=100", &got); err != nil {
		return ghChecks{}, err
	}
	if got.TotalCount > len(got.CheckRuns) {
		return ghChecks{}, refuse("%s has too many check results to read", what)
	}
	return got, nil
}

// checksIn wants each named check on sha, in results that readChecks read, to
// have passed. CI runs twice on a commit, for the push and for the pull
// request, and both count. The review gate runs again whenever the pull request
// is touched, also while it is a draft, so of its runs only the newest counts.
func checksIn(got ghChecks, sha string, names []string, what string) error {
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

// readsKey holds, in a check's context, how many reads it has made.
type readsKey struct{}

func (g *GitHub) get(ctx context.Context, path string, out any) error {
	if n, ok := ctx.Value(readsKey{}).(*int); ok {
		if *n++; *n > maxReads {
			return refuse("checking this commit takes more of GitHub's hourly reads than one check may use; pick an earlier commit first")
		}
	}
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
