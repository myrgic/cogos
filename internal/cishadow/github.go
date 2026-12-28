package cishadow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHubAPIHost is the only host the reader talks to.
const GitHubAPIHost = "api.github.com"

const maxResponseBytes = 16 << 20

// CheckRun is the part of a GitHub check run the comparison reads.
type CheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

// Getter fetches one API path. Tests inject fakes; GitHubReader is the real one.
type Getter interface {
	Get(ctx context.Context, path string) (body []byte, hasNext bool, err error)
}

// GitHubReader reads the GitHub REST API without a token. Its transport
// refuses every method but GET, every host but GitHubAPIHost, plain http and
// every redirect, so it can only ever read.
type GitHubReader struct {
	Client *http.Client // nil means a client with a 60s timeout
}

type readOnly struct{ next http.RoundTripper }

func (t readOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("cishadow: refusing %s %s: the CI shadow only reads GitHub", req.Method, req.URL.Redacted())
	}
	if req.URL.Scheme != "https" || req.URL.Host != GitHubAPIHost {
		return nil, fmt.Errorf("cishadow: refusing %s: the CI shadow only reads %s over https", req.URL.Redacted(), GitHubAPIHost)
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

func (g GitHubReader) client() *http.Client {
	c := &http.Client{Timeout: 60 * time.Second}
	if g.Client != nil {
		cp := *g.Client
		c = &cp
	}
	c.Transport = readOnly{next: c.Transport}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("cishadow: GitHub answered with a redirect; redirects are refused")
	}
	return c
}

// Get implements Getter.
func (g GitHubReader) Get(ctx context.Context, path string) ([]byte, bool, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, false, fmt.Errorf("cishadow: API path %q must start with /", path)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+GitHubAPIHost+path, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "cog-ci-shadow")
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
		return nil, false, fmt.Errorf("cishadow: GET %s: response larger than %d bytes", path, maxResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("cishadow: GET %s: %s", path, resp.Status)
	}
	return body, hasNextLink(resp.Header.Get("Link")), nil
}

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

// FetchCheckRuns reads every check run on sha, reruns included, counted once
// each by id. complete is true only when every page was read and the count
// matches GitHub's total_count.
func FetchCheckRuns(ctx context.Context, api Getter, repo, sha string, maxPages int) ([]CheckRun, bool, error) {
	if !repoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return nil, false, fmt.Errorf("cishadow: repo %q: want owner/name", repo)
	}
	if !fullSHA.MatchString(sha) {
		return nil, false, fmt.Errorf("cishadow: commit %q: want a full commit id", sha)
	}
	base := fmt.Sprintf("/repos/%s/commits/%s/check-runs?filter=all&per_page=100", repo, url.PathEscape(sha))
	var all []CheckRun
	seen := map[int64]bool{}
	total := -1
	for page := 1; page <= maxPages; page++ {
		raw, next, err := api.Get(ctx, fmt.Sprintf("%s&page=%d", base, page))
		if err != nil {
			return nil, false, err
		}
		var p struct {
			TotalCount *int       `json:"total_count"`
			CheckRuns  []CheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, false, err
		}
		if p.TotalCount == nil || p.CheckRuns == nil {
			return nil, false, errors.New("cishadow: check-runs page has no total_count or check_runs")
		}
		total = *p.TotalCount
		for _, c := range p.CheckRuns {
			if !seen[c.ID] {
				seen[c.ID] = true
				all = append(all, c)
			}
		}
		if !next {
			return all, total == len(all), nil
		}
		if len(p.CheckRuns) == 0 {
			break
		}
	}
	return all, false, nil
}
