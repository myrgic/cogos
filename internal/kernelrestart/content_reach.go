package kernelrestart

// What runs when a package loads. The content check holds a package in
// loadPkgRe to what load reaches in it at P: from every func init and every
// package variable whose initializer calls (callsAtLoad), in every package of
// the module, it follows every name that a declaration uses, within its
// package and, through an import, into another package of the module. It
// refuses a merge whose M reaches a declaration of the package that P's build
// did not hold in that form, and one that takes out a declaration of P that
// M's load still names: a root, a method whose call may now land on one that
// it hid, or a function, type, variable or constant whose name is used.
//
// It is conservative, since it reads no types. An identifier reaches every
// package-level function, type, variable and constant of that name, whatever
// scope it is in. x.Name reaches every method called Name, on any type of its
// package. A type that is reached reaches all its exported methods, since code
// elsewhere (fmt, sort, encoding/json, an interface) may call any of them on a
// value of it, and no value of a type exists but where code names the type; a
// method declared on an alias of the type, or on an alias of an alias, is one
// of its methods too. A declaration's form is its printed text, the //go:
// directives it carries (//go:embed among them, not other comments), and the
// paths of the imports it names, so that a file whose import is swapped
// changes the declarations that use it: an import is known by its path, and
// where the name that a file uses for it cannot be told from the path, every
// import of the file that it may be counts. Function literals are read whole,
// called or not.
//
// At P, the index holds the files that the kernel's build takes (linuxBuild).
// At M, it also holds every file that some Go could take: go/build reads it
// with each tag that the Go that builds decides (goN.M, goexperiment.*, an
// architecture's level such as amd64.v3) taken as either true or false. A
// changed file whose constraint names such a tag is refused (checkChanges).
//
// What it does not see: the declarations of other packages are not compared,
// so code of another package that runs at load, and whatever load reaches
// there, may change unless a gate path holds it (ledgerGatePaths); it may also
// set the package's exported variables, its hooks among them, to code of its
// own without calling anything here. A package that a merge newly imports is
// new code too. Data that code reads at load (the bytes of an embedded file,
// the environment, the disk) is not compared either.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
)

// pkgDecl is one package-level declaration of a file that the kernel's build
// compiles.
type pkgDecl struct {
	key  string   // its text and directives, and the paths of the imports it names
	what string   // what to call it in a refusal
	refs []string // every identifier it names
	sels []string // every name it selects, x.Name
	// ext is each name that it may use of another package: the path of the
	// import, and the name.
	ext  [][2]string
	root bool // a func init, or a var declaration whose initializer calls
	// nilTo is the T of each (*T)(nil) in a var declaration: a root unless
	// each is a type of the package.
	nilTo []string
	// names is what it declares that code names: a method's own name, with
	// recv the name of its receiver's type.
	names []string
	recv  string

	// Until the whole package is read (finish): its text, x.Name where x
	// is a name that no file's scope declares, which may be an import or a
	// declaration of another file, and the imports of its file.
	text  string
	quals [][2]string
	file  *fileImports
}

// fileImports is what one file imports.
type fileImports struct {
	named map[string]string   // name -> path, of an import that names itself
	guess map[string][]string // the name that a path seems to give -> paths
	paths []string            // every import that names no name of its own
	dots  []string            // the paths of dot imports
}

// pkgIndex is the declarations of one package.
type pkgIndex struct {
	path    string // its import path, where the module's index read it
	decls   []*pkgDecl
	byName  map[string][]int // functions, types, variables and constants
	methods map[string][]int // methods, by their own name
	ofType  map[string][]int // exported methods, by the type of their receiver
	types   map[string]bool  // the package's type names
	aliases map[string]string
	mates   map[string][]string // a type's name -> it and every alias of it
}

// indexPackage reads the files of one package, by name, as the kernel's build
// does: a file that the build leaves out (linuxBuild) and a file of package
// documentation are left out. With anyGo, a file that the build of some Go
// would take is in (anyGoBuild).
func indexPackage(files map[string][]byte, anyGo bool) (*pkgIndex, error) {
	ix := &pkgIndex{byName: map[string][]int{}, methods: map[string][]int{}, ofType: map[string][]int{}, types: map[string]bool{},
		aliases: map[string]string{}, mates: map[string][]string{}}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ix.addFile(name, files[name], anyGo); err != nil {
			return nil, err
		}
	}
	ix.finish()
	return ix, nil
}

// finish settles what needs the whole package: what each x.Name names, each
// declaration's key, and the methods declared on aliases.
func (ix *pkgIndex) finish() {
	for _, d := range ix.decls {
		var used []string
		for _, p := range d.file.dots {
			used = append(used, ".="+p)
		}
		ext := func(p, name string) { d.ext = append(d.ext, [2]string{p, name}) }
		for _, q := range d.quals {
			x, sel := q[0], q[1]
			switch {
			case d.file.named[x] != "":
				used = append(used, x+"="+d.file.named[x])
				ext(d.file.named[x], sel)
			case len(ix.byName[x]) > 0:
				// A name of the package: no import has it, since an
				// import's name may not be declared in the package too.
				d.refs, d.sels = append(d.refs, x), append(d.sels, sel)
			case len(d.file.guess[x]) > 0:
				for _, p := range d.file.guess[x] {
					used = append(used, x+"="+p)
					ext(p, sel)
				}
			default:
				// An import whose name its path does not tell, or
				// something this does not know: every import that
				// may be it, and whatever it may select.
				for _, p := range d.file.paths {
					used = append(used, "?="+p)
					ext(p, sel)
				}
				d.refs, d.sels = append(d.refs, x), append(d.sels, sel)
			}
		}
		// A name that the package does not declare may be a dot import's.
		for _, p := range d.file.dots {
			for _, r := range d.refs {
				ext(p, r)
			}
		}
		sort.Strings(used)
		used = slices.Compact(used)
		d.key = d.text + "\x00" + strings.Join(used, ",")
		d.text, d.quals, d.file = "", nil, nil
	}
	// A method declared on an alias is a method of the type it names, and
	// of every alias of that type: each of them reaches all of them.
	class := map[string][]string{}
	for a := range ix.aliases {
		c, seen := a, map[string]bool{}
		for ix.aliases[c] != "" && !seen[c] {
			seen[c] = true
			c = ix.aliases[c]
		}
		class[c] = append(class[c], a)
	}
	for c, as := range class {
		names := append([]string{c}, as...)
		var all []int
		for _, n := range names {
			all = append(all, ix.ofType[n]...)
		}
		sort.Ints(all)
		all = slices.Compact(all)
		for _, n := range names {
			ix.ofType[n], ix.mates[n] = all, names
		}
	}
}

// importName is the name that an import of path p seems to give, or "" where
// p does not tell: gopkg.in/yaml.v3 yaml, go-git git. A last element that
// reads as a version does not tell (math/rand/v2, semconv/v1.30.0, core/v1):
// the package may be named for the element before it, or for itself.
func importName(p string) string {
	n := path.Base(p)
	if versionRe.MatchString(n) {
		return ""
	}
	n, _, _ = strings.Cut(n, ".")
	n = strings.TrimSuffix(strings.TrimPrefix(n, "go-"), "-go")
	if !token.IsIdentifier(n) {
		return ""
	}
	return n
}

var versionRe = regexp.MustCompile(`^v[0-9]`)

func (ix *pkgIndex) addFile(name string, src []byte, anyGo bool) error {
	builds, err := linuxBuild(src).MatchFile(path.Dir(name), path.Base(name))
	if err == nil && !builds && anyGo {
		builds, err = anyGoBuild(name, src)
	}
	if err != nil {
		return fmt.Errorf("holds %s, whose build constraints do not read", name)
	}
	if !builds {
		return nil
	}
	fset := token.NewFileSet()
	// The parser's own resolution tells a local name from a package-level
	// one, and an import's name from a variable that hides it. Comments are
	// read for the directives that a declaration carries (directives).
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("holds %s, which does not parse as Go", name)
	}
	if f.Name.Name == "documentation" {
		return nil
	}
	fi := &fileImports{named: map[string]string{}, guess: map[string][]string{}}
	imports := map[string]string{} // for callsAtLoad, as parseGo reads them
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		switch {
		case im.Name == nil:
			imports[path.Base(p)] = p
			fi.paths = append(fi.paths, p)
			if n := importName(p); n != "" {
				fi.guess[n] = append(fi.guess[n], p)
			}
		case im.Name.Name == ".":
			fi.dots = append(fi.dots, p)
		default:
			imports[im.Name.Name] = p
			fi.named[im.Name.Name] = p
		}
	}
	add := func(n ast.Node, what string, root bool, names ...string) int {
		var b strings.Builder
		b.WriteString(directives(n))
		_ = printer.Fprint(&b, fset, n)
		refs, sels, quals := declRefs(n, f.Scope)
		ix.decls = append(ix.decls, &pkgDecl{text: b.String(), what: what, refs: refs, sels: sels, quals: quals, file: fi, root: root,
			names: names})
		return len(ix.decls) - 1
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			switch {
			case d.Recv != nil && len(d.Recv.List) > 0:
				t := recvType(d.Recv.List[0].Type)
				i := add(d, "the method "+t+"."+d.Name.Name, false, d.Name.Name)
				ix.decls[i].recv = t
				ix.methods[d.Name.Name] = append(ix.methods[d.Name.Name], i)
				// Only the package names an unexported method: by
				// x.name, which methods covers.
				if d.Name.IsExported() {
					ix.ofType[t] = append(ix.ofType[t], i)
				}
			case d.Name.Name == "init":
				add(d, "a func init", true)
			default:
				i := add(d, "the func "+d.Name.Name, false, d.Name.Name)
				ix.byName[d.Name.Name] = append(ix.byName[d.Name.Name], i)
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, s := range d.Specs {
					ts := s.(*ast.TypeSpec)
					gd := &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}}
					if len(d.Specs) == 1 {
						gd.Doc = d.Doc
					}
					i := add(gd, "the type "+ts.Name.Name, false, ts.Name.Name)
					ix.types[ts.Name.Name] = true
					ix.byName[ts.Name.Name] = append(ix.byName[ts.Name.Name], i)
					if ts.Assign != token.NoPos {
						if to := recvType(ts.Type); to != "" {
							ix.aliases[ts.Name.Name] = to
						}
					}
				}
			case token.VAR, token.CONST:
				// A group is one declaration: iota and an omitted value
				// make a spec's meaning depend on the specs before it.
				root, first, nilTo, names := false, "", []string(nil), []string(nil)
				for _, s := range d.Specs {
					vs := s.(*ast.ValueSpec)
					if d.Tok == token.VAR {
						rest, ts := nilConversions(vs.Values)
						root = root || callsAtLoad(rest, imports)
						nilTo = append(nilTo, ts...)
					}
					if first == "" && len(vs.Names) > 0 {
						first = vs.Names[0].Name
					}
					for _, n := range vs.Names {
						if n.Name != "_" {
							names = append(names, n.Name)
						}
					}
				}
				i := add(d, strings.ToLower(d.Tok.String())+" "+first, root, names...)
				ix.decls[i].nilTo = nilTo
				for _, n := range names {
					ix.byName[n] = append(ix.byName[n], i)
				}
			}
		}
	}
	return nil
}

// directives is the //go: lines that a declaration carries, //go:embed among
// them, which change what it is, with every comment taken out of n, so that
// a comment's change changes nothing.
func directives(n ast.Node) string {
	var out []string
	take := func(g **ast.CommentGroup) {
		if *g != nil {
			for _, c := range (*g).List {
				if strings.HasPrefix(c.Text, "//go:") {
					out = append(out, strings.Join(strings.Fields(c.Text), " "))
				}
			}
		}
		*g = nil
	}
	ast.Inspect(n, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.FuncDecl:
			take(&x.Doc)
		case *ast.GenDecl:
			take(&x.Doc)
		case *ast.ValueSpec:
			take(&x.Doc)
			take(&x.Comment)
		case *ast.TypeSpec:
			take(&x.Doc)
			take(&x.Comment)
		case *ast.Field:
			take(&x.Doc)
			take(&x.Comment)
		}
		return true
	})
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// declRefs is every name that n may use of its package, every name that it
// selects, and each x.Name whose x the parser leaves unresolved: an import, or
// a declaration of another file, which finish tells apart. A name that the
// parser resolves to a local declaration is not the package's; one it leaves
// unresolved may be.
//
//nolint:staticcheck // the parser's own resolution: go/types would need every dependency's sources
func declRefs(n ast.Node, file *ast.Scope) (refs, sels []string, quals [][2]string) {
	local := func(id *ast.Ident) bool { return id.Obj != nil && file.Lookup(id.Name) != id.Obj }
	var visit func(ast.Node) bool
	visit = func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Obj == nil {
				quals = append(quals, [2]string{id.Name, x.Sel.Name})
				return false
			}
			sels = append(sels, x.Sel.Name)
			ast.Inspect(x.X, visit)
			return false
		case *ast.Ident:
			if !local(x) {
				refs = append(refs, x.Name)
			}
		}
		return true
	}
	ast.Inspect(n, visit)
	return refs, sels, quals
}

// nilConversions splits values into what is (*T)(nil), by T, and the rest. If
// T is a type of the package, that converts nil and runs nothing: var _ I =
// (*T)(nil) checks a type. If it is not, it calls through a pointer.
func nilConversions(values []ast.Expr) (rest []ast.Expr, ts []string) {
	for _, v := range values {
		if c, ok := v.(*ast.CallExpr); ok && len(c.Args) == 1 && c.Ellipsis == token.NoPos {
			if p, ok := c.Fun.(*ast.ParenExpr); ok {
				st, _ := p.X.(*ast.StarExpr)
				var t *ast.Ident
				if st != nil {
					t, _ = st.X.(*ast.Ident)
				}
				if a, ok := c.Args[0].(*ast.Ident); ok && t != nil && t.Obj == nil || ok && t != nil && t.Obj != nil && t.Obj.Kind == ast.Typ {
					if a.Name == "nil" && a.Obj == nil {
						ts = append(ts, t.Name)
						continue
					}
				}
			}
		}
		rest = append(rest, v)
	}
	return rest, ts
}

// recvType is the name of a receiver's type: T in T, *T, T[K] and *T[K, V].
func recvType(x ast.Expr) string {
	for {
		switch t := x.(type) {
		case *ast.StarExpr:
			x = t.X
		case *ast.ParenExpr:
			x = t.X
		case *ast.IndexExpr:
			x = t.X
		case *ast.IndexListExpr:
			x = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}

// reached is every declaration that the package's load reaches, as far as the
// package itself shows.
func (ix *pkgIndex) reached() []*pkgDecl {
	return reachOf(map[string]*pkgIndex{ix.path: ix}).order
}

// loadReach is what the load of a set of packages reaches.
type loadReach struct {
	order []*pkgDecl
	// names and sels are, for each package, every name that what is
	// reached may use of it, and every method name that it may call.
	names, sels map[*pkgIndex]map[string]bool
}

// reachOf is what the load of every package of pkgs, by import path, reaches:
// from each package's roots, within the package as reached does, and to a
// name of another package of pkgs that an import of it names.
func reachOf(pkgs map[string]*pkgIndex) *loadReach {
	lr := &loadReach{names: map[*pkgIndex]map[string]bool{}, sels: map[*pkgIndex]map[string]bool{}}
	seen := map[*pkgDecl]bool{}
	type at struct {
		ix *pkgIndex
		i  int
	}
	var queue []at
	push := func(ix *pkgIndex, is []int) {
		for _, i := range is {
			if d := ix.decls[i]; !seen[d] {
				seen[d] = true
				queue = append(queue, at{ix, i})
			}
		}
	}
	want := func(of map[*pkgIndex]map[string]bool, ix *pkgIndex, name string) {
		if of[ix] == nil {
			of[ix] = map[string]bool{}
		}
		of[ix][name] = true
	}
	paths := make([]string, 0, len(pkgs))
	for p := range pkgs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		ix := pkgs[p]
		for i, d := range ix.decls {
			root := d.root
			for _, t := range d.nilTo {
				root = root || !ix.types[t]
			}
			if root {
				push(ix, []int{i})
			}
		}
	}
	for len(queue) > 0 {
		ix, d := queue[0].ix, queue[0].ix.decls[queue[0].i]
		queue = queue[1:]
		lr.order = append(lr.order, d)
		for _, r := range d.refs {
			want(lr.names, ix, r)
			push(ix, ix.byName[r])
			push(ix, ix.ofType[r])
		}
		for _, s := range d.sels {
			want(lr.sels, ix, s)
			push(ix, ix.methods[s])
		}
		for _, e := range d.ext {
			if to := pkgs[e[0]]; to != nil && to != ix {
				want(lr.names, to, e[1])
				push(to, to.byName[e[1]])
			}
		}
	}
	return lr
}

// checkReach refuses a merge that changes, in a package of loadPkgRe whose Go
// files it changes, what the load of the module's packages reaches at m: a
// declaration of the package that p's build did not hold in that form, or one
// that p held and m takes out while the load still names it, a func init and
// a package variable whose initializer calls among them.
func (g gitCheckout) checkReach(ctx context.Context, p, m string, changes []change) error {
	dirs := map[string]bool{}
	for _, c := range changes {
		for _, n := range []string{c.src, c.dst} {
			if strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") && loadPkgRe.MatchString(n) && goDir(path.Dir(n)) {
				dirs[path.Dir(n)] = true
			}
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	list := make([]string, 0, len(dirs))
	for d := range dirs {
		list = append(list, d)
	}
	sort.Strings(list)
	mod, err := g.moduleAt(ctx, m)
	if err != nil {
		return err
	}
	lr := reachOf(mod.pkgs)
	for _, dir := range list {
		was, err := g.pkgIndexAt(ctx, p, dir, false)
		if err != nil {
			return err
		}
		is := mod.pkgs[mod.dirs[dir]]
		if is == nil {
			is, _ = indexPackage(nil, true)
		}
		before := make([]string, 0, len(was.decls))
		for _, d := range was.decls {
			before = append(before, d.key)
		}
		var after, all []string
		what, of := map[string]string{}, map[*pkgDecl]bool{}
		for _, d := range is.decls {
			all, of[d] = append(all, d.key), true
		}
		for _, d := range lr.order {
			if of[d] {
				after = append(after, d.key)
				what[d.key] = d.what
			}
		}
		if new := gained(before, after); len(new) > 0 {
			return fmt.Errorf("adds or changes %s in %s, which runs when the package loads", what[new[0]], dir)
		}
		gone := map[string]int{}
		for _, k := range gained(all, before) {
			gone[k]++
		}
		for _, d := range was.decls {
			if gone[d.key] > 0 && was.stillNamed(d, lr.names[is], lr.sels[is]) {
				return fmt.Errorf("takes out or changes %s in %s, which the load of the package named", d.what, dir)
			}
		}
	}
	return nil
}

// stillNamed reports whether d, a declaration of ix that a merge takes out or
// changes, is one that the load at the merge still names, by names and sels:
// a root, since a root runs whether named or not; a method whose name is
// called, or an exported method of a type that is named, whose call may now
// land on a method that it hid; and a function, type, variable or constant
// whose name is used.
func (ix *pkgIndex) stillNamed(d *pkgDecl, names, sels map[string]bool) bool {
	if d.root {
		return true
	}
	for _, t := range d.nilTo {
		if !ix.types[t] {
			return true
		}
	}
	if d.recv != "" {
		m := d.names[0]
		if sels[m] {
			return true
		}
		mates := ix.mates[d.recv]
		if mates == nil {
			mates = []string{d.recv}
		}
		return token.IsExported(m) && slices.ContainsFunc(mates, func(t string) bool { return names[t] })
	}
	return slices.ContainsFunc(d.names, func(n string) bool { return names[n] })
}

// goDir reports whether the go command builds the Go files of dir: not in
// testdata, nor in a directory whose name starts with . or _.
func goDir(dir string) bool {
	for _, el := range strings.Split(dir, "/") {
		if el == "testdata" || strings.HasPrefix(el, ".") && el != "." || strings.HasPrefix(el, "_") {
			return false
		}
	}
	return true
}

// modIndex is the packages of the module at a commit, the modules nested in
// it included.
type modIndex struct {
	pkgs map[string]*pkgIndex // by import path
	dirs map[string]string    // a package's directory -> its import path
}

// moduleAt reads every package of the module at commit (indexPackage, with
// every file that some Go builds).
func (g gitCheckout) moduleAt(ctx context.Context, commit string) (*modIndex, error) {
	bad := errors.New("cannot read the module's packages here")
	out, err := g.git(ctx, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, bad
	}
	var names, blobs []string
	for _, e := range strings.Split(string(out), "\x00") {
		if e == "" {
			continue
		}
		head, name, ok := strings.Cut(e, "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 3 {
			return nil, bad
		}
		isMod := path.Base(name) == "go.mod"
		if !isMod && (!strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go")) || !goDir(path.Dir(name)) || f[1] != "blob" {
			continue
		}
		if f[0] != "100644" && f[0] != "100755" {
			return nil, fmt.Errorf("holds %s, which is not a plain file", name)
		}
		names, blobs = append(names, name), append(blobs, f[2])
	}
	got, err := g.readBlobs(ctx, blobs)
	if err != nil {
		return nil, bad
	}
	modules := map[string]string{} // a module's directory -> its path
	byDir := map[string]map[string][]byte{}
	for i, name := range names {
		dir := path.Dir(name)
		if path.Base(name) == "go.mod" {
			if mp := modfile.ModulePath(got[i]); mp != "" {
				modules[dir] = mp
			}
			continue
		}
		if byDir[dir] == nil {
			byDir[dir] = map[string][]byte{}
		}
		byDir[dir][name] = got[i]
	}
	mod := &modIndex{pkgs: map[string]*pkgIndex{}, dirs: map[string]string{}}
	for dir, files := range byDir {
		ip := ""
		for d := dir; ; d = path.Dir(d) {
			if mp, ok := modules[d]; ok {
				ip = mp
				if d != dir {
					ip += "/" + strings.TrimPrefix(dir, d+"/")
				}
				break
			}
			if d == "." {
				break
			}
		}
		if ip == "" {
			continue // no module holds it
		}
		ix, err := indexPackage(files, true)
		if err != nil {
			return nil, err
		}
		ix.path = ip
		mod.pkgs[ip], mod.dirs[dir] = ix, ip
	}
	return mod, nil
}

// pkgIndexAt reads the package in dir at commit (indexPackage).
func (g gitCheckout) pkgIndexAt(ctx context.Context, commit, dir string, anyGo bool) (*pkgIndex, error) {
	bad := fmt.Errorf("cannot read the package %s here", dir)
	out, err := g.git(ctx, "ls-tree", "-z", "--full-tree", commit, "--", dir+"/")
	if err != nil {
		return nil, bad
	}
	var names, blobs []string
	for _, e := range strings.Split(string(out), "\x00") {
		if e == "" {
			continue
		}
		head, name, ok := strings.Cut(e, "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 3 || path.Dir(name) != dir {
			return nil, bad
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || f[1] == "tree" {
			continue
		}
		if f[0] != "100644" && f[0] != "100755" {
			return nil, fmt.Errorf("holds %s, a Go file that is not a plain file", name)
		}
		names, blobs = append(names, name), append(blobs, f[2])
	}
	got, err := g.readBlobs(ctx, blobs)
	if err != nil {
		return nil, bad
	}
	files := map[string][]byte{}
	for i, name := range names {
		files[name] = got[i]
	}
	return indexPackage(files, anyGo)
}

// readBlobs reads blobs with one git cat-file --batch.
func (g gitCheckout) readBlobs(ctx context.Context, blobs []string) ([][]byte, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	bad := errors.New("cannot read the blobs")
	out, err := g.gitInput(ctx, []byte(strings.Join(blobs, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, bad
	}
	got := make([][]byte, 0, len(blobs))
	r := bufio.NewReader(bytes.NewReader(out))
	for _, blob := range blobs {
		head, err := r.ReadString('\n')
		f := strings.Fields(head)
		if err != nil || len(f) != 3 || f[0] != blob || f[1] != "blob" {
			return nil, bad
		}
		n, err := strconv.Atoi(f[2])
		if err != nil || n < 0 {
			return nil, bad
		}
		b := make([]byte, n+1)
		if _, err := io.ReadFull(r, b); err != nil || b[n] != '\n' {
			return nil, bad
		}
		got = append(got, b[:n])
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		return nil, bad
	}
	return got, nil
}
