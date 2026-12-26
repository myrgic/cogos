package kernelrestart

// The content check: what a merge that only the review ledger vouches for may
// change, read with git from the checkout that is about to be built, where the
// whole tree is at hand. GitHub's list of files and its patches show too
// little for this: a rename shows no content, and a patch shows a file only in
// part.
//
// For each such merge M, with first parent P and second parent H, it refuses:
//   - a merge of P and H that conflicts (git merge-tree), however it was
//     resolved, and a tree of M other than what merging them gives, so that
//     the merge holds no change that the pull request did not;
//   - any change to a symbolic link or a submodule, to a file that the Go build
//     compiles but that is not Go, or to a build file at any depth, vendor/
//     and .gitattributes included;
//   - a Go file that arrives by a rename or a copy from anything but a Go file
//     in the same directory and of the same kind, test or not;
//   - a change to a Go file, not a test, in a directory that ./... leaves out
//     (testdata, or a name that starts with _ or .), which an import builds
//     all the same;
//   - in package engine or kernelrestart, or a package under either, a func
//     init or a package variable whose initializer calls a function that M has
//     and P did not have in that form. A call to one of loadSafe, the few
//     standard constructors that run no code of the repository's, is not such
//     a call;
//   - a //go:linkname directive that a changed Go file gains;
//   - a changed Go file that uses cgo at P or at M: import "C", or a build
//     constraint that names cgo;
//   - a changed Go file that does not parse;
//   - in package engine or kernelrestart, or a package under either, an
//     import that a Go file of the kernel's build (not a test) gains, or
//     whose name or path changes, a new file's included, and every import of
//     a path taken out of the package, since an import runs the load of what
//     it imports, a blank one too;
//   - in package engine or kernelrestart, or a package under either, a change
//     to what the module's load reaches in the package, or a declaration
//     taken out that it still names (content_reach.go), and a changed Go file
//     whose build constraints name a tag other than a GOOS, a GOARCH, unix or
//     fts5, since the Go that builds decides some (go1.N, goexperiment.*,
//     amd64.v3) and this check runs on another;
//   - a change to a path that a record cannot vouch for (ledgerGatePaths), as
//     the merge itself shows it, not only as GitHub lists it.
//
// Changed Go files are parsed whole, at P and at M. A file that the kernel's
// build (linuxBuild) leaves out at P, a file of package documentation, and a
// file that a rename or a change of its build constraints or package clause
// moves in or out of some build, counts as empty at P: what it holds is new to
// the build, however long it lay there. What it does not cover: code of other
// packages that runs at load (content_reach.go), code that
// calls exported trust code from an ordinary function, and every other way
// that code a review missed can do harm. The review is the guard; this is a
// backstop.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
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
	// What tells the Go build what to fetch and how to build, and what tells
	// git what to write in a checkout in place of the committed bytes.
	buildFileRe = regexp.MustCompile(`(^|/)(go\.mod|go\.sum|go\.work|go\.work\.sum|GNUmakefile|[Mm]akefile|\.gitattributes)$|(^|/)vendor/`)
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
	return g.gitInput(ctx, nil, args...)
}

// gitInput is git with stdin.
func (g gitCheckout) gitInput(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = g.dir, g.env, 5*time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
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
	// git merge-tree exits 1 when the merge conflicts. Whatever resolved it,
	// GitHub's own merge or a hand, no review saw that resolution.
	out, err = g.git(ctx, "merge-tree", "--write-tree", "--no-messages", p, h)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return errors.New("conflicts when its two parents are merged again, so no review saw how it was resolved")
	}
	merged := strings.Fields(string(out))
	if err != nil || len(merged) == 0 {
		return errors.New("cannot be merged again here to compare (git merge-tree)")
	}
	tree, err := g.git(ctx, "rev-parse", m+"^{tree}")
	if err != nil {
		return errNotMerge
	}
	if merged[0] != strings.TrimSpace(string(tree)) {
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
	if err := g.checkChanges(ctx, changes); err != nil {
		return err
	}
	if err := g.checkReach(ctx, p, m, changes); err != nil {
		return err
	}
	// GitHub's list of the merge's files is checked against ledgerGatePaths
	// already (review.go); this is the merge itself.
	for _, c := range changes {
		for _, name := range []string{c.src, c.dst} {
			if name != "" && ledgerGatePaths.MatchString(name) {
				return fmt.Errorf("changes %s, which a review ledger record cannot vouch for", name)
			}
		}
	}
	return nil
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
	builds    bool     // the kernel's build compiles it (linuxBuild)
	in        string   // what decides which builds take it: name suffixes, package name and constraints
	tags      []string // every tag its build constraints name
	imports   []string // each import, with the name it gives where it gives one: _ "embed"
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
			if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && skippedDir(path.Dir(name)) {
				return fmt.Errorf("changes %s, a Go file in a directory that ./... leaves out and an import builds all the same", name)
			}
		}
		goSrc, goDst := strings.HasSuffix(c.src, ".go"), strings.HasSuffix(c.dst, ".go")
		if (c.status == 'R' || c.status == 'C') && goDst && (!goSrc || path.Dir(c.src) != path.Dir(c.dst) ||
			strings.HasSuffix(c.src, "_test.go") != strings.HasSuffix(c.dst, "_test.go")) {
			return fmt.Errorf("turns %s into the Go file %s, which no review saw as such", c.src, c.dst)
		}
		var was, is goFile
		var err error
		var tags []string // of what the build takes, at P or at M
		if goDst {
			if is, err = g.readGo(ctx, c.dst, c.dstBlob); err != nil {
				return err
			}
			if loadPkgRe.MatchString(c.dst) && !strings.HasSuffix(c.dst, "_test.go") {
				after[path.Dir(c.dst)] = append(after[path.Dir(c.dst)], is.load...)
				tags = append(tags, is.tags...)
			}
		}
		// A copy's source stays as it was, so it adds nothing to compare with.
		if goSrc && c.status != 'A' && c.status != 'C' {
			if was, err = g.readGo(ctx, c.src, c.srcBlob); err != nil {
				return err
			}
			if loadPkgRe.MatchString(c.src) && !strings.HasSuffix(c.src, "_test.go") {
				tags = append(tags, was.tags...)
			}
			// Code that P's build left out, or that M takes into other
			// builds than P did, is new to the build: P holds none of it.
			if !was.builds || (goDst && was.in != is.in) {
				was = goFile{cgo: was.cgo}
			}
			if loadPkgRe.MatchString(c.src) && !strings.HasSuffix(c.src, "_test.go") {
				before[path.Dir(c.src)] = append(before[path.Dir(c.src)], was.load...)
			}
		}
		switch {
		case was.cgo || is.cgo:
			return fmt.Errorf("changes %s, which uses cgo", c.name())
		case len(gained(was.linknames, is.linknames)) > 0:
			return fmt.Errorf("adds a //go:linkname directive to %s", c.dst)
		}
		// A package that an import brings into the build runs its own
		// load, which nothing here compares: a blank import is enough.
		if goDst && is.builds && loadPkgRe.MatchString(c.dst) && !strings.HasSuffix(c.dst, "_test.go") {
			if new := gained(was.imports, is.imports); len(new) > 0 {
				return fmt.Errorf("adds or changes the import %s in %s", new[0], c.dst)
			}
		}
		for _, t := range tags {
			if !fixedTag(t) {
				return fmt.Errorf("changes %s, whose build constraints name %s, which this check cannot read as the build will", c.name(), t)
			}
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
	imports := map[string]string{} // the name a file gives an import -> its path
	for _, im := range f.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil || p == "C" {
			gf.cgo = true
		}
		if im.Name != nil {
			imports[im.Name.Name] = p
			gf.imports = append(gf.imports, im.Name.Name+" "+strconv.Quote(p))
		} else {
			imports[path.Base(p)] = p
			gf.imports = append(gf.imports, strconv.Quote(p))
		}
	}
	var in []string // the build constraints
	if gf.builds, err = linuxBuild(src).MatchFile(path.Dir(name), path.Base(name)); err != nil {
		return goFile{}, err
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
				gf.tags = appendTags(gf.tags, x)
				in = append(in, strings.Join(strings.Fields(c.Text), " "))
			}
		}
	}
	// go/build leaves a file of package documentation out of every build,
	// which MatchFile does not tell.
	if f.Name.Name == "documentation" {
		gf.builds = false
	}
	gf.in = buildSuffix(name) + "\n" + f.Name.Name + "\n" + strings.Join(in, "\n")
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
				// (*T)(nil) is the reach check's to judge, which knows
				// whether T is a type of the package (content_reach.go).
				vs := spec.(*ast.ValueSpec)
				if rest, _ := nilConversions(vs.Values); callsAtLoad(rest, imports) {
					gf.load = append(gf.load, text(vs))
				}
			}
		}
	}
	return gf, nil
}

// callsAtLoad reports whether evaluating values calls anything but loadSafe: a
// function, a method, a conversion or a builtin alike, since only the type
// checker could tell them apart. The body of a function literal that is not
// called is not evaluated. imports maps the names the file gives its imports to
// their paths.
func callsAtLoad(values []ast.Expr, imports map[string]string) bool {
	calls := false
	for _, v := range values {
		ast.Inspect(v, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				// Once true it stays true: Inspect still visits the
				// siblings of a node whose children it skips.
				calls = calls || !safeAtLoad(n, imports)
			case *ast.FuncLit:
				return false
			}
			return !calls
		})
	}
	return calls
}

// loadSafe are the calls that a package variable's initializer may make: of the
// standard library, run no code of the repository's, and only make a value.
// The formatting ones call the methods of what they format (Error, String), so
// they may only format literals. Their arguments are held to callsAtLoad too.
var loadSafe = map[string]bool{
	"errors.New":              true,
	"regexp.MustCompile":      true,
	"regexp.MustCompilePOSIX": true,
	"strings.NewReplacer":     true,
	"time.Duration":           true,
	"sync.OnceFunc":           true,
	"sync.OnceValue":          true,
	"sync.OnceValues":         true,
	"fmt.Errorf":              false, // literals only
	"fmt.Sprintf":             false, // literals only
}

// safeAtLoad reports whether c is a call of loadSafe, through the file's own
// import of its package, or a conversion to a type literal. A name that the
// file does not import, a dot import and a call through anything but a
// package name are not.
func safeAtLoad(c *ast.CallExpr, imports map[string]string) bool {
	switch c.Fun.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType, *ast.StructType:
		return true // a conversion to a type written out, such as []byte("x")
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	safe, known := loadSafe[imports[pkg.Name]+"."+sel.Sel.Name]
	if known && !safe {
		for _, a := range c.Args {
			if _, lit := a.(*ast.BasicLit); !lit {
				return false
			}
		}
		return true
	}
	return safe
}

// anyGoBuild reports whether the build of some Go could take the file name,
// src: whether go/build, reading it as the kernel's build does, takes it with
// each tag that the Go decides (goTag) taken either way. It may say yes where
// no Go would, never no where one would.
func anyGoBuild(name string, src []byte) (bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ParseComments|parser.PackageClauseOnly)
	if err != nil {
		return false, err
	}
	// Every such tag that a constraint above the package clause names;
	// go/build decides which of the lines count.
	var free []string
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if c.Pos() > f.Package || !constraint.IsGoBuild(c.Text) && !constraint.IsPlusBuild(c.Text) {
				continue
			}
			if x, err := constraint.Parse(c.Text); err == nil {
				for _, t := range appendTags(nil, x) {
					if goTag(t) && !slices.Contains(free, t) {
						free = append(free, t)
					}
				}
			}
		}
	}
	if len(free) > maxFreeTags {
		return true, nil
	}
	for set := 0; set < 1<<len(free); set++ {
		c := linuxBuild(src)
		c.ReleaseTags, c.ToolTags = nil, nil
		for i, t := range free {
			switch {
			case set&(1<<i) == 0:
			case t == "boringcrypto": // go/build reads it as this
				c.BuildTags = append(c.BuildTags, "goexperiment.boringcrypto")
			default:
				c.BuildTags = append(c.BuildTags, t)
			}
		}
		if ok, err := c.MatchFile(path.Dir(name), path.Base(name)); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// maxFreeTags is the most goTags that anyGoBuild tries each way; a file that
// names more is taken.
const maxFreeTags = 10

// goTag reports whether the Go that builds decides tag, whatever the build
// asks: a release (go1.26), an experiment (boringcrypto is an old name of
// one), or an architecture's level or feature (amd64.v3, arm64.v8.1).
func goTag(tag string) bool {
	arch, _, dotted := strings.Cut(tag, ".")
	return releaseTagRe.MatchString(tag) || strings.HasPrefix(tag, "goexperiment.") || tag == "boringcrypto" || dotted && knownArch[arch]
}

var releaseTagRe = regexp.MustCompile(`^go[0-9]+\.[0-9]+$`)

// fixedTag reports whether a changed file of loadPkgRe may name tag in its
// build constraints: a GOOS or a GOARCH, unix, or the kernel's own fts5. What
// the build's Go decides is not (goTag), nor any other.
func fixedTag(tag string) bool {
	return knownOS[tag] || knownArch[tag] || tag == "unix" || tag == "fts5"
}

// linuxBuild is the build of the kernel (host.go), on this machine's
// architecture, reading the one file src.
func linuxBuild(src []byte) *build.Context {
	c := build.Default
	c.GOOS, c.GOARCH, c.CgoEnabled, c.Compiler = "linux", runtime.GOARCH, true, "gc"
	c.BuildTags = []string{"fts5"}
	c.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
	return &c
}

// buildSuffix is what the name of a Go file says about the builds that take
// it, as go/build reads it: a _test, and a GOOS, a GOARCH or both before it.
func buildSuffix(name string) string {
	base, _, _ := strings.Cut(path.Base(name), ".")
	i := strings.Index(base, "_")
	if i < 0 {
		return ""
	}
	l := strings.Split(base[i:], "_")
	out := ""
	if n := len(l); n > 0 && l[n-1] == "test" {
		l, out = l[:n-1], "test"
	}
	n := len(l)
	switch {
	case n >= 2 && knownOS[l[n-2]] && knownArch[l[n-1]]:
		return l[n-2] + "_" + l[n-1] + " " + out
	case n >= 1 && (knownOS[l[n-1]] || knownArch[l[n-1]]):
		return l[n-1] + " " + out
	}
	return out
}

// knownOS and knownArch are go/build's lists, which it does not export.
var (
	knownOS   = setOf("aix android darwin dragonfly freebsd hurd illumos ios js linux nacl netbsd openbsd plan9 solaris wasip1 windows zos")
	knownArch = setOf("386 amd64 amd64p32 arm armbe arm64 arm64be loong64 mips mipsle mips64 mips64le mips64p32 mips64p32le " +
		"ppc ppc64 ppc64le riscv riscv64 s390 s390x sparc sparc64 wasm")
)

func setOf(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// appendTags appends every tag that x names.
func appendTags(tags []string, x constraint.Expr) []string {
	switch x := x.(type) {
	case *constraint.TagExpr:
		return append(tags, x.Tag)
	case *constraint.NotExpr:
		return appendTags(tags, x.X)
	case *constraint.AndExpr:
		return appendTags(appendTags(tags, x.X), x.Y)
	case *constraint.OrExpr:
		return appendTags(appendTags(tags, x.X), x.Y)
	}
	return append(tags, "?") // an expression of a kind this does not know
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
