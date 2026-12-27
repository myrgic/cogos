package githubrepo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testToken = "gho_not-a-real-token"
	shaBase   = "1111111111111111111111111111111111111111"
	shaHead   = "2222222222222222222222222222222222222222"
	shaOld    = "3333333333333333333333333333333333333333"
)

// standIn is a small GitHub: answers by "METHOD escaped-path?query".
type standIn struct {
	t       *testing.T
	login   string
	answers map[string]func(w http.ResponseWriter, body []byte)
	calls   []string
}

func (s *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		s.t.Errorf("Authorization = %q", got)
	}
	call := r.Method + " " + r.URL.RequestURI()
	s.calls = append(s.calls, call)
	body, _ := io.ReadAll(r.Body)
	if call == "GET /user" {
		fmt.Fprintf(w, `{"login":%q}`, s.login)
		return
	}
	if answer := s.answers[call]; answer != nil {
		answer(w, body)
		return
	}
	http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
}

func say(status int, text string) func(http.ResponseWriter, []byte) {
	return func(w http.ResponseWriter, _ []byte) {
		w.WriteHeader(status)
		io.WriteString(w, text)
	}
}

func newStandIn(t *testing.T) (*Client, *standIn) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "token.sh"), []byte("#!/bin/sh\necho "+testToken+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &standIn{t: t, login: "cogninja", answers: map[string]func(http.ResponseWriter, []byte){}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := New(Config{Account: "cogninja", TokenCommand: []string{"./token.sh"}, Root: root})
	if err != nil {
		t.Fatal(err)
	}
	c.base = srv.URL
	return c, s
}

func pullJSON(author, state, head string) string {
	return fmt.Sprintf(`{"number":7,"title":"T","state":%q,"user":{"login":%q},"body":"B","html_url":"https://x/7",
		"base":{"ref":"main","sha":%q},"head":{"label":"o:work","sha":%q}}`, state, author, shaBase, head)
}

func isRefusal(err error, part string) bool {
	var e *Error
	return errors.As(err, &e) && strings.Contains(e.Error(), part)
}

func TestNew_Config(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no account": {TokenCommand: []string{"x"}},
		"no command": {Account: "cogninja"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	for s, want := range map[string]bool{"myrgic/isles.myrgic.com": true, "myrgic/..": false, "myrgic": false, "a/b/c": false, "a/b?c": false} {
		if ValidRepo(s) != want {
			t.Errorf("ValidRepo(%q) = %v", s, !want)
		}
	}
}

func TestToken_OnlyTheNamedAccount(t *testing.T) {
	c, s := newStandIn(t)
	s.login = "somebody-else"
	_, err := c.Commit(context.Background(), "o/r", "main")
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("err = %v", err)
	}
	if len(s.calls) != 1 {
		t.Fatalf("acted with another account's token: %v", s.calls)
	}
}

func TestToken_ReadAgainAfterARefusal(t *testing.T) {
	c, s := newStandIn(t)
	s.answers["GET /repos/o/r/commits/main"] = say(401, `{}`)
	for range 2 {
		if _, err := c.Commit(context.Background(), "o/r", "main"); !isRefusal(err, "token") {
			t.Fatal(err)
		}
	}
	if len(s.calls) != 4 {
		t.Errorf("calls = %v", s.calls)
	}
}

func TestCommitAndRead(t *testing.T) {
	c, s := newStandIn(t)
	ctx := context.Background()
	s.answers["GET /repos/o/r/commits/feat%2Fx"] = say(200, shaHead)
	if got, err := c.Commit(ctx, "o/r", "feat/x"); got != shaHead || err != nil {
		t.Errorf("Commit = %q, %v", got, err)
	}
	b64 := base64.StdEncoding.EncodeToString
	q := "?ref=" + shaHead
	s.answers["GET /repos/o/r/contents"+q] = say(200, `{"type":"dir","entries":[{"name":"a b","type":"dir"},{"name":"f","type":"file","size":3}]}`)
	s.answers["GET /repos/o/r/contents/a%20b/f%3F"+q] = say(200, `{"type":"file","encoding":"base64","content":"`+b64([]byte("häll"))[:4]+`\n`+b64([]byte("häll"))[4:]+`"}`)
	s.answers["GET /repos/o/r/contents/bin"+q] = say(200, `{"type":"file","size":2,"encoding":"base64","content":"`+b64([]byte{0, 1})+`"}`)
	s.answers["GET /repos/o/r/contents/big"+q] = say(200, `{"type":"file","size":2000000,"encoding":"none","content":""}`)
	s.answers["GET /repos/o/r/contents/sub"+q] = say(200, `{"type":"submodule"}`)
	if _, entries, err := c.Read(ctx, "o/r", shaHead, "/"); err != nil || len(entries) != 2 || entries[1].Size != 3 {
		t.Errorf("root = %v, %v", entries, err)
	}
	if text, _, err := c.Read(ctx, "o/r", shaHead, "a b/f?"); text != "häll" || err != nil {
		t.Errorf("file = %q, %v", text, err)
	}
	for path, why := range map[string]string{"bin": "not text", "big": "too large", "sub": "submodule", "none": "no such thing"} {
		if _, _, err := c.Read(ctx, "o/r", shaHead, path); !isRefusal(err, why) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A path or a ref must not lead the token out of the repository it names.
func TestNothingLeavesTheRepository(t *testing.T) {
	c, s := newStandIn(t)
	ctx := context.Background()
	for _, p := range []string{"..", "a/../../../other/contents/x", "./a", "a//b"} {
		if _, _, err := c.Read(ctx, "o/r", shaHead, p); !isRefusal(err, "path") {
			t.Errorf("path %q: %v", p, err)
		}
	}
	for _, ref := range []string{"", "..", "a/../b", "a?b", "a#b", "a b", "-x", "/x", "other:branch"} {
		if _, err := c.Commit(ctx, "o/r", ref); !isRefusal(err, "ref") {
			t.Errorf("ref %q: %v", ref, err)
		}
		if _, err := c.OpenPull(ctx, "o/r", ref, "main", "t", "b", true); !isRefusal(err, "branches") {
			t.Errorf("head %q: %v", ref, err)
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("GitHub was asked: %v", s.calls)
	}
	s.answers["GET /repos/o/r/commits/main"] = func(w http.ResponseWriter, _ []byte) {
		w.Header().Set("Location", "/repositories/99/commits/main")
		w.WriteHeader(http.StatusMovedPermanently)
	}
	if _, err := c.Commit(ctx, "o/r", "main"); !isRefusal(err, "moved") {
		t.Errorf("a redirect: %v", err)
	}
	if last := s.calls[len(s.calls)-1]; strings.Contains(last, "99") {
		t.Errorf("the redirect was followed: %v", s.calls)
	}
}

func TestPullDiffReviews(t *testing.T) {
	c, s := newStandIn(t)
	ctx := context.Background()
	s.answers["GET /repos/o/r/pulls/7"] = say(200, pullJSON("chaz", "open", shaHead))
	s.answers["GET /repos/o/r/compare/"+shaBase+"..."+shaHead] = say(200, "diff --git")
	full := "[" + strings.TrimSuffix(strings.Repeat(`{"state":"COMMENTED"},`, reviewsPerPage), ",") + "]"
	s.answers["GET /repos/o/r/pulls/7/reviews?per_page=100&page=1"] = say(200, full)
	s.answers["GET /repos/o/r/pulls/7/reviews?per_page=100&page=2"] = say(200, `[{"state":"APPROVED","user":{"login":"x"},"commit_id":"`+shaOld+`"}]`)
	p, err := c.Pull(ctx, "o/r", 7)
	if err != nil || p.Author != "chaz" || p.HeadCommit != shaHead || p.Text != "B" {
		t.Fatalf("Pull = %+v, %v", p, err)
	}
	if d, err := c.Diff(ctx, "o/r", p); d != "diff --git" || err != nil {
		t.Errorf("Diff = %q, %v", d, err)
	}
	if rs, err := c.Reviews(ctx, "o/r", 7); err != nil || len(rs) != 101 || rs[100].Commit != shaOld {
		t.Errorf("Reviews = %d, %v", len(rs), err)
	}
}

func TestOpenPull(t *testing.T) {
	c, s := newStandIn(t)
	ctx := context.Background()
	var sent map[string]any
	s.answers["POST /repos/o/r/pulls"] = func(w http.ResponseWriter, body []byte) {
		_ = json.Unmarshal(body, &sent)
		say(201, pullJSON("cogninja", "open", shaHead))(w, nil)
	}
	open := func() (Pull, error) { return c.OpenPull(ctx, "o/r", "feat/x", "main", "T", "B", true) }
	if p, err := open(); err != nil || p.Number != 7 {
		t.Fatalf("OpenPull = %+v, %v", p, err)
	}
	if sent["head"] != "o:feat/x" || sent["base"] != "main" || sent["draft"] != true || sent["body"] != "B" {
		t.Errorf("sent %v", sent)
	}
	s.answers["POST /repos/o/r/pulls"] = say(422, `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for o:feat/x."}]}`)
	if _, err := open(); !isRefusal(err, "already exists") {
		t.Errorf("a second one: %v", err)
	}
	s.answers["POST /repos/o/r/pulls"] = say(502, "")
	if _, err := open(); !errors.Is(err, ErrUnknown) {
		t.Errorf("an unclear answer: %v", err)
	}
}

func TestSubmitReview(t *testing.T) {
	c, s := newStandIn(t)
	ctx := context.Background()
	pull, reviews, post := "GET /repos/o/r/pulls/7", "GET /repos/o/r/pulls/7/reviews?per_page=100&page=1", "POST /repos/o/r/pulls/7/reviews"
	var posts int
	var sent map[string]string
	s.answers[pull] = say(200, pullJSON("chaz", "open", shaHead))
	s.answers[reviews] = say(200, `[]`)
	s.answers[post] = func(w http.ResponseWriter, body []byte) {
		posts++
		_ = json.Unmarshal(body, &sent)
		say(200, `{"id":5,"html_url":"https://x/r5"}`)(w, nil)
	}
	submit := func(commit, event string) (Review, error) {
		return c.SubmitReview(ctx, "o/r", 7, commit, event, "why\nnot")
	}
	if r, err := submit(shaHead, "APPROVE"); err != nil || r.URL != "https://x/r5" || r.State != "APPROVED" {
		t.Fatalf("SubmitReview = %+v, %v", r, err)
	}
	if posts != 1 || sent["commit_id"] != shaHead || sent["event"] != "APPROVE" {
		t.Errorf("posts %d, sent %v", posts, sent)
	}

	// The same one again is found, not made; somebody else's is not Cog's.
	mine := `[{"user":{"login":%q},"state":"APPROVED","commit_id":"` + shaHead + `","body":"why\r\nnot","html_url":"https://x/r4"}]`
	s.answers[reviews] = say(200, fmt.Sprintf(mine, "cogninja"))
	if r, err := submit(shaHead, "APPROVE"); err != nil || r.URL != "https://x/r4" || posts != 1 {
		t.Errorf("again = %+v, %v, posts %d", r, err, posts)
	}
	s.answers[reviews] = say(200, fmt.Sprintf(mine, "other"))
	if _, err := submit(shaHead, "APPROVE"); err != nil || posts != 2 {
		t.Errorf("another's review: %v, posts %d", err, posts)
	}

	if _, err := submit(shaOld, "APPROVE"); !isRefusal(err, "is now at "+shaHead) {
		t.Errorf("an old commit: %v", err)
	}
	s.answers[pull] = say(200, pullJSON("chaz", "closed", shaHead))
	if _, err := submit(shaHead, "APPROVE"); !isRefusal(err, "not open") {
		t.Errorf("a closed one: %v", err)
	}
	s.answers[pull] = say(200, pullJSON("CogNinja", "open", shaHead))
	if _, err := submit(shaHead, "REQUEST_CHANGES"); !isRefusal(err, "no verdict from its author") {
		t.Errorf("its own: %v", err)
	}
	if posts != 2 {
		t.Errorf("a refused review was posted: %d", posts)
	}
	if _, err := submit(shaHead, "COMMENT"); err != nil || posts != 3 {
		t.Errorf("a comment on its own: %v", err)
	}
}
