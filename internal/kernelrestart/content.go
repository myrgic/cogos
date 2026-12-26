package kernelrestart

// The content check: what a merge that only the review ledger vouches for may
// change, read with git from the checkout that is about to be built, where the
// whole tree is at hand. GitHub's list of files and its patches show too
// little for this: a rename shows no content, and a patch shows a file only in
// part.
//
// For each such merge M, with first parent P and second parent H, it refuses:
//   - a tree of M other than what merging P and H gives (git merge-tree), so
//     that the merge holds no change that the pull request did not, and a
//     merge resolved by hand over a conflict;
//   - any change to a symbolic link or a submodule, to a file that the Go build
//     compiles but that is not Go, or to a build file at any depth, vendor/
//     included;
//   - a Go file that arrives by a rename or a copy from anything but a Go file
//     of the same package and the same kind (test or not);
//   - in package engine or kernelrestart, or a package under either, a func
//     init or a package variable whose initializer calls a function that M has
//     and P did not have in that form;
//   - a //go:linkname directive that a changed Go file gains;
//   - a changed Go file that uses cgo at P or at M: import "C", or a build
//     constraint that names cgo;
//   - a changed Go file that does not parse.
//
// Changed Go files are parsed whole, at P and at M. What it does not cover:
// code that runs at load in other packages, code that calls exported trust
// code from an ordinary function, and every other way that code a review
// missed can do harm. The review is the guard; this is a backstop.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/printer"
	"go/token"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Checkout is the sources of a commit with its whole history, fetched and
// checked out, before anything in them has run.
type Checkout interface {
	// FullCommit is the one commit in the history of the checked-out commit
	// whose id starts with short.
	FullCommit(ctx context.Context, short string) (string, error)
	// CheckMerges refuses a merge with Ledger set that changes what the
	// content check refuses (content.go).
	CheckMerges(ctx context.Context, merges []Merge) error
}

// SourceCheck looks at a checkout before the build goes on; an error stops
// the build.
type SourceCheck func(ctx context.Context, co Checkout) error

var (
	// Files the Go build compiles that are not Go: assembly, cgo's C and the
	// like, and object files.
	nativeRe = regexp.MustCompile(`\.(s|S|sx|c|h|cc|cpp|cxx|hh|hpp|hxx|m|f|F|for|f90|F90|swig|swigcxx|syso)$`)
	// What tells the Go build what to fetch and how to build.
	buildFileRe = regexp.MustCompile(`(^|/)(go\.mod|go\.sum|go\.work|go\.work\.sum|GNUmakefile|[Mm]akefile)$|(^|/)vendor/`)
	// Packages whose load-time code the check holds to what it was.
	loadPkgRe   = regexp.MustCompile(`^internal/(engine|kernelrestart)(/|$)`)
	shortSHARe  = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	errNotMerge = errors.New("is not a merge of two parents in the checkout")
)

// gitCheckout is a Checkout of target in dir, run with env.
type gitCheckout struct {
	dir, target string
	env         []string
}

// git runs git in the checkout and returns what it wrote on stdout.
func (g gitCheckout) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = g.dir, g.env, 5*time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return out.Bytes(), err
}

func (g gitCheckout) FullCommit(ctx context.Context, short string) (string, error) {
	if !shortSHARe.MatchString(short) {
		return "", refuse("the live build's commit %q is not a commit id", clip(short, 40))
	}
	if out, err := g.git(ctx, "rev-parse", "--is-shallow-repository"); err != nil || strings.TrimSpace(string(out)) != "false" {
		return "", errors.New("the checkout does not hold the commit's whole history")
	}
	out, err := g.git(ctx, "rev-list", g.target)
	if err != nil {
		return "", errors.New("the history of the commit cannot be read")
	}
	return onePrefixed(strings.Fields(string(out)), short, g.target)
}

// onePrefixed is the one commit of history whose id starts with short.
func onePrefixed(history []string, short, target string) (string, error) {
	found := ""
	for _, c := range history {
		if strings.HasPrefix(c, short) {
			if found != "" {
				return "", refuse("more than one commit in the history of %s starts with %s, so the live build cannot be told apart", target[:7], short)
			}
			found = c
		}
	}
	if !ValidCommit(found) {
		return "", refuse("the live build's commit %s is not in the history of %s", short, target[:7])
	}
	return found, nil
}

func (g gitCheckout) CheckMerges(ctx context.Context, merges []Merge) error {
	for _, m := range merges {
		if !m.Ledger {
			continue
		}
		if err := g.checkMerge(ctx, m.Commit); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return refuse("PR %d %s, so its record does not count here; it has to go live by hand", m.PR, err.Error())
		}
	}
	return nil
}

// change is one line of git diff --raw.
type change struct {
	srcMode, dstMode, srcBlob, dstBlob string
	status                             byte
	src, dst                           string // "" where the side has no file
}

// name is the change's file at M, or at P for a file that M removes.
func (c change) name() string {
	if c.dst != "" {
		return c.dst
	}
	return c.src
}

// checkMerge returns why merge m may not go live on a ledger record, or nil.
func (g gitCheckout) checkMerge(ctx context.Context, m string) error {
	out, err := g.git(ctx, "rev-list", "--parents", "-n", "1", m)
	f := strings.Fields(string(out))
	if err != nil || len(f) != 3 || f[0] != m {
		return errNotMerge
	}
	p, h := f[1], f[2]
	// git merge-tree exits 1 when the merge conflicts, and still writes the
	// tree, with the conflicts in it.
	out, err = g.git(ctx, "merge-tree", "--write-tree", "--no-messages", p, h)
	var exit *exec.ExitError
	conflicted := errors.As(err, &exit) && exit.ExitCode() == 1
	merged := strings.Fields(string(out))
	if (err != nil && !conflicted) || len(merged) == 0 {
		return errors.New("cannot be merged again here to compare (git merge-tree)")
	}
	tree, err := g.git(ctx, "rev-parse", m+"^{tree}")
	if err != nil {
		return errNotMerge
	}
	if merged[0] != strings.TrimSpace(string(tree)) {
		if conflicted {
			return errors.New("was merged by hand over a conflict")
		}
		return errors.New("holds changes that merging its two parents does not make")
	}
	out, err = g.git(ctx, "diff", "--raw", "-z", "--no-abbrev", "-M", "-C", "--find-copies-harder",
		"--no-ext-diff", "--no-textconv", "--ignore-submodules=none", p, m)
	if err != nil {
		return errors.New("cannot be compared with its first parent here")
	}
	changes, err := parseRaw(out)
	if err != nil {
		return err
	}
	return g.checkChanges(ctx, changes)
}

// parseRaw reads git diff --raw -z --no-abbrev.
func parseRaw(b []byte) ([]change, error) {
	bad := errors.New("cannot be compared with its first parent here")
	fields := strings.Split(string(b), "\x00")
	var out []change
	for i := 0; i < len(fields) && fields[i] != ""; {
		head := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if !strings.HasPrefix(fields[i], ":") || len(head) != 5 || head[4] == "" || i+1 >= len(fields) {
			return nil, bad
		}
		c := change{srcMode: head[0], dstMode: head[1], srcBlob: head[2], dstBlob: head[3], status: head[4][0]}
		i++
		switch c.status {
		case 'R', 'C':
			if i+1 >= len(fields) {
				return nil, bad
			}
			c.src, c.dst = fields[i], fields[i+1]
			i += 2
		case 'A':
			c.dst = fields[i]
			i++
		case 'D':
			c.src = fields[i]
			i++
		case 'M', 'T':
			c.src, c.dst = fields[i], fields[i]
			i++
		default: // U, X: never in a diff of two commits
			return nil, bad
		}
		out = append(out, c)
	}
	return out, nil
}

// goFile is what the check reads in one Go file.
type goFile struct {
	cgo       bool     // imports "C", or a build constraint names cgo
	linknames []string // //go:linkname directives
	load      []string // func init and package variables whose initializer calls
}

func (g gitCheckout) checkChanges(ctx context.Context, changes []change) error {
	before, after := map[string][]string{}, map[string][]string{} // load-time code by package
	for _, c := range changes {
		for _, mode := range []string{c.srcMode, c.dstMode} {
			if mode == "120000" || mode == "160000" {
				return fmt.Errorf("changes %s, which is or becomes a symbolic link or a submodule", c.name())
			}
		}
		for _, name := range []string{c.src, c.dst} {
			if name != "" && (nativeRe.MatchString(name) || buildFileRe.MatchString(name)) {
				return fmt.Errorf("changes %s, which the Go build compiles or reads, and is not Go", name)
			}
		}
		goSrc, goDst := strings.HasSuffix(c.src, ".go"), strings.HasSuffix(c.dst, ".go")
		if (c.status == 'R' || c.status == 'C') && goDst && (!goSrc || path.Dir(c.src) != path.Dir(c.dst) ||
			strings.HasSuffix(c.src, "_test.go") && !strings.HasSuffix(c.dst, "_test.go")) {
			return fmt.Errorf("turns %s into the Go file %s, which no review saw as such", c.src, c.dst)
		}
		var was, is goFile
		var err error
		// A copy's source stays as it was, so it adds nothing to compare with.
		if goSrc && c.status != 'A' && c.status != 'C' {
			if was, err = g.readGo(ctx, c.src, c.srcBlob); err != nil {
				return err
			}
			if loadPkgRe.MatchString(c.src) && !strings.HasSuffix(c.src, "_test.go") {
				before[path.Dir(c.src)] = append(before[path.Dir(c.src)], was.load...)
			}
		}
		if goDst {
			if is, err = g.readGo(ctx, c.dst, c.dstBlob); err != nil {
				return err
			}
			if loadPkgRe.MatchString(c.dst) && !strings.HasSuffix(c.dst, "_test.go") {
				after[path.Dir(c.dst)] = append(after[path.Dir(c.dst)], is.load...)
			}
		}
		switch {
		case was.cgo || is.cgo:
			return fmt.Errorf("changes %s, which uses cgo", c.name())
		case len(gained(was.linknames, is.linknames)) > 0:
			return fmt.Errorf("adds a //go:linkname directive to %s", c.dst)
		}
	}
	for pkg, decls := range after {
		if len(gained(before[pkg], decls)) > 0 {
			return fmt.Errorf("adds or changes a func init, or a package variable whose initializer calls a function, in %s", pkg)
		}
	}
	return nil
}

// readGo parses the Go file name, blob, whole.
func (g gitCheckout) readGo(ctx context.Context, name, blob string) (goFile, error) {
	src, err := g.git(ctx, "cat-file", "blob", blob)
	if err != nil {
		return goFile{}, errors.New("cannot be read in the checkout")
	}
	gf, err := parseGo(name, src)
	if err != nil {
		return goFile{}, fmt.Errorf("changes %s, which does not parse as Go", name)
	}
	return gf, nil
}

func parseGo(name string, src []byte) (goFile, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return goFile{}, err
	}
	var gf goFile
	for _, im := range f.Imports {
		if p, err := strconv.Unquote(im.Path.Value); err != nil || p == "C" {
			gf.cgo = true
		}
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				gf.linknames = append(gf.linknames, strings.Join(strings.Fields(c.Text), " "))
			}
			if c.Pos() < f.Package && (constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text)) {
				x, err := constraint.Parse(c.Text)
				if err != nil {
					return goFile{}, err
				}
				gf.cgo = gf.cgo || namesTag(x, "cgo")
			}
		}
	}
	text := func(n ast.Node) string {
		var b strings.Builder
		_ = printer.Fprint(&b, fset, n)
		return b.String()
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == "init" {
				gf.load = append(gf.load, text(d))
			}
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				if vs := spec.(*ast.ValueSpec); callsAtLoad(vs.Values) {
					gf.load = append(gf.load, text(vs))
				}
			}
		}
	}
	return gf, nil
}

// callsAtLoad reports whether evaluating values calls anything: a function, a
// method, a conversion or a builtin alike, since only the type checker could
// tell them apart. The body of a function literal that is not called is not
// evaluated.
func callsAtLoad(values []ast.Expr) bool {
	calls := false
	for _, v := range values {
		ast.Inspect(v, func(n ast.Node) bool {
			switch n.(type) {
			case *ast.CallExpr:
				calls = true
			case *ast.FuncLit:
				return false
			}
			return !calls
		})
	}
	return calls
}

func namesTag(x constraint.Expr, tag string) bool {
	switch x := x.(type) {
	case *constraint.TagExpr:
		return x.Tag == tag
	case *constraint.NotExpr:
		return namesTag(x.X, tag)
	case *constraint.AndExpr:
		return namesTag(x.X, tag) || namesTag(x.Y, tag)
	case *constraint.OrExpr:
		return namesTag(x.X, tag) || namesTag(x.Y, tag)
	}
	return true // an expression of a kind this does not know
}

// gained is what after holds more often than before.
func gained(before, after []string) []string {
	n := map[string]int{}
	for _, s := range before {
		n[s]++
	}
	var out []string
	for _, s := range after {
		if n[s] > 0 {
			n[s]--
		} else {
			out = append(out, s)
		}
	}
	return out
}
