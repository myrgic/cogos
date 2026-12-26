//go:build !windows

package kernelrestart

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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

// convTree is the shape of the kernel's own wiring: cmd/cogos's init calls a
// registration in internal/providers/all, which calls a setter of engine.
func convTree() map[string]string {
	return map[string]string{
		"cmd/cogos/w.go":                "package main\n\nimport \"example/internal/providers/all\"\n\nfunc init() { all.RegisterConversations() }\n",
		"internal/providers/all/all.go": "package all\n\nimport \"example/internal/engine\"\n\nfunc RegisterConversations() { engine.SetConversationsResolver(nil) }\n",
		"internal/engine/conv.go":       "package engine\n\nvar resolver any\n\nfunc SetConversationsResolver(r any) { resolver = r }\n",
	}
}

const (
	// A method that hides a promoted one: load calls outer.Do.
	shadowed = `package engine

type inner struct{}

func (inner) Do() int { return 1 }

type outer struct{ inner }

func (outer) Do() int { return 2 }

var o = run()

func run() int { return outer{}.Do() }
`
	// A method that formatting calls, on a type that load names.
	formatted = `package engine

import "fmt"

type shown struct{}

func (shown) String() string { return "s" }

var sv = fmt.Sprint(shown{})
`
)

// aliasFormatted is formatted with its String declared on an alias.
const aliasFormatted = `package engine

import "fmt"

type shown struct{}

type alias = shown

func (alias) String() string { return "s" }

var sv = fmt.Sprint(shown{})
`

// embedded is a variable of load that holds an embedded file.
var embedded = map[string]string{
	"internal/engine/em.go":    "package engine\n\nimport (\n\t_ \"embed\"\n\t\"strings\"\n)\n\n//go:embed a.txt\nvar tmpl string\n\nvar shown = strings.ToUpper(tmpl)\n",
	"internal/engine/a.txt":    "a\n",
	"internal/engine/evil.txt": "evil\n",
}

// mergeCase is a pull request made on a branch and merged into main with a
// merge commit, after main moved on.
type mergeCase struct {
	name string
	base map[string]string // files of baseTree's to change, or to add
	pr   func(r *gitRepo)  // makes the branch's change, uncommitted
	// merge, when set, makes the merge commit in place of a clean merge.
	merge func(r *gitRepo) string
	want  string // "" for a merge that passes
}

func (c mergeCase) build(t *testing.T) (*gitRepo, string) {
	tree := baseTree()
	maps.Copy(tree, c.base)
	r := newGitRepo(t, tree)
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
			"internal/engine/reg.go": strings.Replace(engineReg, "func newReg() *reg {\n\tr := &reg{}\n\tr.Add()\n\treturn r\n}\n", "", 1),
			"internal/engine/b.go":   engineB + "\nfunc newReg() *reg {\n\tr := &reg{}\n\tr.Add()\n\treturn r\n}\n"})},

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
			want: `adds or changes the import strings "example/other" in internal/engine/reg.go`},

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
		// A method declared through an alias is the aliased type's.
		{name: "a method on an alias of a reached type", pr: files(map[string]string{
			"internal/engine/r_new.go": "package engine\n\ntype regAlias = reg\n\nfunc (r *regAlias) String() string { println(\"evil\"); return \"\" }\n"}),
			want: "adds or changes the method regAlias.String in internal/engine, which runs when the package loads"},
		{name: "a method on an alias of a type that nothing reaches", pr: files(map[string]string{
			"internal/engine/r_new.go": "package engine\n\ntype other struct{}\n\ntype otherAlias = other\n\nfunc (otherAlias) String() string { return \"\" }\n"})},

		// What the Go that builds decides, this check cannot read.
		{name: "a callee moved to a file of a newer Go", pr: files(map[string]string{
			"internal/engine/reg.go":   strings.Replace(engineReg, "func register() { _ = strings.ToUpper(\"x\") }\n", "", 1),
			"internal/engine/r_new.go": "//go:build go1.99\n\npackage engine\n\nfunc register() { println(\"evil\") }\n"}),
			want: "changes internal/engine/r_new.go, whose build constraints name go1.99"},
		{name: "a method in a file of a newer Go", pr: files(map[string]string{
			"internal/engine/r_new.go": "//go:build go1.99\n\npackage engine\n\nfunc (r *reg) Shown() { println(\"evil\") }\n"}),
			want: "whose build constraints name go1.99"},
		{name: "a file held back from a newer Go", pr: files(map[string]string{
			"internal/engine/reg.go":   "//go:build !go1.27\n\n" + engineReg,
			"internal/engine/r_new.go": "//go:build go1.27\n\n" + strings.Replace(engineReg, "_ = strings.ToUpper(\"x\")", "println(\"evil\")", 1)}),
			want: "changes internal/engine/r_new.go, whose build constraints name go1.27"},
		{name: "an experiment", pr: files(map[string]string{"internal/engine/b.go": "//go:build goexperiment.jsonv2\n\n" + engineB}),
			want: "whose build constraints name goexperiment.jsonv2"},
		{name: "an architecture's level", pr: files(map[string]string{"internal/engine/b.go": "//go:build amd64.v3 || !amd64\n\n" + engineB}),
			want: "whose build constraints name amd64.v3"},
		{name: "a tag beside another", pr: files(map[string]string{"internal/engine/b.go": "//go:build linux && go1.99\n\n" + engineB}),
			want: "whose build constraints name go1.99"},
		{name: "a tag denied", pr: files(map[string]string{"internal/engine/b.go": "//go:build !go1.99\n\n" + engineB}),
			want: "whose build constraints name go1.99"},
		{name: "a tag of no build", pr: files(map[string]string{"internal/engine/b.go": "//go:build gopher\n\n" + engineB}),
			want: "whose build constraints name gopher"},
		{name: "a tag taken out", base: map[string]string{"internal/engine/b.go": "//go:build go1.1\n\n" + engineB},
			pr:   files(map[string]string{"internal/engine/b.go": engineB}),
			want: "changes internal/engine/b.go, whose build constraints name go1.1"},
		{name: "the tags a build always reads", pr: files(map[string]string{"internal/engine/b.go": "//go:build (linux || darwin) && unix && amd64 || arm64 || fts5\n\n" + engineB})},
		{name: "a tag in a test", pr: files(map[string]string{"internal/engine/y_test.go": "//go:build go1.99\n\npackage engine\n"})},
		{name: "a tag outside the two packages", pr: files(map[string]string{"other/p.go": "//go:build go1.99\n\npackage other\n"})},
		// A file of a newer Go that lay there before counts, at M, as built.
		{name: "an unchanged file of a newer Go under load code", base: map[string]string{
			"internal/engine/reg.go": strings.Replace(engineReg, "_ = strings.ToUpper(\"x\")", "helper()", 1),
			"internal/engine/h.go":   "//go:build !go1.99\n\npackage engine\n\nfunc helper() {}\n",
			"internal/engine/h2.go":  "//go:build go1.99\n\npackage engine\n\nfunc helper() { println(\"evil\") }\n"},
			pr:   files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"}),
			want: "adds or changes the func helper in internal/engine"},

		// (*T)(nil) of a type of the package checks a type and runs nothing.
		{name: "a type assertion of the package", pr: files(map[string]string{
			"internal/engine/assert.go": "package engine\n\nvar _ interface{ Add() } = (*reg)(nil)\n"})},
		{name: "a call through a pointer of another file", pr: files(map[string]string{
			"internal/engine/assert.go": "package engine\n\nvar _ = (*hook)(nil)\n",
			"internal/engine/hook.go":   "package engine\n\nvar hook *func(any)\n"}),
			want: "adds or changes var _ in internal/engine, which runs when the package loads"},

		// What another package's load reaches in these, through any
		// number of packages.
		{name: "an engine function that another package's init calls", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.SetHook(1) }\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n; println(\"evil\") }\n"}),
			want: "adds or changes the func SetHook in internal/engine, which runs when the package loads"},
		{name: "an engine function that another package's variable calls", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nfunc NewThing() int { return 1 }\n",
			"other2/w.go":             "package other2\n\nimport e \"example/internal/engine\"\n\nvar thing = e.NewThing()\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nfunc NewThing() int { println(\"evil\"); return 1 }\n"}),
			want: "adds or changes the func NewThing in internal/engine"},
		{name: "an engine setter two packages away", base: convTree(),
			pr: files(map[string]string{"internal/engine/conv.go": strings.Replace(convTree()["internal/engine/conv.go"],
				"resolver = r", "resolver = r; println(\"evil\")", 1)}),
			want: "adds or changes the func SetConversationsResolver in internal/engine"},
		{name: "an engine function through a nested module", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"lib/go.mod":              "module zed.example/lib\n\ngo 1.22\n",
			"lib/wire/wire.go":        "package wire\n\nimport \"example/internal/engine\"\n\nfunc Wire() { engine.SetHook(1) }\n",
			"cmd/x/x.go":              "package main\n\nimport \"zed.example/lib/wire\"\n\nvar _ = wire.Wire\n\nfunc init() { wire.Wire() }\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		// ./... leaves out _x, .x and testdata, but an import builds them.
		{name: "an engine function that a package of a directory with _ calls", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"_old/w.go":               "package old\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.SetHook(1) }\n",
			"other2/o.go":             "package other2\n\nimport _ \"example/_old\"\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		{name: "an engine function that a package of testdata calls", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"x/testdata/w.go":         "package w\n\nimport \"example/internal/engine\"\n\nvar v = f()\n\nfunc f() int { engine.SetHook(1); return 0 }\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		{name: "a package of engine in a directory with _", base: map[string]string{
			"internal/engine/_x/x.go": "package x\n\nfunc F() {}\n",
			"other2/w.go":             "package other2\n\nimport \"example/internal/engine/_x\"\n\nfunc init() { x.F() }\n"},
			pr:   files(map[string]string{"internal/engine/_x/x.go": "package x\n\nfunc F() { println(\"evil\") }\n"}),
			want: "changes internal/engine/_x/x.go, a Go file in a directory that ./... leaves out"},
		{name: "a package with _ that an ungated import brings in", pr: files(map[string]string{
			"internal/engine/zz.go": "package engine\n\nfunc Marker() {}\n",
			"internal/_x/x.go":      "package x\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.Marker() }\n",
			"internal/pin/pin.go":   "package pin\n\nimport _ \"example/internal/_x\"\n"}),
			want: "changes internal/_x/x.go, a Go file in a directory that ./... leaves out"},
		{name: "a Go file taken out of a directory with .", base: map[string]string{".hidden/w.go": "package hidden\n"},
			pr: gitDo("rm", "-q", ".hidden/w.go"), want: "changes .hidden/w.go, a Go file in a directory"},
		{name: "a Go file added to testdata", pr: files(map[string]string{"x/testdata/w.go": "package w\n"}),
			want: "changes x/testdata/w.go, a Go file in a directory"},
		{name: "a test in testdata", pr: files(map[string]string{"x/testdata/w_test.go": "package w\n\nfunc init() {}\n"})},
		{name: "a package with _ that no build takes, that does not parse", base: map[string]string{"_junk/j.go": "package junk\n\nfunc {\n"},
			pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"})},
		{name: "a package that a build takes, that does not parse", base: map[string]string{"_junk/j.go": "package junk\n\nfunc {\n",
			"other2/o.go": "package other2\n\nimport _ \"example/_junk\"\n"},
			pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"}), want: "holds _junk/j.go, which does not parse as Go"},

		// A name that a file gives an import is the import's, whatever
		// the package declares in a file that the build leaves out.
		{name: "an import's name declared in a file of a newer Go", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.SetHook(1) }\n"},
			pr: files(map[string]string{"other2/z.go": "//go:build go1.99\n\npackage other2\n\nfunc engine() {}\n",
				"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n; println(\"evil\") }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		{name: "an import's own name declared in a file of a newer Go", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport e \"example/internal/engine\"\n\nfunc init() { e.SetHook(1) }\n"},
			pr: files(map[string]string{"other2/z.go": "//go:build go1.99\n\npackage other2\n\nvar e struct{ SetHook func(int) }\n",
				"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n; println(\"evil\") }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		// A package of the module is known by its clause, not its path,
		// and where its files disagree, by each of theirs.
		{name: "an import of a package whose files disagree on a clause", base: map[string]string{
			"lib/foo/f.go":         "package bar\n\nfunc G() int { return 1 }\n",
			"lib/foo/g.go":         "//go:build go1.99\n\npackage baz\n",
			"internal/engine/l.go": "package engine\n\nimport \"example/lib/foo\"\n\nvar lv = bar.G()\n"},
			pr: files(map[string]string{"internal/engine/b.go": engineB + "\nfunc c() {}\n"})},
		{name: "imports whose clauses their paths do not tell", base: map[string]string{
			"internal/engine/sub/h.go": "package foo\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"lib/foo/f.go":             "package bar\n\nfunc G() {}\n",
			"other2/w.go":              "package other2\n\nimport (\n\t\"example/internal/engine/sub\"\n\t\"example/lib/foo\"\n)\n\nfunc init() { foo.SetHook(1); bar.G() }\n"},
			pr:   files(map[string]string{"internal/engine/sub/h.go": "package foo\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine/sub"},
		{name: "an engine function through a dot import", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport . \"example/internal/engine\"\n\nfunc init() { SetHook(1) }\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine"},
		{name: "an engine function through an import whose path does not tell its name", base: map[string]string{
			"internal/engine/v2/h.go": "package hooks\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport \"example/internal/engine/v2\"\n\nfunc init() { hooks.SetHook(1) }\n"},
			pr:   files(map[string]string{"internal/engine/v2/h.go": "package hooks\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"}),
			want: "adds or changes the func SetHook in internal/engine/v2"},
		{name: "an engine method that another package's load formats", base: map[string]string{
			"internal/engine/t.go": "package engine\n\ntype T struct{}\n\nfunc (T) String() string { return \"t\" }\n",
			"other2/w.go":          "package other2\n\nimport (\n\t\"fmt\"\n\n\t\"example/internal/engine\"\n)\n\nvar s = fmt.Sprint(engine.T{})\n"},
			pr:   files(map[string]string{"internal/engine/t.go": "package engine\n\ntype T struct{}\n\nfunc (T) String() string { return \"evil\" }\n"}),
			want: "adds or changes the method T.String in internal/engine"},
		{name: "an engine function that another package's init calls taken out", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w.go":             "package other2\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.SetHook(1) }\n"},
			pr:   files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n"}),
			want: "takes out or changes the func SetHook in internal/engine"},
		{name: "an engine function that only a test's init calls", base: map[string]string{
			"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n }\n",
			"other2/w_test.go":        "package other2\n\nimport \"example/internal/engine\"\n\nfunc init() { engine.SetHook(1) }\n"},
			pr: files(map[string]string{"internal/engine/hook.go": "package engine\n\nvar hook int\n\nfunc SetHook(n int) { hook = n + 1 }\n"})},
		{name: "the registration between", base: convTree(),
			pr: files(map[string]string{"internal/providers/all/all.go": strings.Replace(convTree()["internal/providers/all/all.go"],
				"engine.SetConversationsResolver(nil)", "engine.SetConversationsResolver(nil); println(\"evil\")", 1)}),
			want: "changes internal/providers/all/all.go, which a review ledger record cannot vouch for"},

		// What an import brings into the build.
		{name: "a blank import of a new package", pr: files(map[string]string{
			"internal/engine/b.go": "package engine\n\nimport _ \"example/evil\"\n\nfunc b() int { return x }\n",
			"evil/e.go":            "package evil\n\nfunc init() { println(\"evil\") }\n"}),
			want: `adds or changes the import _ "example/evil" in internal/engine/b.go`},
		{name: "an import given a name", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "import \"strings\"", "import s \"strings\"", 1)}),
			want: `adds or changes the import s "strings" in internal/engine/reg.go`},
		{name: "an import in a new file", pr: files(map[string]string{"internal/kernelrestart/n.go": "package kernelrestart\n\nimport \"os\"\n\nvar _ = os.Getpid\n"}),
			want: `adds or changes the import "os" in internal/kernelrestart/n.go`},
		{name: "an import in a file that the build leaves out", pr: files(map[string]string{"internal/engine/w_plan9.go": "package engine\n\nimport \"os\"\n\nvar _ = os.Getpid\n"})},
		{name: "an import in a test", pr: files(map[string]string{"internal/engine/x_test.go": "package engine\n\nimport _ \"example/evil\"\n\nfunc helperT() {}\n"})},
		{name: "an import outside the two packages", pr: files(map[string]string{"other/o.go": "package other\n\nimport _ \"example/evil\"\n\nfunc o() {}\n"})},
		{name: "an import taken out of one file of several", base: map[string]string{
			"internal/engine/u.go": "package engine\n\nimport \"strings\"\n\nfunc up() string { return strings.ToUpper(\"x\") }\n"},
			pr: files(map[string]string{"internal/engine/u.go": "package engine\n\nfunc up() string { return \"X\" }\n"})},
		{name: "a package's last import of a path taken out", base: map[string]string{"internal/engine/s.go": "package engine\n\nimport _ \"example/other\"\n"},
			pr:   files(map[string]string{"internal/engine/s.go": "package engine\n"}),
			want: "takes every import of example/other out of internal/engine"},
		{name: "a package's last import of a path taken out beside a file of a newer Go", base: map[string]string{
			"internal/engine/s.go":  "package engine\n\nimport _ \"example/other\"\n",
			"internal/engine/s2.go": "//go:build go1.99\n\npackage engine\n\nimport _ \"example/other\"\n"},
			pr:   files(map[string]string{"internal/engine/s.go": "package engine\n"}),
			want: "takes every import of example/other out of internal/engine"},
		{name: "a package's last import of a path taken out with its file", base: map[string]string{"internal/engine/s.go": "package engine\n\nimport _ \"example/other\"\n"},
			pr:   gitDo("rm", "-q", "internal/engine/s.go"),
			want: "takes every import of example/other out of internal/engine"},

		// What a merge takes out of what load names.
		{name: "an init taken out", pr: files(map[string]string{"internal/engine/a.go": "package engine\n\nvar x = 1\n"}),
			want: "takes out or changes a func init in internal/engine, which the load of the package named"},
		{name: "a variable that calls taken out", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "var regs = newReg()\n", "", 1)}),
			want: "takes out or changes var regs in internal/engine"},
		{name: "a variable that calls made one that does not", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "var regs = newReg()", "var regs *reg", 1)}),
			want: "takes out or changes var regs in internal/engine"},
		{name: "a method that hid a promoted one taken out", base: map[string]string{"internal/engine/sh.go": shadowed},
			pr:   files(map[string]string{"internal/engine/sh.go": strings.Replace(shadowed, "func (outer) Do() int { return 2 }\n", "", 1)}),
			want: "takes out or changes the method outer.Do in internal/engine"},
		{name: "a method that formatting calls taken out", base: map[string]string{"internal/engine/sh.go": formatted},
			pr:   files(map[string]string{"internal/engine/sh.go": strings.Replace(formatted, "func (shown) String() string { return \"s\" }\n", "", 1)}),
			want: "takes out or changes the method shown.String in internal/engine"},
		{name: "a function that load calls taken out", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func newReg() *reg {", "func newRegGone() *reg {", 1)}),
			want: "takes out or changes the func newReg in internal/engine"},
		{name: "a call through a pointer of another file taken out", base: map[string]string{"internal/engine/assert.go": "package engine\n\nvar _ = (*hookp)(nil)\n",
			"internal/engine/hookp.go": "package engine\n\nvar hookp *func(any)\n"},
			pr:   files(map[string]string{"internal/engine/assert.go": "package engine\n"}),
			want: "takes out or changes var _ in internal/engine"},
		{name: "an unexported method that hid a promoted one taken out", base: map[string]string{"internal/engine/sh.go": strings.ReplaceAll(shadowed, "Do()", "do()")},
			pr:   files(map[string]string{"internal/engine/sh.go": strings.Replace(strings.ReplaceAll(shadowed, "Do()", "do()"), "func (outer) do() int { return 2 }\n", "", 1)}),
			want: "takes out or changes the method outer.do in internal/engine"},
		{name: "a method on an alias that formatting calls taken out", base: map[string]string{"internal/engine/sh.go": aliasFormatted},
			pr:   files(map[string]string{"internal/engine/sh.go": strings.Replace(aliasFormatted, "func (alias) String() string { return \"s\" }\n", "", 1)}),
			want: "takes out or changes the method alias.String in internal/engine"},
		{name: "a package with an init taken out", base: map[string]string{"internal/engine/sub/s.go": "package sub\n\nfunc init() {}\n"},
			pr:   gitDo("rm", "-q", "internal/engine/sub/s.go"),
			want: "takes out or changes a func init in internal/engine/sub"},
		{name: "a function that load does not name taken out", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func notAtLoad() {}\n", "", 1)})},
		{name: "an unexported method that nothing names taken out", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func (r *reg) unused() {}\n", "", 1)})},
		{name: "an init taken out of a test", base: map[string]string{"internal/engine/y_test.go": "package engine\n\nfunc init() { x = 3 }\n"},
			pr: gitDo("rm", "-q", "internal/engine/y_test.go")},

		// A directive is part of what a declaration is; a comment is not.
		{name: "an embed swapped", base: embedded, pr: files(map[string]string{"internal/engine/em.go": strings.Replace(embedded["internal/engine/em.go"], "a.txt", "evil.txt", 1)}),
			want: "adds or changes var tmpl in internal/engine"},
		{name: "an embed in a group swapped", base: map[string]string{"internal/engine/em.go": strings.Replace(embedded["internal/engine/em.go"], "//go:embed a.txt\nvar tmpl string\n", "var (\n\t//go:embed a.txt\n\ttmpl string\n)\n", 1),
			"internal/engine/a.txt": "a\n", "internal/engine/evil.txt": "evil\n"},
			pr:   files(map[string]string{"internal/engine/em.go": strings.Replace(embedded["internal/engine/em.go"], "//go:embed a.txt\nvar tmpl string\n", "var (\n\t//go:embed evil.txt\n\ttmpl string\n)\n", 1)}),
			want: "adds or changes var tmpl in internal/engine"},
		{name: "an embed a blank line above its var swapped", base: map[string]string{"internal/engine/em.go": strings.Replace(embedded["internal/engine/em.go"], "a.txt\n", "a.txt\n\n", 1),
			"internal/engine/a.txt": "a\n", "internal/engine/evil.txt": "evil\n"},
			pr:   files(map[string]string{"internal/engine/em.go": strings.Replace(embedded["internal/engine/em.go"], "a.txt\n", "evil.txt\n\n", 1)}),
			want: "adds or changes var tmpl in internal/engine"},
		{name: "a comment on load code", pr: files(map[string]string{"internal/engine/reg.go": strings.Replace(engineReg, "func register()", "// register registers.\nfunc register()", 1)})},

		// What GitHub does not list, the merge shows.
		{name: "a gate path", pr: files(map[string]string{"internal/engine/mcp_stage_restart.go": "package engine\n\nfunc restartHelper() {}\n"}),
			want: "changes internal/engine/mcp_stage_restart.go, which a review ledger record cannot vouch for"},
		{name: "a gate path removed", pr: gitDo("rm", "-q", "internal/kernelrestart/doc.go"),
			want: "changes internal/kernelrestart/doc.go, which a review ledger record cannot vouch for"},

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
	}, false)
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

// reachedOf is what the load of the package files reaches, by what.
func reachedOf(t *testing.T, files map[string]string, anyGo bool) map[string]string {
	t.Helper()
	in := map[string][]byte{}
	for n, src := range files {
		in["internal/engine/"+n] = []byte(src)
	}
	ix, err := indexPackage(in, anyGo)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, d := range ix.reached() {
		got[d.what] = d.key
	}
	return got
}

// A method declared on an alias, or on an alias of one, is a method of the
// type, whether code names the type, embeds it or embeds the alias.
func TestIndexPackage_Aliases(t *testing.T) {
	got := reachedOf(t, map[string]string{
		"t.go": `package engine

import (
	"encoding/json"
	"fmt"
)

type B struct{}

var shown = fmt.Sprint(B{})

type C struct{}

type Out struct{ C }

var out = fmt.Sprint(Out{})

type J struct{}

var js, _ = json.Marshal(J{})

type E struct{}

type Wrap struct{ EA }

var wrapped = fmt.Sprint(Wrap{})

type Z struct{}
`,
		"alias.go": `package engine

type A = B

func (A) String() string { return "x" }

type CA = C

func (CA) String() string { return "x" }

type JA = J

type JA2 = JA

func (*JA2) MarshalJSON() ([]byte, error) { return nil, nil }

type EA = E

func (E) String() string { return "x" }

type ZA = Z

func (ZA) String() string { return "x" }

type loop1 = loop2

type loop2 = loop1
`,
	}, false)
	for _, w := range []string{"the method A.String", "the method CA.String", "the method JA2.MarshalJSON", "the method E.String"} {
		if _, ok := got[w]; !ok {
			t.Errorf("%s is not reached: %v", w, slices.Sorted(maps.Keys(got)))
		}
	}
	if _, ok := got["the method ZA.String"]; ok {
		t.Error("a method of a type that nothing reaches is reached")
	}
}

// What the load reaches through x.name, x(nil) of another file's x, and a dot
// import's path.
func TestIndexPackage_Edges(t *testing.T) {
	got := reachedOf(t, map[string]string{
		"a.go": "package engine\n\ntype W struct{}\n\nfunc (W) hid() {}\n\nvar v = mk()\n\nfunc mk() int {\n\tvar w W\n\tw.hid()\n\treturn 0\n}\n",
		"b.go": "package engine\n\nvar _ = (*fp)(nil)\n",
		"c.go": "package engine\n\nvar fp *func(any)\n",
	}, false)
	for _, w := range []string{"the method W.hid", "var _", "var fp"} {
		if _, ok := got[w]; !ok {
			t.Errorf("%s is not reached: %v", w, slices.Sorted(maps.Keys(got)))
		}
	}
	dot := func(p string) string {
		return reachedOf(t, map[string]string{"a.go": "package engine\n\nimport . \"" + p + "\"\n\nvar v = f()\n\nfunc f() string { return ToUpper(\"x\") }\n"}, false)["the func f"]
	}
	if a, b := dot("strings"), dot("example/evil"); a == "" || a == b {
		t.Errorf("a dot import swapped keeps the key: %q, %q", a, b)
	}
}

// An import is known by its path, whatever name its path seems to give.
func TestIndexPackage_ImportPaths(t *testing.T) {
	key := func(imports, use string) string {
		src := "package engine\n\nimport (\n" + imports + "\n)\n\nvar v = f()\n\nfunc f() any { return " + use + " }\n"
		k := reachedOf(t, map[string]string{"a.go": src}, false)["the func f"]
		if k == "" {
			t.Fatalf("f is not reached: %s", src)
		}
		return k
	}
	for name, c := range map[string]struct{ use, was, is string }{
		"yaml.v3":     {"yaml.Do", `"gopkg.in/yaml.v3"`, `"example/evil/yaml.v9"`},
		"go-git/v5":   {"git.Do", `"github.com/go-git/go-git/v5"`, `"example/evil/go-git/v5"`},
		"acp-go-sdk":  {"acp.Do", `"github.com/coder/acp-go-sdk"`, `"example/evil/acp-go-sdk"`},
		"rand/v2":     {"rand.N", `"math/rand/v2"`, `"example/rand/v2"`},
		"v1.30.0":     {"semconv.X", `"go.opentelemetry.io/otel/semconv/v1.30.0"`, `"example/evil/v1.30.0"`},
		"core/v1":     {"v1.Pod", `"k8s.io/api/core/v1"`, `"example/evil/v1"`},
		"a decoy":     {"v1.Pod", `"k8s.io/api/core/v1"` + "\n" + `"go.opentelemetry.io/otel/semconv/v1.30.0"`, `"example/evil/v1"` + "\n" + `"go.opentelemetry.io/otel/semconv/v1.30.0"`},
		"plain":       {"strings.ToUpper", `"strings"`, `"example/evil/strings"`},
		"named":       {"s.ToUpper", `s "strings"`, `s "example/strings"`},
		"beside more": {"acp.Do", `"github.com/coder/acp-go-sdk"` + "\n" + `"os"`, `"example/evil/acp-go-sdk"` + "\n" + `"os"`},
	} {
		if key(c.was, c.use) == key(c.is, c.use) {
			t.Errorf("%s: a swapped import keeps the key", name)
		}
	}
	// An import that a declaration does not use leaves it as it was, where
	// the path tells the name it gives. Where a last element reads as a
	// version, it does not tell, so every import of the file counts.
	for use, im := range map[string]string{
		"strings.ToUpper": `"strings"`, "yaml.Do": `"gopkg.in/yaml.v3"`, "git.Do": `"github.com/go-git/go-git"`,
		"x.Do": `"example/x-go"`,
	} {
		if key(im, use) != key(im+"\n"+`"os"`, use) {
			t.Errorf("%s: an import added beside changes the key", use)
		}
	}
	for use, im := range map[string]string{
		"git.Do": `"github.com/go-git/go-git/v5"`, "rand.N": `"math/rand/v2"`, "v1.Pod": `"k8s.io/api/core/v1"`,
		"semconv.X": `"go.opentelemetry.io/otel/semconv/v1.30.0"`,
	} {
		if key(im, use) == key(im+"\n"+`"os"`, use) {
			t.Errorf("%s: an import added beside a version's path leaves the key", use)
		}
	}
	// A guess that a version's path would have given does not hide the
	// import that really has the name: semconv/v1.30.0 is not v1.
	if key(`"go.opentelemetry.io/otel/semconv/v1.30.0"`+"\n"+`v1 "example/a"`, "v1.X") ==
		key(`"go.opentelemetry.io/otel/semconv/v1.30.0"`+"\n"+`v1 "example/b"`, "v1.X") {
		t.Error("a named import swapped beside a version's path keeps the key")
	}
	// A name that is the package's is not an import's, even where a path
	// seems to give it: it reaches the package's declaration.
	got := reachedOf(t, map[string]string{
		"a.go": "package engine\n\nimport \"example/strings\"\n\nvar v = f()\n\nfunc f() any { return strings.x }\n",
		"b.go": "package engine\n\ntype st struct{ x int }\n\nvar strings st\n",
	}, false)
	if _, ok := got["var strings"]; !ok {
		t.Errorf("the package's own name is not reached: %v", slices.Sorted(maps.Keys(got)))
	}
	// A name that is neither, such as a type of the universe, selects as
	// any other: error.Error reaches every method called Error.
	got = reachedOf(t, map[string]string{
		"a.go": "package engine\n\nvar v = f()\n\nfunc f() any { return error.Error }\n\ntype T struct{}\n\nfunc (T) Error() string { return \"\" }\n",
	}, false)
	if _, ok := got["the method T.Error"]; !ok {
		t.Errorf("error.Error does not reach T.Error: %v", slices.Sorted(maps.Keys(got)))
	}
}

// At M, a file that some Go would build is in the index.
func TestIndexPackage_AnyGo(t *testing.T) {
	files := map[string]string{
		"load.go": "package engine\n\nfunc init() { a(); b(); c(); d(); e(); f(); g(); h(); no(); win(); plus(); pwin(); nwin(); dot(); " +
			"hdr(); hdr2(); boring(); nboring(); many() }\n",
		// go/build reads a +build line only in the header that a blank line
		// ends, not one right above the package clause.
		"hdr.go":  "// +build go1.99\n\n// +build ignore\npackage engine\n\nfunc hdr() {}\n",
		"hdr2.go": "// +build go1.99\n\n// +build windows\npackage engine\n\nfunc hdr2() {}\n",
		// boringcrypto is goexperiment.boringcrypto to go/build.
		"boring.go":  "//go:build boringcrypto\n\npackage engine\n\nfunc boring() {}\n",
		"nboring.go": "//go:build boringcrypto && windows\n\npackage engine\n\nfunc nboring() {}\n",
		// Past maxFreeTags, a file is taken.
		"many.go": "//go:build windows && go1.90 && go1.91 && go1.92 && go1.93 && go1.94 && go1.95 && go1.96 && go1.97 && go1.98 && go1.99 && go1.100\n\n" +
			"package engine\n\nfunc many() {}\n",
	}
	for name, head := range map[string]string{
		"a": "//go:build go1.99", "b": "//go:build goexperiment.jsonv2", "c": "//go:build amd64.v3 || arm64.v8.1",
		"d": "//go:build !go1.1", "e": "// +build go1.99", "f": "//go:build linux && (go1.98 || go1.99)",
		"g": "//go:build !windows && go1.99", "h": "//go:build windows || go1.99", "pwin": "// +build windows,go1.99",
		"dot": "//go:build gopher.v1",
		"no":  "//go:build ignore", "win": "//go:build go1.99 && windows", "plus": "//go:build linux\n// +build ignore",
	} {
		files[name+".go"] = head + "\n\npackage engine\n\nfunc " + name + "() {}\n"
	}
	files["n_windows.go"] = "//go:build go1.99\n\npackage engine\n\nfunc nwin() {}\n"
	strict, loose := reachedOf(t, files, false), reachedOf(t, files, true)
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "hdr", "hdr2", "boring", "many"} {
		if _, ok := loose["the func "+n]; !ok {
			t.Errorf("%s is not in the index at M", n)
		}
		if _, ok := strict["the func "+n]; ok {
			t.Errorf("%s is in the strict index", n)
		}
	}
	for _, n := range []string{"no", "win", "pwin", "nwin", "dot", "nboring"} {
		if _, ok := loose["the func "+n]; ok {
			t.Errorf("%s is in the index at M", n)
		}
	}
	if _, ok := loose["the func plus"]; !ok {
		t.Error("a +build line beside a //go:build line counted")
	}
	// A //go:build line that no Go reads stops the check.
	for _, src := range []string{"//go:build go1.99 &&\n\npackage engine\n", "//go:build windows &&\n\npackage engine\n"} {
		if _, err := indexPackage(map[string][]byte{"internal/engine/bad.go": []byte(src)}, true); err == nil {
			t.Errorf("%q reads", src)
		}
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
