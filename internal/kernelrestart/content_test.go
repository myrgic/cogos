//go:build !windows

package kernelrestart

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRepo is a small repository built in a test.
type gitRepo struct {
	t   *testing.T
	dir string
	env []string
}

func newGitRepo(t *testing.T, files map[string]string) *gitRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	r := &gitRepo{t: t, dir: t.TempDir(), env: append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")}
	r.git("init", "-q", "-b", "main")
	r.write(files)
	r.commit("base")
	return r
}

func (r *gitRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// write writes files; an empty content removes the file.
func (r *gitRepo) write(files map[string]string) {
	r.t.Helper()
	for name, body := range files {
		p := filepath.Join(r.dir, name)
		if body == "" {
			if err := os.Remove(p); err != nil {
				r.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *gitRepo) commit(msg string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func (r *gitRepo) checkout(target string) gitCheckout {
	return gitCheckout{dir: r.dir, target: target, env: r.env}
}

const (
	engineA = "package engine\n\nvar x = 1\n\nfunc init() { x = 2 }\n"
	engineB = "package engine\n\nfunc b() int { return x }\n"
	// A cgo file that no build takes today.
	native = "//go:build cgo && never\n\npackage engine\n\n// int one(void) { return 1; }\nimport \"C\"\n"
)

func baseTree() map[string]string {
	return map[string]string{
		"go.mod":                        "module example\n\ngo 1.22\n",
		"README.md":                     "readme\n",
		"internal/engine/a.go":          engineA,
		"internal/engine/b.go":          engineB,
		"internal/engine/native.go":     native,
		"internal/engine/x_test.go":     "package engine\n\nfunc helperT() {}\n",
		"internal/kernelrestart/k.go":   "package kernelrestart\n\nvar k = 1\n",
		"internal/kernelrestart/doc.go": "package kernelrestart\n\nvar doc = `\nnothing here\n`\n",
		"other/o.go":                    "package other\n\nfunc o() {}\n",
		"internal/engine/n.md":          "package engine\n\nfunc helper() {}\n",
		"notes.txt":                     "package engine\n\nfunc fromNotes() {}\n",
	}
}

// mergeCase is a pull request made on a branch and merged into main with a
// merge commit, after main moved on.
type mergeCase struct {
	name string
	pr   func(r *gitRepo) // makes the branch's change, uncommitted
	// merge, when set, makes the merge commit in place of a clean merge.
	merge func(r *gitRepo) string
	want  string // "" for a merge that passes
}

func (c mergeCase) build(t *testing.T) (*gitRepo, string) {
	r := newGitRepo(t, baseTree())
	r.git("checkout", "-q", "-b", "pr")
	c.pr(r)
	r.commit("pr")
	r.git("checkout", "-q", "main")
	r.write(map[string]string{"README.md": "readme, moved on\n"})
	r.commit("main moves on")
	if c.merge != nil {
		return r, c.merge(r)
	}
	r.git("merge", "-q", "--no-ff", "--no-edit", "pr")
	return r, r.git("rev-parse", "HEAD")
}

func files(f map[string]string) func(*gitRepo) { return func(r *gitRepo) { r.write(f) } }

func gitDo(args ...string) func(*gitRepo) { return func(r *gitRepo) { r.git(args...) } }

func TestCheckMerges(t *testing.T) {
	for _, c := range []mergeCase{
		{name: "a clean change", pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"})},
		{name: "a new Go file", pr: files(map[string]string{"internal/engine/d.go": "package engine\n\nvar f = func() { b() }\n"})},
		{name: "an init outside the two packages", pr: files(map[string]string{"other/o.go": "package other\n\nfunc init() {}\n"})},
		{name: "an init moved to another file", pr: files(map[string]string{
			"internal/engine/a.go": "package engine\n\nvar x = 1\n",
			"internal/engine/b.go": engineB + "\nfunc init() { x = 2 }\n"})},
		{name: "an init in a test", pr: files(map[string]string{"internal/engine/y_test.go": "package engine\n\nfunc init() { x = 3 }\n"})},
		{name: "a Go file renamed in its package", pr: gitDo("mv", "internal/engine/b.go", "internal/engine/c.go")},

		// (a) load-time code in engine or kernelrestart
		{name: "adds an init", pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc init() { x = 3 }\n"}),
			want: "adds or changes a func init, or a package variable whose initializer calls a function, in internal/engine"},
		{name: "changes an init", pr: files(map[string]string{"internal/engine/a.go": strings.Replace(engineA, "x = 2", "x = 3", 1)}),
			want: "in internal/engine"},
		{name: "a variable that calls", pr: files(map[string]string{"internal/kernelrestart/k.go": "package kernelrestart\n\nvar k = setup()\n\nfunc setup() int { return 1 }\n"}),
			want: "in internal/kernelrestart"},
		{name: "a raw string opened outside the change", pr: files(map[string]string{
			"internal/kernelrestart/doc.go": "package kernelrestart\n\nvar doc = ``\n\nfunc init() { k = 2 }\n\nvar _ = ``\n"}),
			want: "in internal/kernelrestart"},
		{name: "a new file with an init", pr: files(map[string]string{"internal/engine/sub/s.go": "package sub\n\nfunc init() {}\n"}),
			want: "in internal/engine/sub"},

		// (b) linkname anywhere
		{name: "a linkname outside the two packages", pr: files(map[string]string{
			"other/o.go": "package other\n\nimport _ \"unsafe\"\n\n//go:linkname now runtime.nanotime\nfunc now() int64\n"}),
			want: "adds a //go:linkname directive to other/o.go"},

		// (c) cgo
		{name: "a cgo file retargeted", pr: files(map[string]string{"internal/engine/native.go": strings.Replace(native, "cgo && never", "cgo", 1)}),
			want: "changes internal/engine/native.go, which uses cgo"},
		{name: "a cgo file edited", pr: files(map[string]string{"internal/engine/native.go": native + "\n// more\n"}),
			want: "which uses cgo"},
		{name: "cgo taken out", pr: files(map[string]string{"internal/engine/native.go": "package engine\n"}),
			want: "changes internal/engine/native.go, which uses cgo"},
		{name: "a new import of C", pr: files(map[string]string{"other/o.go": "package other\n\n// void f(void) {}\nimport \"C\"\n"}),
			want: "changes other/o.go, which uses cgo"},
		{name: "a constraint that names cgo", pr: files(map[string]string{"other/p.go": "//go:build !cgo\n\npackage other\n"}),
			want: "which uses cgo"},

		// (d) symbolic links and submodules
		{name: "a new symbolic link", pr: func(r *gitRepo) {
			if err := os.Symlink("a.go", filepath.Join(r.dir, "internal/engine/l.go")); err != nil {
				t.Fatal(err)
			}
		}, want: "is or becomes a symbolic link or a submodule"},
		{name: "a file turned into a link", pr: func(r *gitRepo) {
			r.write(map[string]string{"other/o.go": ""})
			if err := os.Symlink("../internal/engine/a.go", filepath.Join(r.dir, "other/o.go")); err != nil {
				t.Fatal(err)
			}
		}, want: "is or becomes a symbolic link"},
		{name: "a submodule", pr: func(r *gitRepo) {
			// An empty directory, so that adding what changed keeps the submodule.
			if err := os.Mkdir(filepath.Join(r.dir, "internal/engine/mod"), 0o755); err != nil {
				t.Fatal(err)
			}
			r.git("update-index", "--add", "--cacheinfo", "160000,"+r.git("rev-parse", "HEAD")+",internal/engine/mod")
		}, want: "or a submodule"},

		// (e) what arrives as a Go file
		{name: "a markdown file renamed to Go", pr: gitDo("mv", "internal/engine/n.md", "internal/engine/n.go"),
			want: "turns internal/engine/n.md into the Go file internal/engine/n.go"},
		{name: "a test renamed to a non-test", pr: gitDo("mv", "internal/engine/x_test.go", "internal/engine/x.go"),
			want: "turns internal/engine/x_test.go into the Go file internal/engine/x.go"},
		{name: "a Go file moved across packages", pr: gitDo("mv", "other/o.go", "internal/engine/o.go"),
			want: "turns other/o.go into the Go file"},
		{name: "a text file copied to Go", pr: files(map[string]string{"internal/engine/notes.go": baseTree()["notes.txt"]}),
			want: "turns notes.txt into the Go file internal/engine/notes.go"},

		// (f) the merge itself
		{name: "an evil merge", pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"}),
			merge: func(r *gitRepo) string {
				r.git("merge", "-q", "--no-ff", "--no-commit", "pr")
				r.write(map[string]string{"other/o.go": "package other\n\nfunc o() { /* not in the PR */ }\n"})
				return r.commit("merge")
			}, want: "holds changes that merging its two parents does not make"},
		{name: "a conflict resolved by hand", pr: files(map[string]string{"README.md": "readme, from the PR\n"}),
			merge: func(r *gitRepo) string {
				cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "merge", "-q", "--no-ff", "pr")
				cmd.Dir, cmd.Env = r.dir, r.env
				if cmd.Run() == nil {
					t.Fatal("the merge did not conflict")
				}
				r.write(map[string]string{"README.md": "readme, resolved\n"})
				return r.commit("merge")
			}, want: "was merged by hand over a conflict"},

		// files that are not Go and build files
		{name: "assembly", pr: files(map[string]string{"internal/engine/asm_amd64.s": "TEXT ·f(SB),0,$0\n"}),
			want: "changes internal/engine/asm_amd64.s, which the Go build compiles or reads"},
		{name: "a C file", pr: files(map[string]string{"other/x.c": "int x;\n"}), want: "changes other/x.c"},
		{name: "a nested go.mod", pr: files(map[string]string{"tools/sub/go.mod": "module sub\n"}), want: "changes tools/sub/go.mod"},
		{name: "the root go.mod", pr: files(map[string]string{"go.mod": "module example\n\ngo 1.23\n"}), want: "changes go.mod"},
		{name: "vendor", pr: files(map[string]string{"vendor/modules.txt": "# x\n"}), want: "changes vendor/modules.txt"},
		{name: "a Go file that does not parse", pr: files(map[string]string{"internal/engine/b.go": "package engine\n\nfunc {\n"}),
			want: "changes internal/engine/b.go, which does not parse as Go"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, m := c.build(t)
			err := r.checkout(m).CheckMerges(context.Background(), []Merge{{PR: 7, Commit: m, Ledger: true}})
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want == "":
			case err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "PR 7 ") ||
				!strings.Contains(err.Error(), "it has to go live by hand"):
				t.Fatalf("got %v, want %q", err, c.want)
			case !errors.As(err, new(*Refusal)):
				t.Fatalf("not a refusal: %v", err)
			}
			// What the GitHub proof vouches for is not the content check's to judge.
			if err := r.checkout(m).CheckMerges(context.Background(), []Merge{{PR: 7, Commit: m}}); err != nil {
				t.Fatalf("a merge GitHub's proof vouches for: %v", err)
			}
		})
	}
}

func TestCheckMerges_NotAMerge(t *testing.T) {
	r := newGitRepo(t, baseTree())
	r.write(map[string]string{"README.md": "next\n"})
	head := r.commit("next")
	err := r.checkout(head).CheckMerges(context.Background(), []Merge{{PR: 3, Commit: head, Ledger: true}})
	if err == nil || !strings.Contains(err.Error(), "PR 3 is not a merge of two parents") {
		t.Fatalf("got %v", err)
	}
}

func TestFullCommit(t *testing.T) {
	r := newGitRepo(t, baseTree())
	base := r.git("rev-parse", "HEAD")
	r.write(map[string]string{"README.md": "next\n"})
	head := r.commit("next")
	r.git("checkout", "-q", "-b", "side")
	r.write(map[string]string{"README.md": "aside\n"})
	side := r.commit("aside")
	ctx := context.Background()
	co := r.checkout(head)
	for short, want := range map[string]string{base[:7]: base, head[:12]: head, head: head} {
		if got, err := co.FullCommit(ctx, short); err != nil || got != want {
			t.Errorf("%s: got %q, %v", short, got, err)
		}
	}
	for short, want := range map[string]string{
		side[:7]:  "the live build's commit " + side[:7] + " is not in the history of " + head[:7],
		"v1.2.3":  "is not a commit id",
		"ABCDEF0": "is not a commit id",
	} {
		if _, err := co.FullCommit(ctx, short); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", short, err, want)
		}
	}

	shallow := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", "--depth=1", "file://"+r.dir, shallow)
	cmd.Env = r.env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := (gitCheckout{dir: shallow, target: side, env: r.env}).FullCommit(ctx, side[:7]); err == nil ||
		!strings.Contains(err.Error(), "whole history") {
		t.Errorf("shallow: got %v", err)
	}
}

func TestOnePrefixed_Ambiguous(t *testing.T) {
	history := []string{"abc1234" + strings.Repeat("0", 33), "abc1234" + strings.Repeat("1", 33)}
	if _, err := onePrefixed(history, "abc1234", sha('f')); err == nil || !strings.Contains(err.Error(), "more than one commit") {
		t.Fatalf("got %v", err)
	}
	if got, err := onePrefixed(history, "abc12341", sha('f')); err != nil || got != history[1] {
		t.Fatalf("got %q, %v", got, err)
	}
}
