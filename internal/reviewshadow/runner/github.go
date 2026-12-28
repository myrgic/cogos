package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/reviewshadow"
)

// API is a read-only view of the GitHub REST API. PROTOTYPE.
//
// Get fetches one path (relative to the API root, query included) with the
// given Accept media type and reports whether the response's Link header
// names a next page. Tests inject fakes; GitHubAPI is the real one.
type API interface {
	Get(ctx context.Context, path, accept string) (body []byte, hasNext bool, err error)
}

// GitHubAPIHost is the only host the real API client will talk to.
const GitHubAPIHost = "api.github.com"

// maxResponseBytes bounds every GitHub response body the runner reads.
const maxResponseBytes = 32 << 20

// GitHubAPI is the real API: read-only REST calls to api.github.com.
// Token is optional (a public repository reads without one); when set it is
// sent as a bearer token, but the transport still refuses every method but
// GET, so a token that could write never gets the chance.
type GitHubAPI struct {
	Token  string
	Client *http.Client // nil means a client with a 60s timeout
}

// readOnly is the transport every real GitHub call goes through. It refuses
// any method but GET and any host but GitHubAPIHost, over https only.
type readOnly struct{ next http.RoundTripper }

func (t readOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("runner: refusing %s %s: the shadow runner only reads GitHub", req.Method, req.URL.Redacted())
	}
	if req.URL.Scheme != "https" || req.URL.Host != GitHubAPIHost {
		return nil, fmt.Errorf("runner: refusing %s: the shadow runner only reads %s over https", req.URL.Redacted(), GitHubAPIHost)
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

func (g GitHubAPI) client() *http.Client {
	c := &http.Client{Timeout: 60 * time.Second}
	if g.Client != nil {
		cp := *g.Client
		c = &cp
	}
	c.Transport = readOnly{next: c.Transport}
	// A redirect would resend the token to wherever GitHub pointed; refuse
	// every one, as the HTTP reviewer does.
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("runner: GitHub answered with a redirect; redirects are refused")
	}
	return c
}

// Get implements API.
func (g GitHubAPI) Get(ctx context.Context, path, accept string) ([]byte, bool, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, false, fmt.Errorf("runner: API path %q must start with /", path)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+GitHubAPIHost+path, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "cog-review-shadow")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxResponseBytes {
		return nil, false, fmt.Errorf("runner: GET %s: response larger than %d bytes", path, maxResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("runner: GET %s: %s", path, resp.Status)
	}
	return body, hasNextLink(resp.Header.Get("Link")), nil
}

// hasNextLink reports whether a Link header names a rel="next" page.
func hasNextLink(h string) bool {
	for _, part := range strings.Split(h, ",") {
		for _, p := range strings.Split(part, ";")[1:] {
			if strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(p), " ", ""), `rel="next"`) {
				return true
			}
		}
	}
	return false
}

// Accept media types.
const (
	acceptJSON = "application/vnd.github+json"
	acceptDiff = "application/vnd.github.diff"
)

// perPage is the page size asked for on every list; GitHub's maximum.
const perPage = 100

var (
	repoRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)$`)
	shaRe  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// CheckRun is a check run as the runner reads it: reviewshadow's fields plus
// the id, which orders reruns of one check, and its check suite.
type CheckRun struct {
	ID         int64 `json:"id"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
	reviewshadow.CheckRun
}

// validRepo reports whether repo is owner/name, neither segment "." or
// "..", which would turn an API path into another one.
func validRepo(repo string) bool {
	m := repoRe.FindStringSubmatch(repo)
	if m == nil {
		return false
	}
	for _, seg := range m[1:] {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// WorkflowRun is a GitHub Actions workflow run as the runner reads it: which
// workflow file it ran, for which event, and the check suite its jobs'
// check runs belong to.
type WorkflowRun struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	Event        string `json:"event"`
	HeadSHA      string `json:"head_sha"`
	CheckSuiteID int64  `json:"check_suite_id"`
	// PullRequests are the pull requests GitHub ties the run to, with the
	// base each targeted when the run was made. GitHub leaves it empty for
	// a run from a fork.
	PullRequests []RunPR `json:"pull_requests"`
}

// RunPR is one entry of a workflow run's pull_requests.
type RunPR struct {
	Number int `json:"number"`
	Base   struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
}

// LiveGateWorkflowFile is the live gate's workflow; its own check runs are
// kept out of gates.
const LiveGateWorkflowFile = ".github/workflows/pr-review.yml"

// PRFile is one file a pull request changes, as GET
// /repos/{owner}/{repo}/pulls/{n}/files lists it: its path, and for a
// rename the path it came from.
type PRFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status"`
}

// Job is one job of a workflow run, as GET .../actions/runs/{id}/jobs
// lists it. A job's id is the id of its check run.
type Job struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	RunAttempt int    `json:"run_attempt"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// The repository files the runner reads at the pull request's base commit,
// never from a local checkout (which may be the pull request's own).
const (
	WorkflowFile   = ".cog/workflows/blind-review.hcl"
	CIWorkflowFile = ".github/workflows/ci.yml"
)

// maxContentBytes caps a file read through the contents API.
const maxContentBytes = 256 << 10

// PR is everything the runner fetched about one pull request head.
type PR struct {
	Repo    string
	Number  int
	Title   string
	Body    string
	HeadSHA string
	BaseSHA string
	// BaseRef is the branch the pull request targets; DefaultBranch is the
	// repository's default branch.
	BaseRef       string
	DefaultBranch string
	// BaseOnDefault says the base commit is on the default branch (the
	// default branch's tip or an ancestor of it).
	BaseOnDefault bool
	Diff          string
	// ChangedFiles is GitHub's count of files the pull request changes, or
	// -1 when the response gave none.
	ChangedFiles int

	HeadCheckRuns         []CheckRun
	HeadCheckRunsComplete bool
	BaseCheckRuns         []CheckRun
	BaseCheckRunsComplete bool
	Reviews               []reviewshadow.Review
	ReviewsComplete       bool
	// Files are the changed files from the pull request files API, which
	// (unlike diff headers) names every path plainly.
	Files         []PRFile
	FilesComplete bool
	// CIRun is the CI workflow's pull_request run on the head (see ciRun),
	// and CIJobs every job of it, across attempts; nil and false when there
	// is no such run.
	CIRun          *WorkflowRun
	CIJobs         []Job
	CIJobsComplete bool
	// HeadWorkflowRuns are the Actions workflow runs on the head, which tie
	// a check suite to the workflow file that produced it.
	HeadWorkflowRuns         []WorkflowRun
	HeadWorkflowRunsComplete bool
	// BaseWorkflow and BaseCI are WorkflowFile and CIWorkflowFile as they
	// stand at the base commit.
	BaseWorkflow []byte
	BaseCI       []byte
}

type prJSON struct {
	Number       int     `json:"number"`
	ChangedFiles *int    `json:"changed_files"`
	Title        string  `json:"title"`
	Body         *string `json:"body"`
	Head         struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"base"`
}

// Fetch reads one pull request head, read-only: its title, body and head,
// the diff from its base to that head (three-dot, pinned to both commits),
// every check run on the head and on the base, and every review. Each list is
// paginated to the end; its Complete flag is set only when every page was
// read (and, for check runs, the count matches GitHub's total_count) within
// maxPages. The pull request is read again at the end, and Fetch fails if
// its head moved meanwhile. expectHead, when set, must be the current head.
func Fetch(ctx context.Context, api API, repo string, number int, expectHead string, maxPages int) (PR, error) {
	if !validRepo(repo) {
		return PR{}, fmt.Errorf("runner: repo %q is not owner/name", repo)
	}
	if number <= 0 {
		return PR{}, fmt.Errorf("runner: pull request number %d", number)
	}
	if maxPages <= 0 {
		return PR{}, fmt.Errorf("runner: max pages %d", maxPages)
	}
	first, err := getPR(ctx, api, repo, number)
	if err != nil {
		return PR{}, err
	}
	if expectHead != "" && reviewshadow.NormalizeHead(expectHead) != first.Head.SHA {
		return PR{}, fmt.Errorf("runner: pull request #%d is at %s, not the asked head %s", number, first.Head.SHA, expectHead)
	}
	pr := PR{Repo: repo, Number: number, Title: first.Title, HeadSHA: first.Head.SHA, BaseSHA: first.Base.SHA, BaseRef: first.Base.Ref, ChangedFiles: -1}
	if first.ChangedFiles != nil {
		pr.ChangedFiles = *first.ChangedFiles
	}
	if first.Body != nil {
		pr.Body = *first.Body
	}

	diff, _, err := api.Get(ctx, fmt.Sprintf("/repos/%s/compare/%s...%s", repo, pr.BaseSHA, pr.HeadSHA), acceptDiff)
	if err != nil {
		return PR{}, fmt.Errorf("runner: diff: %w", err)
	}
	pr.Diff = string(diff)

	if pr.HeadCheckRuns, pr.HeadCheckRunsComplete, err = fetchCheckRuns(ctx, api, repo, pr.HeadSHA, maxPages); err != nil {
		return PR{}, fmt.Errorf("runner: check runs on head: %w", err)
	}
	if pr.BaseCheckRuns, pr.BaseCheckRunsComplete, err = fetchCheckRuns(ctx, api, repo, pr.BaseSHA, maxPages); err != nil {
		return PR{}, fmt.Errorf("runner: check runs on base: %w", err)
	}
	if pr.Reviews, pr.ReviewsComplete, err = fetchReviews(ctx, api, repo, number, maxPages); err != nil {
		return PR{}, fmt.Errorf("runner: reviews: %w", err)
	}
	if pr.Files, pr.FilesComplete, err = fetchFiles(ctx, api, repo, number, maxPages); err != nil {
		return PR{}, fmt.Errorf("runner: changed files: %w", err)
	}
	if pr.HeadWorkflowRuns, pr.HeadWorkflowRunsComplete, err = fetchWorkflowRuns(ctx, api, repo, pr.HeadSHA, maxPages); err != nil {
		return PR{}, fmt.Errorf("runner: workflow runs on head: %w", err)
	}
	if pr.DefaultBranch, err = fetchDefaultBranch(ctx, api, repo); err != nil {
		return PR{}, fmt.Errorf("runner: repository: %w", err)
	}
	if pr.BaseOnDefault, err = fetchBaseOnDefault(ctx, api, repo, pr.DefaultBranch, pr.BaseSHA); err != nil {
		return PR{}, fmt.Errorf("runner: base on %s: %w", pr.DefaultBranch, err)
	}
	if run, why := ciRun(pr); why == "" {
		pr.CIRun = &run
		if pr.CIJobs, pr.CIJobsComplete, err = fetchJobs(ctx, api, repo, run.ID, maxPages); err != nil {
			return PR{}, fmt.Errorf("runner: jobs of the CI run: %w", err)
		}
	}
	if pr.BaseWorkflow, err = fetchContents(ctx, api, repo, WorkflowFile, pr.BaseSHA); err != nil {
		return PR{}, fmt.Errorf("runner: %s at base: %w", WorkflowFile, err)
	}
	if pr.BaseCI, err = fetchContents(ctx, api, repo, CIWorkflowFile, pr.BaseSHA); err != nil {
		return PR{}, fmt.Errorf("runner: %s at base: %w", CIWorkflowFile, err)
	}

	again, err := getPR(ctx, api, repo, number)
	if err != nil {
		return PR{}, err
	}
	if again.Head.SHA != pr.HeadSHA || again.Base.SHA != pr.BaseSHA || again.Base.Ref != pr.BaseRef {
		return PR{}, fmt.Errorf("runner: pull request #%d moved while it was read (%s to %s); run again", number, pr.HeadSHA, again.Head.SHA)
	}
	return pr, nil
}

func getPR(ctx context.Context, api API, repo string, number int) (prJSON, error) {
	raw, _, err := api.Get(ctx, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), acceptJSON)
	if err != nil {
		return prJSON{}, fmt.Errorf("runner: pull request: %w", err)
	}
	var p prJSON
	if err := json.Unmarshal(raw, &p); err != nil {
		return prJSON{}, fmt.Errorf("runner: pull request: %w", err)
	}
	p.Head.SHA = reviewshadow.NormalizeHead(p.Head.SHA)
	p.Base.SHA = reviewshadow.NormalizeHead(p.Base.SHA)
	if p.Number != number || !shaRe.MatchString(p.Head.SHA) || !shaRe.MatchString(p.Base.SHA) {
		return prJSON{}, errors.New("runner: pull request response names no full head and base, or another number")
	}
	return p, nil
}

// paginate reads pages 1..maxPages of path
// and hands each body to page, which returns how many items it held. The
// list is complete only when a page arrived with no next link within
// maxPages; an empty page that still claims a next one stops the walk,
// incomplete.
func paginate(ctx context.Context, api API, path string, maxPages int, page func([]byte) (int, error)) (bool, error) {
	for n := 1; n <= maxPages; n++ {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		raw, next, err := api.Get(ctx, fmt.Sprintf("%s%sper_page=%d&page=%d", path, sep, perPage, n), acceptJSON)
		if err != nil {
			return false, err
		}
		items, err := page(raw)
		if err != nil {
			return false, err
		}
		if !next {
			return true, nil
		}
		if items == 0 {
			return false, nil
		}
	}
	return false, nil
}

// FetchCheckRuns reads every check run on sha (reruns included), counted
// once each by id. complete is true only when every page was read and the
// count matches GitHub's total_count. sha must be a full commit id.
func FetchCheckRuns(ctx context.Context, api API, repo, sha string, maxPages int) ([]CheckRun, bool, error) {
	if !validRepo(repo) {
		return nil, false, fmt.Errorf("runner: repo %q: want owner/name", repo)
	}
	if !shaRe.MatchString(sha) {
		return nil, false, fmt.Errorf("runner: commit %q: want a full commit id", sha)
	}
	return fetchCheckRuns(ctx, api, repo, sha, maxPages)
}

func fetchCheckRuns(ctx context.Context, api API, repo, sha string, maxPages int) ([]CheckRun, bool, error) {
	// filter=all: GitHub's default (latest) hides reruns, and the readers
	// need every run to settle ties and pick the latest themselves.
	path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?filter=all", repo, url.PathEscape(sha))
	var all []CheckRun
	seen := map[int64]bool{}
	total := -1
	complete, err := paginate(ctx, api, path, maxPages, func(raw []byte) (int, error) {
		var p struct {
			TotalCount *int       `json:"total_count"`
			CheckRuns  []CheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return 0, err
		}
		if p.TotalCount == nil || p.CheckRuns == nil {
			return 0, errors.New("check-runs page has no total_count or check_runs")
		}
		total = *p.TotalCount
		for _, c := range p.CheckRuns {
			// A list that shifts between pages repeats a run; count each
			// once, so a repeat cannot stand in for a run never seen.
			if !seen[c.ID] {
				seen[c.ID] = true
				all = append(all, c)
			}
		}
		return len(p.CheckRuns), nil
	})
	if err != nil {
		return nil, false, err
	}
	return all, complete && total == len(all), nil
}

// fetchWorkflowRuns reads every Actions workflow run on sha, de-duplicated
// by id; complete only when every page was read and the unique count is
// GitHub's total_count.
func fetchWorkflowRuns(ctx context.Context, api API, repo, sha string, maxPages int) ([]WorkflowRun, bool, error) {
	path := fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s", repo, url.QueryEscape(sha))
	var all []WorkflowRun
	seen := map[int64]bool{}
	total := -1
	complete, err := paginate(ctx, api, path, maxPages, func(raw []byte) (int, error) {
		var p struct {
			TotalCount   *int          `json:"total_count"`
			WorkflowRuns []WorkflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return 0, err
		}
		if p.TotalCount == nil || p.WorkflowRuns == nil {
			return 0, errors.New("workflow runs page has no total_count or workflow_runs")
		}
		total = *p.TotalCount
		for _, r := range p.WorkflowRuns {
			if !seen[r.ID] {
				seen[r.ID] = true
				all = append(all, r)
			}
		}
		return len(p.WorkflowRuns), nil
	})
	if err != nil {
		return nil, false, err
	}
	return all, complete && total == len(all), nil
}

// fetchFiles reads every file the pull request changes, de-duplicated by
// path; complete only when every page was read.
func fetchFiles(ctx context.Context, api API, repo string, number, maxPages int) ([]PRFile, bool, error) {
	var all []PRFile
	seen := map[string]bool{}
	complete, err := paginate(ctx, api, fmt.Sprintf("/repos/%s/pulls/%d/files", repo, number), maxPages, func(raw []byte) (int, error) {
		var p []PRFile
		if err := json.Unmarshal(raw, &p); err != nil {
			return 0, err
		}
		if p == nil {
			return 0, errors.New("files page is not a list")
		}
		for _, f := range p {
			if f.Filename == "" {
				return 0, errors.New("files page names a file with no path")
			}
			if !seen[f.Filename] {
				seen[f.Filename] = true
				all = append(all, f)
			}
		}
		return len(p), nil
	})
	if err != nil {
		return nil, false, err
	}
	return all, complete, nil
}

// fetchJobs reads every job of one workflow run, across attempts
// (filter=all), de-duplicated by id; complete only when every page was
// read and the unique count is GitHub's total_count. All attempts are read
// so that a check run left by an earlier attempt is still known to be a
// real job of the run; gates judges each job name by its latest attempt.
func fetchJobs(ctx context.Context, api API, repo string, runID int64, maxPages int) ([]Job, bool, error) {
	var all []Job
	seen := map[int64]bool{}
	total := -1
	complete, err := paginate(ctx, api, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=all", repo, runID), maxPages, func(raw []byte) (int, error) {
		var p struct {
			TotalCount *int  `json:"total_count"`
			Jobs       []Job `json:"jobs"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return 0, err
		}
		if p.TotalCount == nil || p.Jobs == nil {
			return 0, errors.New("jobs page has no total_count or jobs")
		}
		total = *p.TotalCount
		for _, j := range p.Jobs {
			if j.RunID != runID {
				return 0, fmt.Errorf("job %d belongs to run %d, not %d", j.ID, j.RunID, runID)
			}
			if !seen[j.ID] {
				seen[j.ID] = true
				all = append(all, j)
			}
		}
		return len(p.Jobs), nil
	})
	if err != nil {
		return nil, false, err
	}
	return all, complete && total == len(all), nil
}

// fetchDefaultBranch reads the repository's default branch.
func fetchDefaultBranch(ctx context.Context, api API, repo string) (string, error) {
	raw, _, err := api.Get(ctx, "/repos/"+repo, acceptJSON)
	if err != nil {
		return "", err
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "", errors.New("the repository names no default branch")
	}
	return r.DefaultBranch, nil
}

// fetchBaseOnDefault reports whether base is the default branch's tip or
// an ancestor of it, from the compare API (status identical or behind).
func fetchBaseOnDefault(ctx context.Context, api API, repo, branch, base string) (bool, error) {
	raw, _, err := api.Get(ctx, fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=1", repo, url.PathEscape(branch), base), acceptJSON)
	if err != nil {
		return false, err
	}
	var c struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return false, err
	}
	switch c.Status {
	case "identical", "behind":
		return true, nil
	case "ahead", "diverged":
		return false, nil
	}
	return false, fmt.Errorf("compare status %q", c.Status)
}

// fetchContents reads one file at one commit through the contents API.
// It refuses anything but a plain file within maxContentBytes.
func fetchContents(ctx context.Context, api API, repo, path, ref string) ([]byte, error) {
	raw, _, err := api.Get(ctx, fmt.Sprintf("/repos/%s/contents/%s?ref=%s", repo, path, url.QueryEscape(ref)), acceptJSON)
	if err != nil {
		return nil, err
	}
	var f struct {
		Type     string `json:"type"`
		Path     string `json:"path"`
		Encoding string `json:"encoding"`
		Size     int    `json:"size"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if f.Type != "file" || f.Path != path || f.Encoding != "base64" {
		return nil, fmt.Errorf("not a plain file (type %q, path %q, encoding %q)", f.Type, f.Path, f.Encoding)
	}
	if f.Size > maxContentBytes || len(f.Content) > 2*maxContentBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxContentBytes)
	}
	b, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(f.Content))
	if err != nil {
		return nil, err
	}
	if len(b) != f.Size || len(b) > maxContentBytes {
		return nil, fmt.Errorf("decoded %d bytes, GitHub said %d", len(b), f.Size)
	}
	return b, nil
}

func fetchReviews(ctx context.Context, api API, repo string, number, maxPages int) ([]reviewshadow.Review, bool, error) {
	var all []reviewshadow.Review
	complete, err := paginate(ctx, api, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number), maxPages, func(raw []byte) (int, error) {
		var p []reviewshadow.Review
		if err := json.Unmarshal(raw, &p); err != nil {
			return 0, err
		}
		if p == nil {
			return 0, errors.New("reviews page is not a list")
		}
		all = append(all, p...)
		return len(p), nil
	})
	if err != nil {
		return nil, false, err
	}
	return all, complete, nil
}

// GitHubRecord builds the live gate's record for the fetched head through
// reviewshadow.FromGitHub, passing on the completeness of each list.
// gateModel is the live gate's effective reviewer model, from node-local
// config; empty reads as unreviewed.
func GitHubRecord(pr PR, gateModel, authorFamily string) reviewshadow.Record {
	runs := make([]reviewshadow.CheckRun, len(pr.HeadCheckRuns))
	for i, c := range pr.HeadCheckRuns {
		runs[i] = c.CheckRun
	}
	return reviewshadow.FromGitHub(reviewshadow.GitHubInput{
		Head:              pr.HeadSHA,
		CheckRuns:         runs,
		Reviews:           pr.Reviews,
		CheckRunsComplete: pr.HeadCheckRunsComplete,
		ReviewsComplete:   pr.ReviewsComplete,
		Model:             gateModel,
		AuthorFamily:      authorFamily,
	})
}
