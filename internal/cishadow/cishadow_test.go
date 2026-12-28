package cishadow

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepoWorkflowParses(t *testing.T) {
	w, err := LoadWorkflow(filepath.Join("..", "..", DeclPath))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range w.Jobs {
		names = append(names, j.Name)
	}
	// The jobs keep the names of the required checks they mirror.
	if got := strings.Join(names, ","); got != "build,test,lint,e2e" {
		t.Fatalf("jobs %s", got)
	}
}

const okDecl = `
workflow "ci" {
  version = 1
  status  = "prototype"
  on      = ["push.main"]
  runs_on {
    prefer = ["kernel"]
  }
  job "a" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
  deliver "local" {
    path = ".cog/ci-shadow"
  }
}
`

func TestParseRefuses(t *testing.T) {
	cases := map[string]string{
		"not a prototype":     strings.Replace(okDecl, `"prototype"`, `"active"`, 1),
		"delivers elsewhere":  strings.Replace(okDecl, `deliver "local"`, `deliver "github"`, 1),
		"other path":          strings.Replace(okDecl, `".cog/ci-shadow"`, `"/tmp/x"`, 1),
		"extra block":         okDecl + "\nprovider \"x\" {}\n",
		"second workflow":     okDecl + strings.Replace(okDecl, `"ci"`, `"ci2"`, 1),
		"wrong label":         strings.Replace(okDecl, `workflow "ci"`, `workflow "other"`, 1),
		"unknown trigger":     strings.Replace(okDecl, `"push.main"`, `"pull_request"`, 1),
		"unknown runner":      strings.Replace(okDecl, `["kernel"]`, `["somewhere"]`, 1),
		"bad timeout":         strings.Replace(okDecl, `"1m"`, `"forever"`, 1),
		"timeout too long":    strings.Replace(okDecl, `"1m"`, `"3h"`, 1),
		"interpolation":       strings.Replace(okDecl, `"true"`, `"echo ${env.HOME}"`, 1),
		"needs a later job":   strings.Replace(okDecl, `timeout = "1m"`, "timeout = \"1m\"\n    needs = [\"b\"]", 1),
		"tool is a path":      strings.Replace(okDecl, `timeout = "1m"`, "timeout = \"1m\"\n    requires = [\"/bin/sh\"]", 1),
		"unknown attribute":   strings.Replace(okDecl, `timeout = "1m"`, "timeout = \"1m\"\n    env = \"x\"", 1),
		"number for a string": strings.Replace(okDecl, `"1m"`, `60`, 1),
	}
	if _, err := ParseWorkflow([]byte(okDecl), "ok.hcl"); err != nil {
		t.Fatalf("the control declaration is refused: %v", err)
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseWorkflow([]byte(src), "x.hcl"); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestCheckRunnerEnv(t *testing.T) {
	if err := CheckRunnerEnv([]string{"PATH=/bin", "HOME=/h", "LANG=C"}); err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"GH_TOKEN=x", "GITHUB_TOKEN=x", "CLAUDE_CODE_OAUTH_TOKEN=x", "AWS_SECRET_ACCESS_KEY=x", "OPENROUTER_API_KEY=x", "SSH_AUTH_SOCK=/s", "MY_PAT=x"} {
		if err := CheckRunnerEnv([]string{"PATH=/bin", kv}); err == nil {
			t.Errorf("%s accepted", kv)
		} else if strings.Contains(err.Error(), "=x") {
			t.Errorf("message shows a value: %v", err)
		}
	}
}

func run(id int64, name, app, conclusion string) CheckRun {
	r := CheckRun{ID: id, Name: name, Status: "completed", Conclusion: conclusion}
	r.App.Slug = app
	return r
}

func TestCompare(t *testing.T) {
	now := time.Unix(0, 0)
	jobs := []JobResult{{Name: "build", Status: StatusSuccess}, {Name: "test", Status: StatusFailure}}
	t.Run("match", func(t *testing.T) {
		c := compare(jobs, []CheckRun{run(1, "build", ActionsApp, "success"), run(2, "test", ActionsApp, "failure")}, true, now)
		if c.Verdict != VerdictMatch {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		c := compare(jobs, []CheckRun{run(1, "build", ActionsApp, "success"), run(2, "test", ActionsApp, "success")}, true, now)
		if c.Verdict != VerdictMismatch || c.Jobs[1].Verdict != VerdictMismatch {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("rerun wins", func(t *testing.T) {
		c := compare(jobs, []CheckRun{run(1, "build", ActionsApp, "failure"), run(5, "build", ActionsApp, "success"), run(2, "test", ActionsApp, "failure")}, true, now)
		if c.Verdict != VerdictMatch || c.Jobs[0].ActionsRunID != 5 {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("other app ignored", func(t *testing.T) {
		// A status posted by any other account under the same name is not
		// Actions' result.
		c := compare(jobs, []CheckRun{run(9, "build", "someone-else", "success"), run(2, "test", ActionsApp, "failure")}, true, now)
		if c.Jobs[0].Verdict != VerdictActionsMissing || c.Verdict != VerdictIncomplete {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("still running is missing", func(t *testing.T) {
		r := run(1, "build", ActionsApp, "")
		r.Status = "in_progress"
		c := compare(jobs[:1], []CheckRun{r}, true, now)
		if c.Jobs[0].Verdict != VerdictActionsMissing {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("no result", func(t *testing.T) {
		c := compare([]JobResult{{Name: "lint", Status: StatusUnavailable}}, []CheckRun{run(1, "lint", ActionsApp, "success")}, true, now)
		if c.Jobs[0].Verdict != VerdictNoResult || c.Verdict != VerdictIncomplete {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("actions non-result", func(t *testing.T) {
		for _, concl := range []string{"cancelled", "skipped", "neutral", "action_required", "stale"} {
			c := compare(jobs[:1], []CheckRun{run(1, "build", ActionsApp, concl)}, true, now)
			if c.Jobs[0].Verdict != VerdictActionsMissing {
				t.Errorf("%s: %+v", concl, c.Jobs[0])
			}
		}
		c := compare(jobs[1:], []CheckRun{run(1, "test", ActionsApp, "timed_out")}, true, now)
		if c.Jobs[0].Verdict != VerdictMatch {
			t.Errorf("timed_out: %+v", c.Jobs[0])
		}
	})
	t.Run("pages unread", func(t *testing.T) {
		c := compare(jobs, []CheckRun{run(1, "build", ActionsApp, "success"), run(2, "test", ActionsApp, "failure")}, false, now)
		if c.Verdict != VerdictIncomplete {
			t.Fatalf("%+v", c)
		}
	})
}

// fixture is a git repository with a main branch, made for one test.
type fixture struct {
	t   *testing.T
	dir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	f := &fixture{t: t, dir: t.TempDir()}
	f.git("init", "-q", "-b", "main")
	return f
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = f.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.dir, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) commit(decl string, files map[string]string) string {
	f.t.Helper()
	if decl != "" {
		files = mergeFiles(files, map[string]string{DeclPath: decl})
	}
	for name, body := range files {
		p := filepath.Join(f.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", "c")
	return f.git("rev-parse", "HEAD")
}

func mergeFiles(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func decl(jobs string) string {
	return `workflow "ci" {
  version = 1
  status  = "prototype"
  on      = ["push.main"]
  runs_on {
    prefer = ["kernel"]
  }
` + jobs + `
  deliver "local" {
    path = ".cog/ci-shadow"
  }
}
`
}

func (f *fixture) config() Config {
	cache := f.t.TempDir()
	return Config{
		Repo:     "example/repo",
		Source:   f.dir,
		WorkDir:  filepath.Join(cache, "work"),
		CacheDir: cache,
		TempDir:  f.t.TempDir(),
		Path:     os.Getenv("PATH"),
		Environ:  func() []string { return []string{"PATH=/usr/bin:/bin"} },
	}
}

func byName(rec Record) map[string]JobResult {
	m := map[string]JobResult{}
	for _, j := range rec.Jobs {
		m[j.Name] = j
	}
	return m
}

func TestRunJobs(t *testing.T) {
	f := newFixture(t)
	t.Setenv("CISHADOW_LEAK_PROBE", "leaked")
	wantTmp := t.TempDir()
	sha := f.commit(decl(strings.ReplaceAll(`
  job "ok" {
    timeout = "1m"
    step "file" {
      run = "test -f marker"
    }
    step "env" {
      run = "test -z \"$CISHADOW_LEAK_PROBE\" && test \"$TMPDIR\" = \"WANT_TMP\" && case \"$HOME\" in */ok/home) ;; *) exit 1 ;; esac"
    }
    step "dirty" {
      run = "touch made-by-ok"
    }
  }
  job "fresh" {
    timeout = "1m"
    step "clean" {
      run = "test ! -e made-by-ok"
    }
  }
  job "bad" {
    timeout = "1m"
    step "first" {
      run = "echo before; exit 4"
    }
    step "never" {
      run = "touch never-ran"
    }
  }
  job "after_bad" {
    timeout = "1m"
    needs   = ["bad"]
    step "s" {
      run = "true"
    }
  }
  job "after_ok" {
    timeout = "1m"
    needs   = ["ok"]
    step "s" {
      run = "true"
    }
  }
  job "no_tool" {
    timeout  = "1m"
    requires = ["definitely-not-a-program-cishadow"]
    step "s" {
      run = "true"
    }
  }
  job "slow" {
    timeout = "1s"
    step "hang" {
      run = "sleep 30 & sleep 30"
    }
  }
`, "WANT_TMP", wantTmp)), map[string]string{"marker": "x"})

	cfg := f.config()
	cfg.TempDir = wantTmp
	start := time.Now()
	rec, err := Run(context.Background(), cfg, sha)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("the timeout did not stop the slow job (took %s)", time.Since(start))
	}
	if rec.SHA != sha || rec.BranchTip != sha {
		t.Fatalf("sha %s tip %s, want %s", rec.SHA, rec.BranchTip, sha)
	}
	got := byName(rec)
	want := map[string]string{
		"ok": StatusSuccess, "fresh": StatusSuccess, "bad": StatusFailure,
		"after_bad": StatusSkipped, "after_ok": StatusSuccess,
		"no_tool": StatusUnavailable, "slow": StatusTimeout,
	}
	for name, status := range want {
		if got[name].Status != status {
			t.Errorf("job %s: %s (%s), want %s; tail %q", name, got[name].Status, got[name].Note, status, got[name].Tail)
		}
	}
	if got["slow"].Seconds < 1 {
		t.Errorf("slow job took %.2fs by the record", got["slow"].Seconds)
	}
	if got["bad"].FailedStep != "first" {
		t.Errorf("bad failed at %q", got["bad"].FailedStep)
	}
	if !containsLine(got["bad"].Tail, "before") {
		t.Errorf("tail %q", got["bad"].Tail)
	}
	if rec.Passed() {
		t.Error("Passed with failing jobs")
	}
	if entries, _ := os.ReadDir(filepath.Join(f.config().WorkDir)); len(entries) != 0 {
		t.Errorf("work dir not cleaned: %v", entries)
	}
}

func containsLine(lines []string, s string) bool {
	for _, l := range lines {
		if l == s {
			return true
		}
	}
	return false
}

func TestRunReadsDeclarationFromTip(t *testing.T) {
	f := newFixture(t)
	old := f.commit(decl(`
  job "a" {
    timeout = "1m"
    step "s" {
      run = "exit 1"
    }
  }
`), nil)
	f.commit(decl(`
  job "a" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
`), nil)
	rec, err := Run(context.Background(), f.config(), old)
	if err != nil {
		t.Fatal(err)
	}
	if rec.SHA != old || byName(rec)["a"].Status != StatusSuccess {
		t.Fatalf("ran %s with %+v: the commit's own declaration was used", rec.SHA, rec.Jobs)
	}
}

func TestRunRefuses(t *testing.T) {
	f := newFixture(t)
	f.commit(decl(`
  job "a" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
`), nil)
	f.git("checkout", "-q", "-b", "feature")
	side := f.commit("", map[string]string{"x": "y"})
	f.git("checkout", "-q", "main")

	t.Run("commit not on the branch", func(t *testing.T) {
		if _, err := Run(context.Background(), f.config(), side); err == nil {
			t.Fatal("ran a commit that is not on main")
		}
	})
	t.Run("commit dropped from the branch", func(t *testing.T) {
		// A commit the mirror fetched while it was on main, then main was
		// rewritten: its objects stay in the mirror but it is not on main.
		g := newFixture(t)
		jobs := `
  job "a" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
`
		base := g.commit(decl(jobs), nil)
		dropped := g.commit("", map[string]string{"x": "1"})
		cfg := g.config()
		if _, err := Run(context.Background(), cfg, dropped); err != nil {
			t.Fatal(err)
		}
		g.git("reset", "-q", "--hard", base)
		g.commit("", map[string]string{"x": "2"})
		if _, err := Run(context.Background(), cfg, dropped); err == nil || !strings.Contains(err.Error(), "not on main") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("credential in the environment", func(t *testing.T) {
		cfg := f.config()
		cfg.Environ = func() []string { return []string{"PATH=/bin", "GH_TOKEN=fake"} }
		if _, err := Run(context.Background(), cfg, ""); err == nil || !strings.Contains(err.Error(), "GH_TOKEN") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("option-like commit", func(t *testing.T) {
		if _, err := Run(context.Background(), f.config(), "--upload-pack=x"); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("unknown job", func(t *testing.T) {
		cfg := f.config()
		cfg.Jobs = []string{"nope"}
		if _, err := Run(context.Background(), cfg, ""); err == nil {
			t.Fatal("accepted")
		}
	})
}

func TestWriteRecord(t *testing.T) {
	root := t.TempDir()
	rec := Record{Schema: RecordSchema, SHA: strings.Repeat("a", 40), Jobs: []JobResult{{Name: "a", Status: StatusSuccess}}}
	path, err := WriteRecord(root, rec)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var back Record
	if err := json.Unmarshal(raw, &back); err != nil || back.SHA != rec.SHA {
		t.Fatalf("%v %+v", err, back)
	}

	evil := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(evil, ".cog"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(evil, ".cog", "ci-shadow")); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteRecord(evil, rec); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside: %v", entries)
	}
	if _, err := WriteRecord(root, Record{SHA: "abc"}); err == nil {
		t.Fatal("wrote a record with a short id")
	}
}

type fakeGetter struct {
	pages [][]byte
	paths []string
}

func (f *fakeGetter) Get(_ context.Context, path string) ([]byte, bool, error) {
	f.paths = append(f.paths, path)
	n := len(f.paths)
	if n > len(f.pages) {
		return []byte(`{"total_count":0,"check_runs":[]}`), false, nil
	}
	return f.pages[n-1], n < len(f.pages), nil
}

func TestFetchCheckRuns(t *testing.T) {
	sha := strings.Repeat("b", 40)
	f := &fakeGetter{pages: [][]byte{
		[]byte(`{"total_count":2,"check_runs":[{"id":1,"name":"build","status":"completed","conclusion":"success","app":{"slug":"github-actions"}}]}`),
		// A list that shifts between pages repeats a run; it counts once.
		[]byte(`{"total_count":2,"check_runs":[{"id":1,"name":"build"},{"id":2,"name":"test"}]}`),
	}}
	runs, complete, err := FetchCheckRuns(context.Background(), f, "o/r", sha, 5)
	if err != nil || len(runs) != 2 || !complete {
		t.Fatalf("%v %d %v", err, len(runs), complete)
	}
	if !strings.HasPrefix(f.paths[0], "/repos/o/r/commits/"+sha+"/check-runs?filter=all") {
		t.Fatalf("path %s", f.paths[0])
	}
	for _, bad := range []string{"o/..", "o", "o/r/x"} {
		if _, _, err := FetchCheckRuns(context.Background(), f, bad, sha, 5); err == nil {
			t.Errorf("repo %q accepted", bad)
		}
	}
	if _, _, err := FetchCheckRuns(context.Background(), f, "o/r", "main", 5); err == nil {
		t.Error("a branch name accepted as a commit")
	}
}

type recordingTransport struct{ called bool }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.called = true
	return nil, errors.New("not reached in this test")
}

func TestReaderOnlyReads(t *testing.T) {
	rt := &recordingTransport{}
	c := GitHubReader{Client: &http.Client{Transport: rt}}.client()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "https://api.github.com/repos/o/r/statuses/x", nil),
		httptest.NewRequest(http.MethodGet, "https://example.invalid/x", nil),
		httptest.NewRequest(http.MethodGet, "http://api.github.com/x", nil),
	} {
		req.RequestURI = ""
		if _, err := c.Do(req); err == nil {
			t.Errorf("%s %s allowed", req.Method, req.URL)
		}
	}
	if rt.called {
		t.Fatal("a refused request reached the network transport")
	}
}

// TestOnlyTheToolImportsCishadow keeps the prototype out of the kernel: only
// its command may import it.
func TestOnlyTheToolImportsCishadow(t *testing.T) {
	const self = "github.com/myrgic/cogos/internal/cishadow"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sawTool := false
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "_legacy", "vendor", ".gocache":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("%s: cannot parse: %v", p, err)
			return nil
		}
		for _, im := range f.Imports {
			if strings.Trim(im.Path.Value, `"`) != self {
				continue
			}
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			if filepath.ToSlash(rel) != "cmd/cog-ci-shadow" {
				t.Errorf("%s imports the CI shadow prototype; only cmd/cog-ci-shadow may", p)
			} else {
				sawTool = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawTool {
		t.Fatal("the walk never saw cmd/cog-ci-shadow; the guard is not looking where it should")
	}
}

func TestRunShellMissing(t *testing.T) {
	f := newFixture(t)
	sha := f.commit(decl(`
  job "a" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
`), nil)
	cfg := f.config()
	cfg.Shell = filepath.Join(t.TempDir(), "no-such-shell")
	rec, err := Run(context.Background(), cfg, sha)
	if err != nil {
		t.Fatal(err)
	}
	if got := byName(rec)["a"].Status; got != StatusError {
		t.Fatalf("a step whose shell never started: %s, want %s", got, StatusError)
	}
}

func TestCheckOutsideTemp(t *testing.T) {
	temp := t.TempDir()
	other := t.TempDir()
	inside := filepath.Join(temp, "work")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	dotted := filepath.Join(temp, "..x")
	if err := os.Mkdir(dotted, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling := temp + "-work"
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sibling) })
	for _, w := range []string{other, sibling} {
		if err := checkOutsideTemp(w, temp); err != nil {
			t.Errorf("%s refused: %v", w, err)
		}
	}
	for _, w := range []string{temp, inside, dotted} {
		if err := checkOutsideTemp(w, temp); err == nil {
			t.Errorf("%s accepted inside %s", w, temp)
		}
	}
	// Run refuses such a work dir before it makes a run folder in it.
	f := newFixture(t)
	sha := f.commit(decl(`
  job "j" {
    timeout = "1m"
    step "s" {
      run = "true"
    }
  }
`), nil)
	cfg := f.config()
	cfg.WorkDir = inside
	cfg.TempDir = temp
	if _, err := Run(context.Background(), cfg, sha); err == nil || !strings.Contains(err.Error(), "inside the temp directory") {
		t.Fatalf("Run with the work dir inside the temp dir: %v", err)
	}
	if ents, _ := os.ReadDir(inside); len(ents) != 0 {
		t.Fatalf("Run made %d entries in a refused work dir", len(ents))
	}
}
