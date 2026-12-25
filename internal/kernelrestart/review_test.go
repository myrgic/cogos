package kernelrestart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	status  string // of compare live...target
	onMain  string // of compare target...main
	total   int
	commits map[string]obj
	order   []string
	pulls   []obj
	checks  map[string][]obj
	reviews map[int][]obj
	fail    map[string]int // path fragment -> status code
	calls   []string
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
		checks:  map[string][]obj{shaH1: allChecks(shaH1), shaH2: allChecks(shaH2), shaM2: allChecks(shaM2)},
		reviews: map[int][]obj{1: {approval(shaH1)}, 2: {approval(shaH2)}},
		fail:    map[string]int{},
	}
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
	case strings.HasSuffix(path, "...main"):
		out = obj{"status": r.onMain, "base_commit": obj{"sha": path[len("/compare/") : len("/compare/")+40]}, "commits": []obj{}}
	case strings.HasPrefix(path, "/compare/"):
		cs := []obj{}
		for _, c := range r.order {
			cs = append(cs, r.commits[c])
		}
		out = obj{"status": r.status, "base_commit": obj{"sha": shaLive}, "total_commits": len(cs) + r.total, "commits": cs}
	case path == "/pulls":
		out = r.pulls
	case scan(path, "/pulls/%d/reviews", &n):
		out = r.reviews[n]
		if req.URL.Query().Get("page") != "1" {
			out = []obj{}
		}
	case strings.HasSuffix(path, "/check-runs"):
		s = path[len("/commits/") : len("/commits/")+40]
		out = obj{"total_count": len(r.checks[s]), "check_runs": r.checks[s]}
	case strings.HasSuffix(path, "/pulls"):
		out = []obj{}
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
	return (&GitHub{BaseURL: srv.URL}).Verify(context.Background(), shaLive[:7], target)
}

func TestVerify_AcceptsReviewedMerges(t *testing.T) {
	r := goodRecord()
	got, err := r.verify(t, shaM2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Merge{1, shaM1}) || got[1] != (Merge{2, shaM2}) {
		t.Errorf("merges = %v", got)
	}
	if want := 4 + 2*2; len(r.calls) != want {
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
		"main failed":                    {func(r *record) { r.checks[shaM2][2]["conclusion"] = "failure" }, "did not pass the test check", false},
		"main still testing":             {func(r *record) { r.checks[shaM2][2]["status"] = "in_progress"; r.checks[shaM2][2]["conclusion"] = nil }, "has not finished", true},
		"PR merged at an older commit":   {func(r *record) { r.commits[shaM1] = commit(shaM1, shaLive, shaH2) }, "PR 1 was not merged at its last commit", false},
		"pushed to main without a PR":    {func(r *record) { r.pulls = r.pulls[1:] }, "has no merged pull request", false},
		"PR into another branch":         {func(r *record) { r.pulls[0]["base"].(obj)["ref"] = "dev" }, "has no merged pull request", false},
		"PR closed, not merged":          {func(r *record) { r.pulls[0]["merged_at"] = nil }, "has no merged pull request", false},
		"merged outside GitHub":          {func(r *record) { r.commits[shaM1]["committer"] = obj{"login": "someone"} }, "not merged by GitHub", false},
		"unsigned merge":                 {func(r *record) { r.commits[shaM1]["commit"] = obj{"verification": obj{"verified": false}} }, "not merged by GitHub", false},
		"not on main":                    {func(r *record) { r.onMain = "diverged" }, "is not on main", false},
		"older than live":                {func(r *record) { r.status = "behind" }, "only goes forward", false},
		"same as live":                   {func(r *record) { r.status = "identical" }, "only goes forward", false},
		"live is not on main's own line": {func(r *record) { delete(r.commits, shaM1); r.order = []string{shaH1, shaM2} }, "not on main's own line", false},
		"a loop in the answer":           {func(r *record) { r.commits[shaM1] = commit(shaM1, shaM2) }, "not on main's own line", false},
		"commits left out of the answer": {func(r *record) { r.total = 1 }, "too many commits", false},
		"GitHub down":                    {func(r *record) { r.fail["/reviews"] = 502 }, "GitHub answered 502", true},
		"limit used up":                  {func(r *record) { r.fail["/check-runs"] = 403 }, "hourly limit", true},
		"sent elsewhere":                 {func(r *record) { r.fail["/pulls"] = 302 }, "GitHub answered 302", true},
		"unknown commit":                 {func(r *record) { r.fail["/compare"] = 404 }, "does not know this commit", false},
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
