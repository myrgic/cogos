//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// cliExec is how a command given the login token is run: path is the
// program argv[0] names, as an absolute path with every link resolved, and
// envPath is the PATH the child gets.
type cliExec struct {
	path    string
	envPath string
}

// maxLinkHops bounds the links followed resolving one path.
const maxLinkHops = 40

// maxInterpreterDepth bounds a chain of #! interpreters (a script whose
// interpreter is itself a script).
const maxInterpreterDepth = 4

// planCLIExec resolves and checks the program of a command given the login
// token, at config load and again just before each run of it, so that no
// other local user can put a program of their own where the token goes.
// PROTOTYPE.
//
//   - A bare argv[0] is looked up in the runner's PATH (exec.LookPath, which
//     refuses a match in a relative PATH entry); one with a slash must be
//     absolute. The first match is the one checked: a match in a directory
//     that fails the checks below is refused, not skipped.
//   - The match, with every link on the way resolved (checkExecutable),
//     must be a regular, executable file owned by this user or root and
//     writable by neither its group nor others; its directory must be
//     writable by neither (sticky or not) and owned by this user or root;
//     and checkAncestors must pass on that directory and on the directory of
//     every link the path passes through, each link itself owned by this
//     user or root.
//   - The child's PATH is the runner's PATH less every entry that is not
//     absolute, whose directory fails the same directory checks (each
//     entry links resolved, without repeats), or that holds an entry
//     another user could change or point elsewhere (checkDirEntries: every
//     file in it, links resolved, must be owned by this user or root and
//     writable by neither its group nor others), so a program the CLI
//     starts by name (git, a shell, an interpreter) cannot come from, or
//     lead to, a file another user can write. None left is refused, and so
//     is a bare argv[0] found in an entry dropped that way.
//   - A program that starts with #! must name an absolute interpreter that
//     passes the same checks; with /usr/bin/env, the program env would run
//     must be found in the child's PATH and pass them too. One that is found
//     only in a PATH entry that was dropped is refused, saying why. An env
//     line may give the program directly or after -S, and nothing else:
//     any other env option (-u, -C, -P, --unset and the rest, several of
//     which take a value), an assignment or an argument after the program
//     is refused, rather than parsed. Chains of interpreters are followed
//     up to maxInterpreterDepth.
//
// What is checked is the entry file and its chain of #! interpreters: who
// can write each. Not checked: the arguments a #! line gives an
// interpreter other than env (written by the same trusted owner as the
// file), and what a program this user or root installed goes on to load or
// run (a script's own requires and imports, node's module lookup, a
// program it starts by absolute path). Those are trusted as the installed
// program is; the child's PATH only bounds what it starts by name.
//
// The caller runs path, never argv[0] looked up again.
func planCLIExec(argv0 string) (cliExec, error) {
	safe, dropped := safePATH(os.Getenv("PATH"))
	if len(safe) == 0 {
		return cliExec{}, errors.New("no PATH entry is a directory writable only by this user or root, so the command would have no safe PATH")
	}
	p, err := lookCLI(argv0)
	if err != nil {
		return cliExec{}, err
	}
	real, err := checkExecutable(p)
	if err != nil {
		return cliExec{}, fmt.Errorf("the program %s: %w", p, err)
	}
	if !strings.ContainsRune(argv0, '/') {
		// exec.LookPath returned filepath.Join(entry, argv0).
		dir := filepath.Dir(p)
		for _, d := range dropped {
			if filepath.IsAbs(d.entry) && filepath.Clean(d.entry) == dir {
				return cliExec{}, fmt.Errorf("the program %q was found in the PATH entry %s, which the child does not get (%v), so it would not resolve there either; fix that directory or give an absolute path", argv0, d.entry, d.why)
			}
		}
	}
	if err := checkInterpreter(real, safe, dropped, 0); err != nil {
		return cliExec{}, fmt.Errorf("the program %s: %w", real, err)
	}
	return cliExec{path: real, envPath: strings.Join(safe, string(os.PathListSeparator))}, nil
}

// lookCLI finds argv[0]: a bare name in the runner's PATH, a path with a
// slash as given, which must then be absolute.
func lookCLI(argv0 string) (string, error) {
	if strings.ContainsRune(argv0, '/') {
		if !filepath.IsAbs(argv0) {
			return "", fmt.Errorf("the program %q is a relative path; give an absolute path or the bare name %s", argv0, cliCommand)
		}
		return filepath.Clean(argv0), nil
	}
	p, err := exec.LookPath(argv0)
	if err != nil {
		return "", fmt.Errorf("the program %q: %w", argv0, err)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("the program %q was found at the relative path %q; refusing it", argv0, p)
	}
	return p, nil
}

// checkCache memoizes checkAncestors and checkSafeDir by directory within
// one planCLIExec, so that checking every file of a large PATH directory
// (thousands in /usr/bin) costs about one lstat per file. A nil cache
// checks every time.
type checkCache struct {
	anc, safe map[string]error
}

func newCheckCache() *checkCache {
	return &checkCache{anc: map[string]error{}, safe: map[string]error{}}
}

func (cc *checkCache) ancestors(dir string) error {
	if cc == nil {
		return checkAncestors(dir)
	}
	if err, ok := cc.anc[dir]; ok {
		return err
	}
	err := checkAncestors(dir)
	cc.anc[dir] = err
	return err
}

func (cc *checkCache) safeDir(dir string) error {
	if cc == nil {
		return checkSafeDirUncached(dir, nil)
	}
	if err, ok := cc.safe[dir]; ok {
		return err
	}
	err := checkSafeDirUncached(dir, cc)
	cc.safe[dir] = err
	return err
}

// missingError is resolveChecked's error for a component that does not
// exist (or is not a directory where one is needed): dir, links resolved,
// is the directory it would be in.
type missingError struct {
	dir string
	err error
}

func (e *missingError) Error() string { return e.err.Error() }
func (e *missingError) Unwrap() error { return e.err }

// resolveChecked resolves every link in the absolute path p, component by
// component, and refuses a link that is not owned by this user or root or
// whose directory (or any directory above it) fails checkAncestors. It
// returns p with no link left in it.
func resolveChecked(p string) (string, error) { return resolveCheckedC(p, nil) }

func resolveCheckedC(p string, cc *checkCache) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not an absolute path", p)
	}
	rest := strings.Split(p, "/")
	cur := "/"
	hops := 0
	for len(rest) > 0 {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return "", &missingError{dir: cur, err: err}
			}
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("%s: too many links", p)
		}
		if err := cc.ancestors(cur); err != nil {
			return "", fmt.Errorf("the link %s: %w", next, err)
		}
		if err := ownedByUserOrRoot(fi); err != nil {
			return "", fmt.Errorf("the link %s: %w", next, err)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			cur = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return cur, nil
}

// checkSafeDir refuses the directory dir (links resolved) unless it is a
// directory writable by neither its group nor others (sticky or not: they
// could add a file beside what is checked), owned by this user or root,
// with checkAncestors passing on it.
func checkSafeDir(dir string) error { return checkSafeDirUncached(dir, nil) }

func checkSafeDirUncached(dir string, cc *checkCache) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("directory %s is writable by its group or by others", dir)
	}
	if err := ownedByUserOrRoot(st); err != nil {
		return fmt.Errorf("directory %s: %w", dir, err)
	}
	return cc.ancestors(dir)
}

// checkExecutable resolves p with resolveChecked and refuses the file it
// names unless it is a regular, executable file owned by this user or root,
// writable by neither its group nor others, in a directory checkSafeDir
// passes. It returns the resolved path.
func checkExecutable(p string) (string, error) {
	real, err := resolveChecked(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(real)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", real)
	}
	if err := ownedByUserOrRoot(fi); err != nil {
		return "", fmt.Errorf("%s: %w", real, err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%s is writable by its group or by others", real)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", real)
	}
	if err := checkSafeDir(filepath.Dir(real)); err != nil {
		return "", fmt.Errorf("%s: %w", real, err)
	}
	return real, nil
}

// droppedEntry is a PATH entry the child does not get, as written, and why.
type droppedEntry struct {
	entry string
	why   error
}

// safePATH splits path into the entries the child may keep (absolute,
// links resolved by resolveChecked, passing checkSafeDir and
// checkDirEntries, without repeats) and the rest, as written, with why
// each was dropped.
func safePATH(path string) (safe []string, dropped []droppedEntry) {
	seen := map[string]bool{}
	cc := newCheckCache()
	for _, e := range filepath.SplitList(path) {
		if e == "" || !filepath.IsAbs(e) {
			dropped = append(dropped, droppedEntry{e, errors.New("not an absolute path")})
			continue
		}
		real, err := resolveCheckedC(e, cc)
		if err == nil {
			err = cc.safeDir(real)
		}
		if err == nil && !seen[real] {
			err = checkDirEntries(real, cc)
		}
		if err != nil {
			dropped = append(dropped, droppedEntry{e, err})
			continue
		}
		if !seen[real] {
			seen[real] = true
			safe = append(safe, real)
		}
	}
	return safe, dropped
}

// checkDirEntries refuses the directory dir (links resolved, already
// passing checkSafeDir) as a PATH entry of the child when any entry in it
// could run, or be made to run, a file another user controls. Each entry
// is checked as checkExecutable checks a program, except that it need not
// be executable (its owner could make it so) and an entry that is not a
// link need not be a regular file (a directory or device cannot be run,
// and only this user or root, who can write dir, could replace it):
//
//   - a link must be owned by this user or root and resolve, link by link,
//     through directories checkAncestors passes (resolveChecked); a link
//     that leads nowhere is accepted only when the directory the missing
//     name would be made in passes checkSafeDir, so only this user or root
//     could create it; whatever its target's type, the target must be
//     owned by this user or root in a directory checkSafeDir passes, and a
//     directory target must pass checkSafeDir itself;
//   - a regular file (a link's target included) must be owned by this user
//     or root and writable by neither its group nor others, in a directory
//     checkSafeDir passes.
//
// It costs one lstat per entry, plus the links' components.
func checkDirEntries(dir string, cc *checkCache) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		p := filepath.Join(dir, ent.Name())
		if err := checkPathEntry(p, cc); err != nil {
			return fmt.Errorf("it holds %s: %w", p, err)
		}
	}
	return nil
}

// checkPathEntry is checkDirEntries' check of one entry, p.
func checkPathEntry(p string, cc *checkCache) error {
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed since the directory was read
		}
		return err
	}
	real := p
	if fi.Mode()&fs.ModeSymlink != 0 {
		r, err := resolveCheckedC(p, cc)
		var miss *missingError
		if errors.As(err, &miss) {
			if err := cc.safeDir(miss.dir); err != nil {
				return fmt.Errorf("a link to a missing name in %s: %w", miss.dir, err)
			}
			return nil
		}
		if err != nil {
			return err
		}
		real = r
		if fi, err = os.Lstat(real); err != nil {
			return err
		}
	}
	if real != p {
		// A link's target, whatever its type, must sit in a directory
		// only this user or root can change, or its owner could put a
		// program there later; a directory target must pass the same
		// check itself (as /usr/bin/X11 -> . does).
		if err := cc.safeDir(filepath.Dir(real)); err != nil {
			return fmt.Errorf("%s: %w", real, err)
		}
		if fi.IsDir() {
			if err := cc.safeDir(real); err != nil {
				return fmt.Errorf("%s: %w", real, err)
			}
			return nil
		}
		if err := ownedByUserOrRoot(fi); err != nil {
			return fmt.Errorf("%s: %w", real, err)
		}
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	if err := ownedByUserOrRoot(fi); err != nil {
		return fmt.Errorf("%s: %w", real, err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or by others", real)
	}
	return nil
}

// checkInterpreter refuses the program at real (already checked) when it
// starts with #! and its interpreter, or the program /usr/bin/env would run
// for it, fails checkExecutable or cannot be found in safe.
func checkInterpreter(real string, safe []string, dropped []droppedEntry, depth int) error {
	if depth > maxInterpreterDepth {
		return errors.New("too many #! interpreters in a row")
	}
	f, err := os.Open(real)
	if err != nil {
		return err
	}
	head := make([]byte, 256)
	n, err := io.ReadFull(f, head)
	f.Close()
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	head = head[:n]
	if !strings.HasPrefix(string(head), "#!") {
		return nil
	}
	line, _, _ := strings.Cut(string(head[2:]), "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return errors.New("its #! line names no interpreter")
	}
	interp := fields[0]
	if !filepath.IsAbs(interp) {
		return fmt.Errorf("its #! interpreter %q is not an absolute path", interp)
	}
	ireal, err := checkExecutable(interp)
	if err != nil {
		return fmt.Errorf("its #! interpreter %s: %w", interp, err)
	}
	if filepath.Base(interp) != "env" {
		return checkInterpreter(ireal, safe, dropped, depth+1)
	}
	name, err := envProgram(fields[1:])
	if err != nil {
		return fmt.Errorf("its #! line runs %s %s: %w", interp, strings.Join(fields[1:], " "), err)
	}
	if strings.ContainsRune(name, '/') {
		if !filepath.IsAbs(name) {
			return fmt.Errorf("its #! line runs the relative path %q", name)
		}
		r, err := checkExecutable(name)
		if err != nil {
			return fmt.Errorf("its #! program %s: %w", name, err)
		}
		return checkInterpreter(r, safe, dropped, depth+1)
	}
	for _, d := range safe {
		cand := filepath.Join(d, name)
		if !isExecutableFile(cand) {
			continue
		}
		r, err := checkExecutable(cand)
		if err != nil {
			return fmt.Errorf("its #! program %s, found as %s in the child's PATH: %w", name, cand, err)
		}
		return checkInterpreter(r, safe, dropped, depth+1)
	}
	for _, d := range dropped {
		if filepath.IsAbs(d.entry) && isExecutableFile(filepath.Join(d.entry, name)) {
			return fmt.Errorf("its #! line runs %s, found only in the PATH entry %s, which the child does not get (%v), so the interpreter would not resolve", name, d.entry, d.why)
		}
	}
	return fmt.Errorf("its #! line runs %s, which is not in the child's PATH", name)
}

// envProgram returns the program an env #! line runs, from the fields after
// env: the only field, or the only one after a leading -S (the kernel may
// hand env the rest of the line as one argument, which -S splits). Any
// other option, an option after -S, an assignment, any argument after the
// program, and anything env -S would expand or unquote ($, backslash,
// quotes) are refused, not parsed: several env options take a value (-u,
// -C, -S, -P and their long forms), BSD env's -P changes where the program
// is looked up, and an argument after the program (#!/usr/bin/env -S node
// --require ./x.js) could make it load a file this check never looks at.
func envProgram(args []string) (string, error) {
	if len(args) > 0 && args[0] == "-S" {
		args = args[1:]
	}
	if len(args) == 0 {
		return "", errors.New("no program this check can find")
	}
	if len(args) > 1 {
		return "", fmt.Errorf("the arguments %q after the program %q are refused (only a program, or -S and a program, is accepted)", strings.Join(args[1:], " "), args[0])
	}
	name := args[0]
	switch {
	case strings.HasPrefix(name, "-"):
		return "", fmt.Errorf("the env option %q is refused (only a program, or -S and a program, is accepted)", name)
	case strings.Contains(name, "="):
		return "", fmt.Errorf("the env assignment %q is refused", name)
	case strings.ContainsAny(name, "$\\\"'`"):
		return "", fmt.Errorf("the program %q holds a character env -S could expand or unquote", name)
	}
	return name, nil
}

// isExecutableFile reports whether p (links followed) is a regular file
// with an execute bit set.
func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// checkCLIFixedFiles refuses a CLI review while a credential is held when
// another user could put a file the CLI, or git run by it, reads at a fixed
// path whatever HOME is, or could create one there later: cliFixedFiles
// under cliFixedHome (a key there chooses the account), each of
// cliManagedDirs and everything below it (managed settings, applied over
// every other source, can redirect the token or run hooks), and
// cliSystemFiles (git's system configuration). Each path is walked from /
// (checkFixedPath); a managed directory that exists is then walked whole
// (checkFixedTree). An absent path is fine as long as no one else could
// create it.
func checkCLIFixedFiles() error {
	for _, f := range cliFixedFiles {
		p := filepath.Join(cliFixedHome, f)
		why := fmt.Sprintf("on the way to %s, which the Claude Code CLI reads whatever HOME is (a key there chooses the account the review runs as)", p)
		if _, err := checkFixedPath(p, why); err != nil {
			return err
		}
	}
	for _, d := range cliManagedDirs {
		why := fmt.Sprintf("in or on the way to %s, the Claude Code CLI's managed settings, which it reads whatever HOME is (an env block or hooks there could send the token elsewhere)", d)
		exists, err := checkFixedPath(d, why)
		if err != nil {
			return err
		}
		if exists {
			if err := checkFixedTree(d, why); err != nil {
				return err
			}
		}
	}
	for _, f := range cliSystemFiles {
		why := fmt.Sprintf("on the way to %s, which git, run by the Claude Code CLI, reads whatever HOME is", f)
		if _, err := checkFixedPath(f, why); err != nil {
			return err
		}
	}
	return nil
}

// checkFixedPath walks the absolute path p from /: every component that
// exists must not be a link and must be owned by this user or root; a
// directory on the way must be writable by neither its group nor others
// unless sticky (as /tmp is), and not at all (sticky or not, since others
// could then add the missing name) when the next component is missing;
// p itself, when it exists, must be writable by neither. It reports
// whether p exists; why is put in every error.
func checkFixedPath(p, why string) (bool, error) {
	comps := strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/")
	cur := "/"
	for i := 0; ; i++ {
		fi, err := os.Lstat(cur)
		if err != nil {
			return false, fmt.Errorf("checking %s: %w", p, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("%s, %s, is a link", cur, why)
		}
		if err := ownedByUserOrRoot(fi); err != nil {
			return false, fmt.Errorf("%s, %s: %w", cur, why, err)
		}
		if i == len(comps) {
			if fi.Mode().Perm()&0o022 != 0 {
				return false, fmt.Errorf("%s, %s, is writable by its group or by others", cur, why)
			}
			return true, nil
		}
		next := filepath.Join(cur, comps[i])
		_, err = os.Lstat(next)
		missing := errors.Is(err, fs.ErrNotExist)
		if err != nil && !missing {
			return false, fmt.Errorf("checking %s: %w", p, err)
		}
		if fi.Mode().Perm()&0o022 != 0 && (missing || fi.Mode()&fs.ModeSticky == 0) {
			return false, fmt.Errorf("directory %s, %s, is writable by its group or by others", cur, why)
		}
		if missing {
			return false, nil
		}
		cur = next
	}
}

// checkFixedTree refuses the directory root (already checked by
// checkFixedPath) when anything below it is a link, is neither a regular
// file nor a directory, is owned by anyone but this user or root, or is
// writable by its group or by others (a directory too, sticky or not,
// since others could add a file there, such as one in
// managed-settings.d), or when it holds more than maxManagedEntries
// entries.
func checkFixedTree(root, why string) error {
	n := 0
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("checking %s: %w", p, err)
		}
		if n++; n > maxManagedEntries {
			return fmt.Errorf("%s holds more than %d entries; refusing to trust it unchecked", root, maxManagedEntries)
		}
		fi, err := d.Info()
		if err != nil {
			return fmt.Errorf("checking %s: %w", p, err)
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s, %s, is a link", p, why)
		case !fi.IsDir() && !fi.Mode().IsRegular():
			return fmt.Errorf("%s, %s, is neither a regular file nor a directory", p, why)
		}
		if err := ownedByUserOrRoot(fi); err != nil {
			return fmt.Errorf("%s, %s: %w", p, why, err)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s, %s, is writable by its group or by others", p, why)
		}
		return nil
	})
}
