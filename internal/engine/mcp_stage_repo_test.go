package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/githubrepo"
	"gopkg.in/yaml.v3"
)

const repoTestCommit = "2222222222222222222222222222222222222222"

type fakeRepoHost struct {
	calls []string
	text  string
	err   error
}

func (f *fakeRepoHost) add(a ...any) {
	f.calls = append(f.calls, strings.TrimSpace(fmt.Sprintln(a...)))
}

func (f *fakeRepoHost) Commit(_ context.Context, repo, ref string) (string, error) {
	f.add("commit", repo, ref)
	return repoTestCommit, f.err
}

func (f *fakeRepoHost) Read(_ context.Context, repo, commit, path string) (string, []githubrepo.Entry, error) {
	f.add("read", repo, commit, path)
	return f.text, nil, f.err
}

func (f *fakeRepoHost) Pull(_ context.Context, repo string, n int) (githubrepo.Pull, error) {
	f.add("pull", repo, n)
	return githubrepo.Pull{Number: n, HeadCommit: repoTestCommit}, f.err
}

func (f *fakeRepoHost) Diff(_ context.Context, repo string, p githubrepo.Pull) (string, error) {
	f.add("diff", repo, p.HeadCommit)
	return f.text, f.err
}

func (f *fakeRepoHost) Reviews(_ context.Context, repo string, n int) ([]githubrepo.Review, error) {
	f.add("reviews", repo, n)
	return []githubrepo.Review{}, f.err
}

func (f *fakeRepoHost) OpenPull(_ context.Context, repo, head, base, title, body string, draft bool) (githubrepo.Pull, error) {
	f.add("open", repo, head, base, title, fmt.Sprintf("%q", body), draft)
	return githubrepo.Pull{Number: 7, Draft: draft}, f.err
}

func (f *fakeRepoHost) SubmitReview(_ context.Context, repo string, n int, commit, event, body string) (githubrepo.Review, error) {
	f.add("review", repo, n, commit, event, fmt.Sprintf("%q", body))
	return githubrepo.Review{State: event, Commit: commit}, f.err
}

func newRepoFixture() (*stageRepos, *fakeRepoHost) {
	f := &fakeRepoHost{text: "text"}
	return &stageRepos{host: f, account: "cogninja", clients: []string{stageOAuthDotClient}, repos: []stageRepoConfig{
		{Name: "myrgic/game", Allow: []string{stageRepoOpenPull, stageRepoReview}},
		{Name: "myrgic/notes"},
	}}, f
}

// callAll calls the five tools on repo as ctx and returns their errors by name.
func (d *stageRepos) callAll(ctx context.Context, repo string) map[string]error {
	out := map[string]error{}
	_, _, out["repo_list"] = d.list(ctx, nil, struct{}{})
	_, _, out["repo_read"] = d.read(ctx, nil, repoReadInput{Repo: repo, Ref: "main", Path: "README.md"})
	_, _, out["repo_pull"] = d.pull(ctx, nil, repoPullInput{Repo: repo, PR: 7})
	_, _, out["repo_open_pull"] = d.openPull(ctx, nil, repoOpenPullInput{Repo: repo, Head: "work", Base: "main", Title: "T", Text: "B"})
	_, _, out["repo_review"] = d.review(ctx, nil, repoReviewInput{Repo: repo, PR: 7, Commit: repoTestCommit, Verdict: "pass", Text: "B"})
	return out
}

func TestStageRepo_WhoMayCall(t *testing.T) {
	d, f := newRepoFixture()
	for name, ctx := range map[string]context.Context{
		"no caller":            context.Background(),
		"claude.ai":            keyOwnerSeat(stageOAuthClaudeAIClient),
		"an unlisted seat":     keyOwnerSeat(stageOAuthDuetClient),
		"the page":             keyOwnerSeat(stageOAuthStageWebClient),
		"a seat without grant": withStageAttribution(context.Background(), StageAttribution{ClientID: stageOAuthDotClient}),
	} {
		for tool, err := range d.callAll(ctx, "myrgic/game") {
			if err == nil || err.Error() != stageRepoNotSeat {
				t.Errorf("%s: %s = %v, want the refusal", name, tool, err)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused caller reached GitHub: %v", f.calls)
	}
	for tool, err := range d.callAll(keyOwnerSeat(stageOAuthDotClient), "Myrgic/Game") {
		if err != nil {
			t.Errorf("the listed seat: %s = %v", tool, err)
		}
	}
	for _, c := range f.calls {
		if !strings.Contains(c, " myrgic/game ") {
			t.Errorf("call %q does not use the name the owner wrote", c)
		}
	}
	for tool, err := range (*stageRepos)(nil).callAll(keyOwnerSeat(stageOAuthDotClient), "myrgic/game") {
		if err == nil || err.Error() != stageRepoOff {
			t.Errorf("not set up: %s = %v", tool, err)
		}
	}
}

func TestStageRepo_WhatIsAllowed(t *testing.T) {
	d, f := newRepoFixture()
	ctx := keyOwnerSeat(stageOAuthDotClient)
	for tool, err := range d.callAll(ctx, "myrgic/other") {
		if tool != "repo_list" && (err == nil || err.Error() != stageRepoNotListed) {
			t.Errorf("a repository not listed: %s = %v", tool, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("GitHub was reached: %v", f.calls)
	}
	for tool, err := range d.callAll(ctx, "myrgic/notes") {
		write := tool == "repo_open_pull" || tool == "repo_review"
		if write && (err == nil || err.Error() != stageRepoNotAllow) || !write && err != nil {
			t.Errorf("a repository for reading: %s = %v", tool, err)
		}
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "open") || strings.HasPrefix(c, "review ") {
			t.Errorf("a refused call reached GitHub: %v", c)
		}
	}
	_, out, err := d.list(ctx, nil, struct{}{})
	if got := fmt.Sprint(out); err != nil || got != "{cogninja [{myrgic/game [read open_pull review]} {myrgic/notes [read]}]}" {
		t.Errorf("list = %s, %v", got, err)
	}
}

func TestStageRepo_SignedAsCog(t *testing.T) {
	d, f := newRepoFixture()
	ctx := keyOwnerSeat(stageOAuthDotClient)
	for _, text := range []string{"B", " B\n\nSigned: Cog\n"} {
		f.calls = nil
		if _, _, err := d.openPull(ctx, nil, repoOpenPullInput{Repo: "myrgic/game", Head: "work", Base: "main", Title: "T", Text: text}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.review(ctx, nil, repoReviewInput{Repo: "myrgic/game", PR: 7, Commit: repoTestCommit, Verdict: "block", Text: text}); err != nil {
			t.Fatal(err)
		}
		want := []string{`open myrgic/game work main T "B\n\nSigned: Cog" true`,
			`review myrgic/game 7 ` + repoTestCommit + ` REQUEST_CHANGES "B\n\nSigned: Cog"`}
		if !slices.Equal(f.calls, want) {
			t.Errorf("calls = %q", f.calls)
		}
	}
	// An empty text stays empty, so that it is refused and not only a signature.
	if got := signedAsCog(" Signed: Cog "); got != "" {
		t.Errorf("signed nothing: %q", got)
	}
	f.calls = nil
	for _, in := range []repoReviewInput{{Commit: repoTestCommit, Verdict: "approve"}, {Commit: "2222222", Verdict: "pass"}} {
		in.Repo, in.PR, in.Text = "myrgic/game", 7, "B"
		if _, _, err := d.review(ctx, nil, in); err == nil {
			t.Errorf("%+v was taken", in)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %q", f.calls)
	}
}

func TestStageRepo_PagesAndErrors(t *testing.T) {
	d, f := newRepoFixture()
	ctx := keyOwnerSeat(stageOAuthDotClient)
	f.text = strings.Repeat("ä", stageRepoPageRunes) + "end"
	_, first, err := d.read(ctx, nil, repoReadInput{Repo: "myrgic/game", Ref: "main", Path: "f"})
	if err != nil || first.NextOffset != stageRepoPageRunes || first.TotalChars != stageRepoPageRunes+3 || first.Commit != repoTestCommit {
		t.Fatalf("first page: next %d, total %d, %v", first.NextOffset, first.TotalChars, err)
	}
	_, last, err := d.pull(ctx, nil, repoPullInput{Repo: "myrgic/game", PR: 7, Offset: first.NextOffset})
	if err != nil || last.Diff != "end" || last.NextOffset != 0 {
		t.Errorf("last page = %q, next %d, %v", last.Diff, last.NextOffset, err)
	}
	if _, _, err := d.read(ctx, nil, repoReadInput{Repo: "myrgic/game", Ref: "main", Offset: -1}); err == nil {
		t.Error("a negative offset was taken")
	}
	for inner, want := range map[error]string{
		errors.New("token_command: secret detail"):          stageRepoFailed,
		fmt.Errorf("%w: status 502", githubrepo.ErrUnknown): stageRepoUnknown,
	} {
		f.err = inner
		for tool, err := range d.callAll(ctx, "myrgic/game") {
			if tool != "repo_list" && (err == nil || err.Error() != want) {
				t.Errorf("%s = %v, want %q", tool, err, want)
			}
		}
	}
}

func TestStageRepo_Config(t *testing.T) {
	var s kernelConfigSection
	if err := yaml.Unmarshal([]byte(`
stage_repos:
  account: cogninja
  token_command: [gh, auth, token, --user, cogninja]
  clients: [`+stageOAuthDotClient+`, `+stageOAuthClaudeAIClient+`, `+stageOAuthStageWebClient+`]
  repos:
    - {name: myrgic/game, allow: [review, merge]}
    - {name: Myrgic/Game, allow: [open_pull]}
    - {name: "myrgic/.."}
`), &s); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	applyKernelSection(&cfg, s)
	d := newStageRepos(cfg.StageRepos, t.TempDir())
	if d == nil || !slices.Equal(d.clients, []string{stageOAuthDotClient}) ||
		len(d.repos) != 1 || !slices.Equal(d.repos[0].Allow, []string{stageRepoReview}) {
		t.Fatalf("config = %+v", d)
	}
	if newStageRepos(nil, "") != nil || newStageRepos(&stageReposConfigSection{Account: "cogninja"}, "") != nil {
		t.Error("a block that cannot work turned the tools on")
	}
}

func TestStageRepo_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	stage := string(MCPToolSetStage)
	listed := map[string]*mcp.Tool{}
	for _, tool := range listToolsAs(t, srv.URL, &stage) {
		listed[tool.Name] = tool
	}
	for _, name := range stageRepoToolNames {
		if tool := listed[name]; tool == nil {
			t.Errorf("%s is not listed", name)
		} else if tool.Annotations.ReadOnlyHint == (name == "repo_open_pull" || name == "repo_review") {
			t.Errorf("%s: readOnlyHint = %v", name, tool.Annotations.ReadOnlyHint)
		}
	}
	// An operator's session lists every scoped tool, and is refused these.
	res, err := connectAs(t, srv.URL, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "repo_list", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if b := asJSONValue(t, res); !res.IsError || !strings.Contains(fmt.Sprint(b), "nothing was done") {
		t.Errorf("an operator's call = %v", b)
	}
}
