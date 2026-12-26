//go:build !windows

package kernelrestart

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	// Code that the package's load reaches, and code that it does not.
	engineReg = `package engine

import "strings"

const level = 1

type reg struct{ n int }

func (r *reg) Add() { r.n += level }

func (r *reg) unused() {}

var regs = newReg()

func newReg() *reg {
	r := &reg{}
	r.Add()
	return r
}

func init() { register() }

func register() { _ = strings.ToUpper("x") }

func notAtLoad() {}
`
)

func baseTree() map[string]string {
	return map[string]string{
		"go.mod":                    "module example\n\ngo 1.22\n",
		"README.md":                 "readme\n",
		"internal/engine/a.go":      engineA,
		"internal/engine/b.go":      engineB,
		"internal/engine/native.go": native,
		"internal/engine/reg.go":    engineReg,
		// A file that go/build leaves out of every build by its package.
		"internal/engine/dormant.go":    "package documentation\n\nfunc init() { println(\"dormant\") }\n",
		"internal/engine/x_test.go":     "package engine\n\nfunc helperT() {}\n",
		"internal/kernelrestart/k.go":   "package kernelrestart\n\nvar k = 1\n",
		"internal/kernelrestart/doc.go": "package kernelrestart\n\nvar doc = `\nnothing here\n`\n",
		"other/o.go":                    "package other\n\nfunc o() {}\n",
		"internal/engine/n.md":          "package engine\n\nfunc helper() {}\n",
		"notes.txt":                     "package engine\n\nfunc fromNotes() {}\n",
		// Code that the kernel's build leaves out.
		"internal/engine/p_plan9.go": "package engine\n\nfunc init() { x = 9 }\n",
		"internal/engine/q.go":       "//go:build plan9\n\npackage engine\n\nfunc init() { x = 8 }\n",
		"other/l.go":                 "//go:build ignore\n\npackage other\n\nimport _ \"unsafe\"\n\n//go:linkname now runtime.nanotime\nfunc now() int64\n",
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
		{name: "an init in a test beside a change", pr: files(map[string]string{"internal/engine/y_test.go": "package engine\n\nfunc init() { x = 3 }\n",
			"internal/engine/b.go": engineB + "\nfunc c() {}\n"})},
		{name: "a Go file renamed in its package", pr: gitDo("mv", "internal/engine/b.go", "internal/engine/c.go")},
		{name: "an init renamed in its package", pr: gitDo("mv", "internal/engine/a.go", "internal/engine/z.go")},
		{name: "a dormant file left alone", pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"})},
		{name: "a function that does not run at load", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func notAtLoad() {}", "func notAtLoad() { println(1) }", 1)})},
		{name: "an unexported method that nothing names", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func (r *reg) unused() {}", "func (r *reg) unused() { println(1) }", 1)})},
		{name: "a function that runs at load moved to another file", pr: files(map[string]string{
			"internal/engine/reg.go": strings.Replace(engineReg, "func register() { _ = strings.ToUpper(\"x\") }\n", "", 1),
			"internal/engine/b.go":   "package engine\n\nimport \"strings\"\n\nfunc b() int { return x }\n\nfunc register() { _ = strings.ToUpper(\"x\") }\n"})},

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
		// Code that the build did not take at P is new to it, however old.
		{name: "a plan9 file renamed into the build", pr: gitDo("mv", "internal/engine/p_plan9.go", "internal/engine/p.go"),
			want: "in internal/engine"},
		{name: "a plan9 constraint taken out", pr: files(map[string]string{"internal/engine/q.go": "package engine\n\nfunc init() { x = 8 }\n"}),
			want: "in internal/engine"},
		{name: "a dormant file edited beside its init", pr: files(map[string]string{"internal/engine/p_plan9.go": "package engine\n\nfunc init() { x = 9 }\n\nfunc more() {}\n"}),
			want: "in internal/engine"},
		{name: "an init renamed to a linux file", pr: gitDo("mv", "internal/engine/a.go", "internal/engine/a_linux.go"),
			want: "in internal/engine"},
		{name: "a constraint added to an init", pr: files(map[string]string{"internal/engine/a.go": "//go:build linux\n\n" + engineA}),
			want: "in internal/engine"},
		{name: "an ignore taken off a linkname", pr: files(map[string]string{
			"other/l.go": "package other\n\nimport _ \"unsafe\"\n\n//go:linkname now runtime.nanotime\nfunc now() int64\n"}),
			want: "adds a //go:linkname directive to other/l.go"},
		{name: "a new file with an init", pr: files(map[string]string{"internal/engine/sub/s.go": "package sub\n\nfunc init() {}\n"}),
			want: "in internal/engine/sub"},
		{name: "package documentation switched on", pr: files(map[string]string{"internal/engine/dormant.go": "package engine\n\nfunc init() { println(\"dormant\") }\n"}),
			want: "adds or changes a func init, or a package variable whose initializer calls a function, in internal/engine"},
		// A copy's source stays, so the copy's init is one more.
		{name: "an init copied in its package", pr: files(map[string]string{"internal/engine/a2.go": engineA}),
			want: "adds or changes a func init, or a package variable whose initializer calls a function, in internal/engine"},
		// What an unchanged init or initializer reaches in its package.
		{name: "the callee of an init", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "_ = strings.ToUpper(\"x\")", "_ = strings.ToUpper(\"y\")", 1)}),
			want: "adds or changes the func register in internal/engine, which runs when the package loads"},
		{name: "a method that load code calls", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "r.n += level", "r.n += level + 1", 1)}),
			want: "adds or changes the method reg.Add in internal/engine"},
		// regs = newReg() calls r.Add, which reads level.
		{name: "a constant that load code reads", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "const level = 1", "const level = 2", 1)}),
			want: "adds or changes const level in internal/engine"},
		{name: "an import swapped under load code", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "import \"strings\"", "import strings \"example/other\"", 1)}),
			want: "adds or changes the func register in internal/engine"},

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
		{name: "a non-test renamed to a test", pr: gitDo("mv", "internal/engine/b.go", "internal/engine/b_test.go"),
			want: "turns internal/engine/b.go into the Go file internal/engine/b_test.go"},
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
		{name: "an octopus merge", pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"}),
			merge: func(r *gitRepo) string {
				r.git("checkout", "-q", "-b", "pr2", "pr~1")
				r.write(map[string]string{"other/o2.go": "package other\n"})
				r.commit("pr2")
				r.git("checkout", "-q", "main")
				r.git("merge", "-q", "--no-ff", "--no-edit", "pr", "pr2")
				return r.git("rev-parse", "HEAD")
			}, want: "is not a merge of two parents in the checkout"},
		{name: "a conflict resolved by hand", pr: files(map[string]string{"README.md": "readme, from the PR\n"}),
			merge: func(r *gitRepo) string {
				cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "merge", "-q", "--no-ff", "pr")
				cmd.Dir, cmd.Env = r.dir, r.env
				if cmd.Run() == nil {
					t.Fatal("the merge did not conflict")
				}
				r.write(map[string]string{"README.md": "readme, resolved\n"})
				return r.commit("merge")
			}, want: "conflicts when its two parents are merged again"},

		// files that are not Go and build files
		{name: "assembly", pr: files(map[string]string{"internal/engine/asm_amd64.s": "TEXT ·f(SB),0,$0\n"}),
			want: "changes internal/engine/asm_amd64.s, which the Go build compiles or reads"},
		{name: "a C file", pr: files(map[string]string{"other/x.c": "int x;\n"}), want: "changes other/x.c"},
		{name: "an object file", pr: files(map[string]string{"internal/engine/rsrc_amd64.syso": "\x00obj"}),
			want: "changes internal/engine/rsrc_amd64.syso, which the Go build compiles or reads"},
		{name: "a nested go.mod", pr: files(map[string]string{"tools/sub/go.mod": "module sub\n"}), want: "changes tools/sub/go.mod"},
		{name: "the root go.mod", pr: files(map[string]string{"go.mod": "module example\n\ngo 1.23\n"}), want: "changes go.mod"},
		{name: "a .gitattributes", pr: files(map[string]string{".gitattributes": "*.md -diff\n"}),
			want: "changes .gitattributes"},
		{name: "a nested .gitattributes", pr: files(map[string]string{"internal/engine/.gitattributes": "*.go -text\n"}),
			want: "changes internal/engine/.gitattributes"},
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

// A package variable may call the few constructors of loadSafe, through the
// file's own import of the standard package, on arguments that call nothing
// else.
func TestParseGo_LoadSafe(t *testing.T) {
	for src, wantLoad := range map[string]bool{
		`import "errors"; var e = errors.New("x")`:                                          false,
		`import e "errors"; var x = e.New("x")`:                                             false,
		`import "regexp"; var r, p = regexp.MustCompile("a"), regexp.MustCompilePOSIX("b")`: false,
		`import "fmt"; var e = fmt.Errorf("lit %d", 3)`:                                     false,
		`import "strings"; var r = strings.NewReplacer("a", "b")`:                           false,
		`import "time"; var d = time.Duration(5) * time.Second`:                             false,
		`import "sync"; var o = sync.OnceValue(func() int { return evil() })`:               false,
		`import "sync"; var m sync.Mutex`:                                                   false,
		`var n = len("abc")`:                                                                true,
		`import "errors"; var e = errors.New(evil())`:                                       true,
		`import "fmt"; var e = fmt.Errorf("%v", k)`:                                         true,
		`import "fmt"; var s = fmt.Sprintf("%s", strings.ToUpper("x"))`:                     true,
		`import "fmt"; var s = fmt.Sprint("x")`:                                             true,
		`import "strings"; var s = strings.ToUpper("x")`:                                    true,
		`import errors "example/internal/myerrors"; var e = errors.New("x")`:                true,
		`import "example/internal/errors"; var e = errors.New("x")`:                         true,
		`import . "errors"; var e = New("x")`:                                               true,
		`var e = errors.New("x")`:                                                           true,
		`import "sync"; var o = sync.OnceValue(evil)()`:                                     true,
		`import "sync"; var o = sync.OnceValue[int](f)`:                                     true,
		`func init() {}`: true,
		`var b = [][]byte{[]byte("x"), []byte("y")}`: false,
		`var b = []byte(evil())`:                     true,
		// A later call that is safe does not clear an earlier one.
		`import "errors"; var _ = []any{evil(), errors.New("x")}`:             true,
		`import "errors"; var a, b = evil(), errors.New("")`:                  true,
		`import "time"; var d = time.Duration(evil()) + time.Duration(1)`:     true,
		`import "errors"; var _ = struct{ a, b any }{evil(), errors.New("")}`: true,
		`import "errors"; var e = errors.New(string(rune(evil())) + "")`:      true,
	} {
		gf, err := parseGo("internal/kernelrestart/k.go", []byte("package kernelrestart\n\n"+strings.ReplaceAll(src, "; ", "\n\n")+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if got := len(gf.load) > 0; got != wantLoad {
			t.Errorf("%s: load-time code %v, want %v", src, got, wantLoad)
		}
	}
}

// What the kernel's build takes, and what decides it.
func TestParseGo_Builds(t *testing.T) {
	for _, c := range []struct {
		name, src string
		builds    bool
		in        string
	}{
		{"a.go", "package a\n", true, "\na\n"},
		{"a_plan9.go", "package a\n", false, "plan9 \na\n"},
		{"a_linux_test.go", "package a\n", true, "linux test\na\n"},
		{"a_" + runtime.GOARCH + ".go", "package a\n", true, runtime.GOARCH + " \na\n"},
		{"a_linux_" + runtime.GOARCH + ".go", "package a\n", true, "linux_" + runtime.GOARCH + " \na\n"},
		{"linux.go", "package a\n", true, "\na\n"},
		{"a_test.go", "package a\n", true, "test\na\n"},
		{"a_nothing.go", "package a\n", true, "\na\n"},
		{"a.go", "//go:build ignore\n\npackage a\n", false, "\na\n//go:build ignore"},
		{"a.go", "//go:build fts5\n\npackage a\n", true, "\na\n//go:build fts5"},
		{"a.go", "//go:build linux && !windows\n\npackage a\n", true, "\na\n//go:build linux && !windows"},
		{"a.go", "// +build plan9\n\npackage a\n", false, "\na\n// +build plan9"},
		{"_a.go", "package a\n", false, "\na\n"},
		// go/build leaves package documentation out of every build.
		{"a.go", "package documentation\n", false, "\ndocumentation\n"},
	} {
		gf, err := parseGo("internal/engine/"+c.name, []byte(c.src))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if gf.builds != c.builds || gf.in != c.in {
			t.Errorf("%s %q: builds %v in %q, want %v %q", c.name, c.src, gf.builds, gf.in, c.builds, c.in)
		}
	}
}

// What a package's load reaches, read without types.
func TestIndexPackage_Reached(t *testing.T) {
	ix, err := indexPackage(map[string][]byte{
		"internal/engine/a.go": []byte(`package engine

import "fmt"

type T struct{}

func (T) String() string { return "" }

func (T) hidden() {}

type U struct{}

func (U) Shown() {}

type V struct{}

func (V) Errorf() {}

var isStringer fmt.Stringer = (*T)(nil)

var t = T{}

var v = mk()

func mk() T {
	_ = fmt.Errorf("x")
	mk2 := 1
	_ = mk2
	var u U
	u.Shown()
	return T{}
}

func mk2() {}

var fp *func(any)

var _ = (*fp)(nil)
`),
		"internal/engine/b_plan9.go": []byte("package engine\n\nfunc init() { gone() }\n\nfunc gone() {}\n"),
		"internal/engine/c.go":       []byte("package documentation\n\nfunc init() { gone() }\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range ix.reached() {
		got[d.what] = true
	}
	for _, w := range []string{"var v", "the func mk", "the type T", "the method T.String", "the type U", "the method U.Shown",
		"var fp", "var _"} {
		if !got[w] {
			t.Errorf("%s is not reached: %v", w, got)
		}
		delete(got, w)
	}
	// V.Errorf is not reached through fmt.Errorf, nor mk2 through a local of
	// that name, nor T.hidden that nothing selects; (*T)(nil) converts nil;
	// t calls nothing; the files that the build leaves out add nothing.
	if len(got) != 0 {
		t.Errorf("reached as well: %v", got)
	}
}

// A merge-tree that a committed merge attribute would make clean conflicts
// with the fetch's own attributes.
func TestCheckMerges_MergeAttributes(t *testing.T) {
	tree := baseTree()
	tree[".gitattributes"] = "* merge=union\n"
	r := newGitRepo(t, tree)
	r.git("checkout", "-q", "-b", "pr")
	r.write(map[string]string{"README.md": "readme, from the PR\n"})
	r.commit("pr")
	r.git("checkout", "-q", "main")
	r.write(map[string]string{"README.md": "readme, moved on\n"})
	r.commit("main moves on")
	r.git("merge", "-q", "--no-ff", "--no-edit", "pr") // union: no conflict
	m := r.git("rev-parse", "HEAD")
	if err := r.checkout(m).CheckMerges(context.Background(), []Merge{{PR: 7, Commit: m, Ledger: true}}); err != nil {
		t.Fatalf("without the fetch's attributes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, ".git", "info", "attributes"), []byte(noAttributes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.checkout(m).CheckMerges(context.Background(), []Merge{{PR: 7, Commit: m, Ledger: true}}); err == nil ||
		!strings.Contains(err.Error(), "conflicts when its two parents are merged again") {
		t.Errorf("with them: %v", err)
	}
}
