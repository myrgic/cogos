// Package githubrepo reads GitHub repositories, opens pull requests and submits
// reviews as one account, for the Stage connector's repo_ tools. It cannot
// merge, push, delete or change a setting.
package githubrepo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	apiBase         = "https://api.github.com"
	apiVersion      = "2022-11-28"
	acceptJSON      = "application/vnd.github+json"
	acceptObject    = "application/vnd.github.object+json"
	acceptSHA       = "application/vnd.github.sha"
	acceptDiff      = "application/vnd.github.diff"
	maxResponse     = 16 << 20
	tokenTimeout    = 15 * time.Second
	reviewsPerPage  = 100
	maxReviewsPages = 5
)

// Error is a refusal whose text is safe and useful to show the caller.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func refusef(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// ErrUnknown: a request that changes something left, and no answer says whether
// it was carried out.
var ErrUnknown = errors.New("github gave no clear answer")

// Config is the account that acts and where its token comes from.
type Config struct {
	// Account is the login the token must belong to.
	Account string
	// TokenCommand prints the token; a relative path is under Root.
	TokenCommand []string
	Root         string
}

// Client acts on GitHub as one account.
type Client struct {
	cfg  Config
	base string
	http *http.Client

	mu    sync.Mutex
	token string
}

var (
	loginRE  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	refRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/+@-]{0,200}$`)
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// New checks cfg. It runs no command and dials nothing.
func New(cfg Config) (*Client, error) {
	if !loginRE.MatchString(cfg.Account) {
		return nil, errors.New("account is not a GitHub login")
	}
	if len(cfg.TokenCommand) == 0 || cfg.TokenCommand[0] == "" {
		return nil, errors.New("token_command is empty")
	}
	return &Client{cfg: cfg, base: apiBase, http: &http.Client{
		Timeout: 45 * time.Second,
		// A moved repository answers with a redirect, which could lead to one
		// that the owner did not list.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// ValidRepo reports whether s has the form owner/name.
func ValidRepo(s string) bool {
	return repoRE.MatchString(s) && !strings.HasSuffix(s, "/.") && !strings.HasSuffix(s, "/..")
}

// ValidCommit reports whether s is a full commit id.
func ValidCommit(s string) bool { return commitRE.MatchString(s) }

// validRef also keeps a ref from leaving its place in an address.
func validRef(s string) bool { return refRE.MatchString(s) && !strings.Contains(s, "..") }

// authToken returns the account's token, proven once to be that account's: the
// host may be signed in to GitHub as somebody else too.
func (c *Client) authToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" {
		return c.token, nil
	}
	tok, err := runTokenCommand(ctx, c.cfg.Root, c.cfg.TokenCommand)
	if err != nil {
		return "", err
	}
	var me struct {
		Login string `json:"login"`
	}
	status, raw, _, err := c.send(ctx, tok, http.MethodGet, "/user", acceptJSON, nil)
	if err != nil {
		return "", fmt.Errorf("asking whose token it is: %w", err)
	}
	if status != http.StatusOK || json.Unmarshal(raw, &me) != nil {
		return "", fmt.Errorf("asking whose token it is: status %d", status)
	}
	if !strings.EqualFold(me.Login, c.cfg.Account) {
		return "", fmt.Errorf("token_command printed a token of %q, not of %q", me.Login, c.cfg.Account)
	}
	c.token = tok
	return tok, nil
}

func runTokenCommand(ctx context.Context, root string, argv []string) (string, error) {
	bin := argv[0]
	if !filepath.IsAbs(bin) && strings.Contains(bin, "/") {
		bin = filepath.Join(root, bin)
	}
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv[1:]...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("token_command %q failed: %w", argv[0], err)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", fmt.Errorf("token_command %q did not print one token", argv[0])
	}
	return tok, nil
}

// send makes one request. An error means that no complete answer came.
func (c *Client) send(ctx context.Context, token, method, path, accept string, body []byte) (int, []byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "cogos")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return 0, nil, nil, err
	}
	if len(raw) > maxResponse {
		return 0, nil, nil, errors.New("the answer is too large")
	}
	return resp.StatusCode, raw, resp.Header, nil
}

// call makes one request as the account and returns a 2xx answer's body.
func (c *Client) call(ctx context.Context, method, path, accept string, in any) ([]byte, error) {
	token, err := c.authToken(ctx)
	if err != nil {
		return nil, err
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	status, raw, header, err := c.send(ctx, token, method, path, accept, body)
	if err != nil || status >= 500 {
		if method != http.MethodGet {
			return nil, fmt.Errorf("%w: status %d: %v", ErrUnknown, status, err)
		}
		return nil, fmt.Errorf("github: status %d: %v", status, err)
	}
	switch {
	case status >= 200 && status < 300:
		return raw, nil
	case status == http.StatusUnauthorized:
		c.mu.Lock()
		c.token = "" // read it again next time: it may have been replaced
		c.mu.Unlock()
		return nil, refusef("GitHub refused the account's token")
	case status == http.StatusTooManyRequests, status == http.StatusForbidden && (header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != ""):
		return nil, refusef("GitHub asks to slow down; try again later")
	case status == http.StatusNotFound:
		return nil, refusef("GitHub has no such thing that %s can see", c.cfg.Account)
	case status >= 300 && status < 400:
		return nil, refusef("the repository has moved; the owner has to list its new name")
	}
	return nil, refusef("GitHub refused it (status %d): %s", status, refusalText(raw))
}

// refusalText is what GitHub says is wrong. The details are strings on some
// routes and objects on others.
func refusalText(raw []byte) string {
	var why struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	_ = json.Unmarshal(raw, &why)
	parts := []string{why.Message}
	for _, e := range why.Errors {
		var s string
		var o struct{ Message, Field, Code string }
		if json.Unmarshal(e, &s) == nil {
			parts = append(parts, s)
		} else if json.Unmarshal(e, &o) == nil {
			parts = append(parts, strings.TrimSpace(o.Message+" "+o.Field+" "+o.Code))
		}
	}
	return strings.Join(parts, "; ")
}

func (c *Client) getJSON(ctx context.Context, path, accept string, out any) error {
	raw, err := c.call(ctx, http.MethodGet, path, accept, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// Commit resolves a branch, a tag or a commit id to the full commit id.
func (c *Client) Commit(ctx context.Context, repo, ref string) (string, error) {
	if !validRef(ref) {
		return "", refusef("ref must be a branch, a tag or a commit id")
	}
	raw, err := c.call(ctx, http.MethodGet, "/repos/"+repo+"/commits/"+url.PathEscape(ref), acceptSHA, nil)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(raw))
	if !ValidCommit(sha) {
		return "", errors.New("github: no commit id in the answer")
	}
	return sha, nil
}

// Entry is one file or directory of a directory.
type Entry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size,omitempty"`
}

// Read returns the text of a file, or the entries of a directory, at a commit.
// An empty path is the repository's root.
func (c *Client) Read(ctx context.Context, repo, commit, path string) (text string, entries []Entry, err error) {
	var escaped strings.Builder
	if path = strings.Trim(path, "/"); path != "" {
		for _, seg := range strings.Split(path, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return "", nil, refusef("path must be a plain path from the repository's root")
			}
			escaped.WriteString("/" + url.PathEscape(seg))
		}
	}
	var got struct {
		Type     string  `json:"type"`
		Size     int64   `json:"size"`
		Encoding string  `json:"encoding"`
		Content  string  `json:"content"`
		Entries  []Entry `json:"entries"`
	}
	if err := c.getJSON(ctx, "/repos/"+repo+"/contents"+escaped.String()+"?ref="+commit, acceptObject, &got); err != nil {
		return "", nil, err
	}
	switch {
	case got.Type == "dir":
		return "", append([]Entry{}, got.Entries...), nil
	case got.Type != "file":
		return "", nil, refusef("this is a %s, not a file or a directory", got.Type)
	case got.Encoding != "base64":
		return "", nil, refusef("the file is too large to read here (%d bytes; the limit is 1 MB)", got.Size)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(got.Content, "\n", ""))
	if err != nil {
		return "", nil, fmt.Errorf("github: file content: %w", err)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", nil, refusef("the file is not text (%d bytes)", got.Size)
	}
	return string(raw), nil, nil
}

// Review is one submitted review.
type Review struct {
	Author string `json:"author"`
	State  string `json:"state"`
	Commit string `json:"commit"`
	At     string `json:"at"`
	Text   string `json:"text,omitempty"`
	URL    string `json:"url"`
}

// Pull is one pull request.
type Pull struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	State      string `json:"state"`
	Draft      bool   `json:"draft"`
	Merged     bool   `json:"merged"`
	Author     string `json:"author"`
	Base       string `json:"base"`
	BaseCommit string `json:"base_commit"`
	Head       string `json:"head"`
	HeadCommit string `json:"head_commit"`
	URL        string `json:"url"`
	Text       string `json:"text"`
}

type wirePull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	Merged bool   `json:"merged"`
	Body   string `json:"body"`
	URL    string `json:"html_url"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	Head struct {
		Label string `json:"label"`
		SHA   string `json:"sha"`
	} `json:"head"`
}

func (w wirePull) pull() Pull {
	return Pull{Number: w.Number, Title: w.Title, State: w.State, Draft: w.Draft, Merged: w.Merged, Author: w.User.Login,
		Base: w.Base.Ref, BaseCommit: w.Base.SHA, Head: w.Head.Label, HeadCommit: w.Head.SHA, URL: w.URL, Text: w.Body}
}

func pullPath(repo string, number int) string { return fmt.Sprintf("/repos/%s/pulls/%d", repo, number) }

// Pull returns a pull request.
func (c *Client) Pull(ctx context.Context, repo string, number int) (Pull, error) {
	if number < 1 {
		return Pull{}, refusef("pr must be a pull request's number")
	}
	var w wirePull
	if err := c.getJSON(ctx, pullPath(repo, number), acceptJSON, &w); err != nil {
		return Pull{}, err
	}
	if !ValidCommit(w.Head.SHA) || !ValidCommit(w.Base.SHA) {
		return Pull{}, errors.New("github: a pull request without its commits")
	}
	return w.pull(), nil
}

// Diff is what p changes against where it left its base, at p's own commits.
func (c *Client) Diff(ctx context.Context, repo string, p Pull) (string, error) {
	raw, err := c.call(ctx, http.MethodGet, "/repos/"+repo+"/compare/"+p.BaseCommit+"..."+p.HeadCommit, acceptDiff, nil)
	return strings.ToValidUTF8(string(raw), "\uFFFD"), err
}

// Reviews returns a pull request's submitted reviews, oldest first.
func (c *Client) Reviews(ctx context.Context, repo string, number int) ([]Review, error) {
	out := []Review{}
	for page := 1; ; page++ {
		var wire []struct {
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			State  string `json:"state"`
			Commit string `json:"commit_id"`
			At     string `json:"submitted_at"`
			Body   string `json:"body"`
			URL    string `json:"html_url"`
		}
		if err := c.getJSON(ctx, fmt.Sprintf("%s/reviews?per_page=%d&page=%d", pullPath(repo, number), reviewsPerPage, page), acceptJSON, &wire); err != nil {
			return nil, err
		}
		for _, r := range wire {
			out = append(out, Review{Author: r.User.Login, State: r.State, Commit: r.Commit, At: r.At, Text: r.Body, URL: r.URL})
		}
		if len(wire) < reviewsPerPage {
			return out, nil
		}
		if page == maxReviewsPages {
			return nil, refusef("the pull request has too many reviews to read here")
		}
	}
}

// OpenPull opens a pull request from a branch that is in repo already. GitHub
// refuses a second open one from the same branch into the same base.
func (c *Client) OpenPull(ctx context.Context, repo, head, base, title, body string, draft bool) (Pull, error) {
	if !validRef(head) || !validRef(base) {
		return Pull{}, refusef("head and base must be branches of the repository itself")
	}
	if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" {
		return Pull{}, refusef("title and text must say what the pull request is")
	}
	owner, _, _ := strings.Cut(repo, "/")
	raw, err := c.call(ctx, http.MethodPost, "/repos/"+repo+"/pulls", acceptJSON,
		map[string]any{"head": owner + ":" + head, "base": base, "title": title, "body": body, "draft": draft})
	if err != nil {
		return Pull{}, err
	}
	var w wirePull
	if json.Unmarshal(raw, &w) != nil || w.Number == 0 {
		return Pull{}, ErrUnknown
	}
	return w.pull(), nil
}

// reviewStates is what GitHub calls a submitted review of each event.
var reviewStates = map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}

// SubmitReview submits a review of commit, which must be the head of an open
// pull request. The same review again returns the first one.
func (c *Client) SubmitReview(ctx context.Context, repo string, number int, commit, event, body string) (Review, error) {
	state := reviewStates[event]
	if state == "" || strings.TrimSpace(body) == "" {
		return Review{}, refusef("a review needs a verdict and its reasons")
	}
	p, err := c.Pull(ctx, repo, number)
	if err != nil {
		return Review{}, err
	}
	if p.State != "open" {
		return Review{}, refusef("pull request %d is not open; nothing was recorded", number)
	}
	if p.HeadCommit != commit {
		return Review{}, refusef("pull request %d is now at %s, not at %s; nothing was recorded", number, p.HeadCommit, commit)
	}
	if event != "COMMENT" && strings.EqualFold(p.Author, c.cfg.Account) {
		return Review{}, refusef("%s opened this pull request, and GitHub takes no verdict from its author; nothing was recorded", c.cfg.Account)
	}
	had, err := c.Reviews(ctx, repo, number)
	if err != nil {
		return Review{}, err
	}
	for _, r := range had {
		if strings.EqualFold(r.Author, c.cfg.Account) && r.Commit == commit && r.State == state && sameText(r.Text, body) {
			return r, nil
		}
	}
	raw, err := c.call(ctx, http.MethodPost, pullPath(repo, number)+"/reviews", acceptJSON,
		map[string]any{"commit_id": commit, "event": event, "body": body})
	if err != nil {
		return Review{}, err
	}
	var got struct {
		ID  int64  `json:"id"`
		At  string `json:"submitted_at"`
		URL string `json:"html_url"`
	}
	if json.Unmarshal(raw, &got) != nil || got.ID == 0 {
		return Review{}, ErrUnknown
	}
	return Review{Author: c.cfg.Account, State: state, Commit: commit, At: got.At, Text: body, URL: got.URL}, nil
}

// sameText compares two texts as GitHub may have stored one of them.
func sameText(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}
