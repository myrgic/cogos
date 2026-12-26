package kernelrestart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

func sha(c byte) string { return strings.Repeat(string(c), 40) }

var (
	shaLive, shaM1, shaM2, shaH1, shaH2 = sha('a'), sha('b'), sha('c'), sha('1'), sha('2')
)

type obj = map[string]any

// record is a small public record of the repository: two merges, m1 (PR 1, a
// merge commit) and m2 (PR 2, squashed), on top of the live commit.
type record struct {
	status     string // of compare live...target
	onMain     string // of compare target...main
	total      int
	commits    map[string]obj
	order      []string
	pulls      []obj
	checks     map[string][]obj
	runs       []obj
	jobs       []obj // of the last CI run
	reviews    map[int][]obj
	files      map[string][]obj // what a merge changed on main
	fail       map[string]int   // path fragment -> status code
	calls      []string
	moreChecks int // these are listed in total_count only
	moreRuns   int
	moreJobs   int
	mergeBase  map[string]string // "X...Y" -> where Y parts from X; "echo" -> the base GitHub names
	compared   map[string]string // "X...Y" -> its status: ahead, behind or diverged
}

func check(id int, name, headSHA, conclusion string) obj {
	return obj{"id": id, "name": name, "head_sha": headSHA, "status": "completed", "conclusion": conclusion, "app": obj{"id": actionsAppID}}
}

func allChecks(headSHA string) (out []obj) {
	for i, n := range prChecks {
		out = append(out, check(100+i, n, headSHA, "success"))
	}
	return out
}

const ciRun = 7001

func ghRun(id int, path, headSHA, conclusion string) obj {
	return obj{"id": id, "path": path, "event": "push", "head_branch": "main", "head_sha": headSHA, "status": "completed",
		"conclusion": conclusion, "run_attempt": 1, "head_repository": obj{"full_name": repoSlug}}
}

func job(name, conclusion string) obj {
	return obj{"run_id": ciRun, "run_attempt": 1, "runner_id": 1000, "head_sha": shaM2, "name": name, "status": "completed", "conclusion": conclusion}
}

// postedJob is how GitHub lists a check that a workflow posted, among the jobs. A
// job that was skipped has no runner either.
func postedJob(name, conclusion string) obj {
	j := job(name, conclusion)
	j["runner_id"] = nil
	return j
}

func review(login, typ, state, commit string) obj {
	return obj{"user": obj{"login": login, "type": typ}, "state": state, "commit_id": commit}
}

func approval(commit string) obj { return review(reviewBotLogin, "Bot", "APPROVED", commit) }

func commit(s string, parents ...string) obj {
	var ps []obj
	for _, p := range parents {
		ps = append(ps, obj{"sha": p})
	}
	return obj{"sha": s, "parents": ps, "committer": obj{"login": "web-flow"}, "commit": obj{"verification": obj{"verified": true}}}
}

func pull(n int, merge, head string) obj {
	return obj{"number": n, "merged_at": "2026-12-25T10:00:00Z", "merge_commit_sha": merge, "head": obj{"sha": head},
		"base": obj{"ref": "main", "repo": obj{"full_name": repoSlug}}}
}

func goodRecord() *record {
	return &record{
		status: "ahead", onMain: "ahead",
		commits: map[string]obj{shaH1: commit(shaH1, shaLive), shaM1: commit(shaM1, shaLive, shaH1), shaM2: commit(shaM2, shaM1)},
		order:   []string{shaH1, shaM1, shaM2},
		pulls:   []obj{pull(2, shaM2, shaH2), pull(1, shaM1, shaH1)},
		checks:  map[string][]obj{shaH1: allChecks(shaH1), shaH2: allChecks(shaH2)},
		runs:    []obj{ghRun(7002, ".github/workflows/doctor.yml", shaM2, "success"), ghRun(ciRun, ciWorkflow, shaM2, "success")},
		jobs:    []obj{job("lint", "success"), job("build", "success"), job("test", "success"), job("e2e", "success"), job("changelog", "skipped")},
		reviews: map[int][]obj{1: {approval(shaH1)}, 2: {approval(shaH2)}},
		files:   map[string][]obj{shaM1: {changed("a.go", "+y")}, shaM2: {changed("docs/b.md", "+y")}},
		fail:    map[string]int{},
	}
}

// changed is a file of a merge as GitHub lists it, with its patch.
func changed(name string, added ...string) obj {
	return obj{"filename": name, "status": "modified", "additions": len(added), "patch": "@@ -1 +1 @@\n-x\n" + strings.Join(added, "\n")}
}

func (r *record) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := strings.TrimPrefix(req.URL.Path, "/repos/"+repoSlug)
	r.calls = append(r.calls, path)
	if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	for frag, code := range r.fail {
		if strings.Contains(path, frag) {
			w.Header().Set("Location", "https://example.invalid/")
			w.WriteHeader(code)
			return
		}
	}
	var out any
	var n int
	var s string
	switch {
	case strings.HasSuffix(path, "...refs/heads/main"):
		out = obj{"status": r.onMain, "base_commit": obj{"sha": path[len("/compare/") : len("/compare/")+40]}, "commits": []obj{}}
	case strings.HasPrefix(path, "/compare/") && r.compared[path[9:]] != "":
		out = obj{"status": r.compared[path[9:]], "base_commit": obj{"sha": path[9:49]}}
	case strings.HasPrefix(path, "/compare/") && r.mergeBase[path[9:]] != "":
		echo := path[9:49]
		if r.mergeBase["echo"] != "" {
			echo = r.mergeBase["echo"]
		}
		out = obj{"status": "diverged", "base_commit": obj{"sha": echo}, "merge_base_commit": obj{"sha": r.mergeBase[path[9:]]}}
	case strings.HasPrefix(path, "/compare/"):
		cs := []obj{}
		for _, c := range r.order {
			cs = append(cs, r.commits[c])
		}
		out = obj{"status": r.status, "base_commit": obj{"sha": shaLive}, "total_commits": len(cs) + r.total, "commits": cs}
	case path == "/pulls":
		out = r.pulls
	case scan(path, "/pulls/%d/reviews", &n):
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		rs := r.reviews[n]
		out = append([]obj{}, rs[min(len(rs), 100*(page-1)):min(len(rs), 100*page)]...)
	case path == "/actions/runs" && req.URL.RawQuery == "event=push&branch=main&per_page=100&head_sha="+shaM2:
		out = obj{"total_count": len(r.runs) + r.moreRuns, "workflow_runs": r.runs}
	case path == fmt.Sprintf("/actions/runs/%d/jobs", ciRun) && req.URL.RawQuery == "filter=all&per_page=100":
		out = obj{"total_count": len(r.jobs) + r.moreJobs, "jobs": r.jobs}
	case strings.HasSuffix(path, "/check-runs"):
		s = path[len("/commits/") : len("/commits/")+40]
		out = obj{"total_count": len(r.checks[s]) + r.moreChecks, "check_runs": r.checks[s]}
	case strings.HasSuffix(path, "/pulls"):
		out = []obj{}
	case r.files[strings.TrimPrefix(path, "/commits/")] != nil:
		s = strings.TrimPrefix(path, "/commits/")
		out = obj{"sha": s, "files": r.files[s]}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func scan(s, format string, a ...any) bool {
	n, err := fmt.Sscanf(s, format, a...)
	return err == nil && n == len(a)
}

func (r *record) verify(t *testing.T, target string) ([]Merge, error) {
	t.Helper()
	srv := httptest.NewServer(r)
	defer srv.Close()
	return (&GitHub{BaseURL: srv.URL}).Verify(context.Background(), shaLive, target)
}

// The live build is named by its full commit, and GitHub must answer for that
// commit: a short name could be read as a branch or a tag of that name.
func TestVerify_LiveByFullCommit(t *testing.T) {
	srv := httptest.NewServer(goodRecord())
	defer srv.Close()
	g := &GitHub{BaseURL: srv.URL}
	for live, want := range map[string]string{
		shaLive[:7]: "the live build must be named by its full commit",
		sha('9'):    "GitHub does not know the live build's commit 9999999", // GitHub names shaLive
		// A name that shares its first seven characters is not the commit.
		shaLive[:7] + strings.Repeat("b", 33): "GitHub does not know the live build's commit aaaaaaa",
		shaLive[:39] + "b":                    "GitHub does not know the live build's commit aaaaaaa",
	} {
		if _, err := g.Verify(context.Background(), live, shaM2); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", live[:7], err, want)
		}
	}
}

func TestVerify_AcceptsReviewedMerges(t *testing.T) {
	r := goodRecord()
	got, err := r.verify(t, shaM2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Merge{PR: 1, Commit: shaM1}) || got[1] != (Merge{PR: 2, Commit: shaM2}) {
		t.Errorf("merges = %v", got)
	}
	if want := 5 + 3*2; len(r.calls) != want {
		t.Errorf("%d reads, want %d: the hourly limit is 60", len(r.calls), want)
	}
}

func TestVerify_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(r *record)
		want   string
		later  bool
	}{
		"no review": {func(r *record) { r.reviews[1] = nil }, "PR 1 has no approval", false},
		"changes requested after": {func(r *record) {
			r.reviews[2] = append(r.reviews[2], review(reviewBotLogin, "Bot", "CHANGES_REQUESTED", shaH2))
		}, "PR 2 has no approval", false},
		"approval dismissed":          {func(r *record) { r.reviews[2] = []obj{review(reviewBotLogin, "Bot", "DISMISSED", shaH2)} }, "PR 2 has no approval", false},
		"approval of an older commit": {func(r *record) { r.reviews[2] = []obj{approval(shaH1)} }, "PR 2 has no approval", false},
		"approval by a person":        {func(r *record) { r.reviews[2] = []obj{review("someone", "User", "APPROVED", shaH2)} }, "PR 2 has no approval", false},
		"approval by another bot":     {func(r *record) { r.reviews[2] = []obj{review("other[bot]", "Bot", "APPROVED", shaH2)} }, "PR 2 has no approval", false},
		"approval by a user so named": {func(r *record) { r.reviews[2] = []obj{review(reviewBotLogin, "User", "APPROVED", shaH2)} }, "PR 2 has no approval", false},
		"review check failed":         {func(r *record) { r.checks[shaH1][4]["conclusion"] = "failure" }, "PR 1 did not pass the cog-review check", false},
		"review check skipped":        {func(r *record) { r.checks[shaH1][4]["conclusion"] = "skipped" }, "PR 1 did not pass the cog-review check", false},
		"check missing":               {func(r *record) { r.checks[shaH2] = r.checks[shaH2][1:] }, "PR 2 never ran the lint check", false},
		"check from another app":      {func(r *record) { r.checks[shaH2][0]["app"] = obj{"id": 1} }, "PR 2 never ran the lint check", false},
		"check rerun and failed": {func(r *record) {
			r.checks[shaH2] = append([]obj{check(999, "test", shaH2, "failure")}, r.checks[shaH2]...)
		}, "PR 2 did not pass the test check", false},
		"check failed for the push, passed for the PR": {func(r *record) {
			r.checks[shaH2] = append([]obj{check(5, "test", shaH2, "failure")}, r.checks[shaH2]...)
		}, "PR 2 did not pass the test check", false},
		"check of another commit": {func(r *record) { r.checks[shaH2][0]["head_sha"] = shaH1 }, "PR 2 never ran the lint check", false},
		"a commented review is no approval": {func(r *record) {
			r.reviews[2] = []obj{review(reviewBotLogin, "Bot", "COMMENTED", shaH2)}
		}, "PR 2 has no approval", false},
		"changes requested on the second page": {func(r *record) {
			for len(r.reviews[2]) < 100 {
				r.reviews[2] = append(r.reviews[2], review("someone", "User", "COMMENTED", shaH2))
			}
			r.reviews[2] = append(r.reviews[2], review(reviewBotLogin, "Bot", "CHANGES_REQUESTED", shaH2))
		}, "PR 2 has no approval", false},
		"changes a workflow":    {func(r *record) { r.files[shaM1] = append(r.files[shaM1], obj{"filename": ".github/workflows/x.yml"}) }, "PR 1 changes the review gate", false},
		"changes a gate script": {func(r *record) { r.files[shaM2] = []obj{{"filename": "scripts/ci/review-gate.lock"}} }, "PR 2 changes the review gate", false},
		"moves a workflow away": {func(r *record) {
			r.files[shaM2] = []obj{{"filename": "old.yml", "previous_filename": ".github/workflows/ci.yml"}}
		}, "PR 2 changes the review gate", false},
		"changes the code owners": {func(r *record) { r.files[shaM2] = []obj{{"filename": "docs/CODEOWNERS"}} }, "PR 2 changes the review gate", false},
		"files not told":          {func(r *record) { delete(r.files, shaM1) }, "does not know this commit", false},
		"files cut off": {func(r *record) {
			for len(r.files[shaM1]) < maxFiles {
				r.files[shaM1] = append(r.files[shaM1], obj{"filename": "a.go"})
			}
		}, "PR 1 changes too many files", false},
		"checks posted on main, but CI never ran": {func(r *record) {
			r.checks[shaM2] = allChecks(shaM2)
			r.runs = nil
		}, "no CI run on main at ccccccc yet", true},
		"another workflow ran the tests": {func(r *record) { r.runs[1]["path"] = ".github/workflows/ci.yaml" }, "no CI run on main at ccccccc yet", true},
		"CI ran, but not for a push":     {func(r *record) { r.runs[1]["event"] = "workflow_dispatch" }, "no CI run on main at ccccccc yet", true},
		"CI ran on another branch":       {func(r *record) { r.runs[1]["head_branch"] = "main2" }, "no CI run on main at ccccccc yet", true},
		"CI ran on another commit":       {func(r *record) { r.runs[1]["head_sha"] = shaH2 }, "no CI run on main at ccccccc yet", true},
		"CI ran in a fork":               {func(r *record) { r.runs[1]["head_repository"] = obj{"full_name": "someone/cogos"} }, "no CI run on main at ccccccc yet", true},
		"CI failed":                      {func(r *record) { r.runs[1]["conclusion"] = "failure" }, "CI did not pass on main", false},
		"CI cancelled":                   {func(r *record) { r.runs[1]["conclusion"] = "cancelled" }, "CI did not pass on main", false},
		"CI still running":               {func(r *record) { r.runs[1]["status"] = "in_progress"; r.runs[1]["conclusion"] = nil }, "CI on main at ccccccc has not finished", true},
		"a tag called main passed after main failed": {func(r *record) {
			r.runs = append(r.runs, ghRun(ciRun-1, ciWorkflow, shaM2, "failure"))
		}, "more than one CI run on main", false},
		"a tag called main failed":         {func(r *record) { r.runs = append(r.runs, ghRun(ciRun+9, ciWorkflow, shaM2, "failure")) }, "more than one CI run on main", false},
		"a job is only a posted check":     {func(r *record) { r.jobs[2] = postedJob("test", "success") }, "did not run the test job exactly once", false},
		"CI passed, one job failed":        {func(r *record) { r.jobs[2]["conclusion"] = "failure" }, "did not pass the test job", false},
		"CI passed, one job skipped":       {func(r *record) { r.jobs[2] = postedJob("test", "skipped") }, "did not run the test job exactly once", false},
		"CI passed, one job still running": {func(r *record) { r.jobs[2]["status"] = "in_progress" }, "did not pass the test job", false},
		"CI passed, one job missing":       {func(r *record) { r.jobs = r.jobs[1:] }, "did not run the lint job exactly once", false},
		"CI passed, one job there twice":   {func(r *record) { r.jobs = append(r.jobs, job("e2e", "success")) }, "did not run the e2e job exactly once", false},
		"a job of another run":             {func(r *record) { r.jobs[1]["run_id"] = 7002 }, "did not run the build job exactly once", false},
		"a job of an earlier attempt":      {func(r *record) { r.runs[1]["run_attempt"] = 2 }, "did not run the lint job exactly once", false},
		"a job of another commit":          {func(r *record) { r.jobs[1]["head_sha"] = shaH2 }, "did not run the build job exactly once", false},
		"runs left out of the answer":      {func(r *record) { r.moreRuns = 1 }, "too many CI runs", false},
		"jobs left out of the answer":      {func(r *record) { r.moreJobs = 1 }, "too many jobs", false},
		"runs cannot be read":              {func(r *record) { r.fail["/actions/runs"] = 500 }, "GitHub answered 500", true},
		"jobs cannot be read":              {func(r *record) { r.fail["/jobs"] = 500 }, "GitHub answered 500", true},
		"PR merged at an older commit":     {func(r *record) { r.commits[shaM1] = commit(shaM1, shaLive, shaH2) }, "PR 1 was not merged at its last commit", false},
		"pushed to main without a PR":      {func(r *record) { r.pulls = r.pulls[1:] }, "has no merged pull request", false},
		"PR into another branch":           {func(r *record) { r.pulls[0]["base"].(obj)["ref"] = "dev" }, "has no merged pull request", false},
		"PR closed, not merged":            {func(r *record) { r.pulls[0]["merged_at"] = nil }, "has no merged pull request", false},
		"merged outside GitHub":            {func(r *record) { r.commits[shaM1]["committer"] = obj{"login": "someone"} }, "not merged by GitHub", false},
		"unsigned merge":                   {func(r *record) { r.commits[shaM1]["commit"] = obj{"verification": obj{"verified": false}} }, "not merged by GitHub", false},
		"not on main":                      {func(r *record) { r.onMain = "diverged" }, "is not on main", false},
		"older than live":                  {func(r *record) { r.status = "behind" }, "only goes forward", false},
		"same as live":                     {func(r *record) { r.status = "identical" }, "only goes forward", false},
		"live is on a side branch":         {func(r *record) { delete(r.commits, shaM1); r.order = []string{shaH1, shaM2} }, "not on the line of merges", false},
		"a loop in the answer":             {func(r *record) { r.commits[shaM1] = commit(shaM1, shaM2) }, "not on the line of merges", false},
		"checks left out of the answer":    {func(r *record) { r.moreChecks = 1 }, "too many check results", false},
		"commits left out of the answer":   {func(r *record) { r.total = 1 }, "too many commits", false},
		"GitHub down":                      {func(r *record) { r.fail["/reviews"] = 502 }, "GitHub answered 502", true},
		"limit used up":                    {func(r *record) { r.fail["/check-runs"] = 403 }, "hourly limit", true},
		"sent elsewhere":                   {func(r *record) { r.fail["/pulls"] = 302 }, "GitHub answered 302", true},
		"unknown commit":                   {func(r *record) { r.fail["/compare"] = 404 }, "does not know this commit", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := goodRecord()
			tc.change(r)
			got, err := r.verify(t, shaM2)
			var ref *Refusal
			if !errors.As(err, &ref) || got != nil {
				t.Fatalf("got %v, %v; want a refusal", got, err)
			}
			if !strings.Contains(ref.Msg, tc.want) || ref.Later != tc.later {
				t.Errorf("refusal %q (later %v), want %q (later %v)", ref.Msg, ref.Later, tc.want, tc.later)
			}
		})
	}
}

func TestVerify_ReviewCheckRerunAfterDraft(t *testing.T) {
	r := goodRecord()
	// A draft skips the review; the run once it is ready has a higher id.
	r.checks[shaH2] = append([]obj{check(5, "cog-review", shaH2, "skipped")}, r.checks[shaH2]...)
	if _, err := r.verify(t, shaM2); err != nil {
		t.Fatal(err)
	}
	// A comment after the approval does not take it back.
	r.reviews[2] = append(r.reviews[2], review(reviewBotLogin, "Bot", "COMMENTED", shaH2))
	if _, err := r.verify(t, shaM2); err != nil {
		t.Fatal(err)
	}
}

func TestVerify_CIPassedOnARerun(t *testing.T) {
	r := goodRecord()
	// The first attempt failed one job. A rerun lists every job again.
	r.runs[1]["run_attempt"] = 2
	for _, j := range r.jobs {
		again := maps.Clone(j)
		again["run_attempt"] = 2
		r.jobs = append(r.jobs, again)
	}
	r.jobs[2]["conclusion"] = "failure"
	if _, err := r.verify(t, shaM2); err != nil {
		t.Fatal(err)
	}
}

// What a workflow posted neither helps nor harms, on the commit or in the run.
func TestVerify_PostedChecksOnMainDoNotCount(t *testing.T) {
	r := goodRecord()
	r.checks[shaM2] = []obj{check(9, "test", shaM2, "failure")}
	r.jobs = append(r.jobs, postedJob("test", "failure"), postedJob("lint", "success"))
	if _, err := r.verify(t, shaM2); err != nil {
		t.Fatal(err)
	}
}

// A dry run and a real run of the most merges have to fit in one hour's reads.
func TestVerify_ReadsFitTheHourlyLimit(t *testing.T) {
	if n := 2 * (5 + 3*maxMerges); n > 60 {
		t.Errorf("%d reads in one hour, GitHub allows 60", n)
	}
}

// What testsRan asks for has to be what CI is called there.
func TestCIJobsAreInTheWorkflow(t *testing.T) {
	b, err := os.ReadFile("../../" + ciWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range ciJobs {
		if !strings.Contains(string(b), "\n  "+name+":\n") {
			t.Errorf("%s has no %s job", ciWorkflow, name)
		}
	}
}

// The list here has to stay the review gate's own.
func TestGatePathsMatchTheReviewGate(t *testing.T) {
	b, err := os.ReadFile("../../.github/workflows/pr-review.yml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "GATE_PATHS='" + gatePaths.String() + "'"; !strings.Contains(string(b), want) {
		t.Errorf("the workflow does not say %s", want)
	}
}

func TestVerify_TooManyMerges(t *testing.T) {
	r := goodRecord()
	r.order = nil
	prev := shaLive
	var last string
	for i := 0; i <= maxMerges; i++ {
		last = fmt.Sprintf("%040x", 0xf000+i)
		r.commits[last] = commit(last, prev)
		r.order = append(r.order, last)
		prev = last
	}
	if _, err := r.verify(t, last); err == nil || !strings.Contains(err.Error(), "pick an earlier commit") {
		t.Fatal(err)
	}
}

func TestVerify_BlockedAndMalformedNeverReachGitHub(t *testing.T) {
	r := goodRecord()
	for _, c := range []string{
		"f0889986d6893c1f93c9b2820a95b2448f0e1cd7", "2fe3f1eb0fd5068337e1e456a810346c2566bfef", "3d49c5c9f724484f3b51abfc79151a687ac5b5f0",
		"f0889986", "main", "", strings.ToUpper(shaM2), shaM2 + "?x=1", "../../x",
	} {
		if _, err := r.verify(t, c); err == nil {
			t.Errorf("%q was accepted", c)
		}
	}
	if len(r.calls) != 0 {
		t.Errorf("asked GitHub: %v", r.calls)
	}
}
