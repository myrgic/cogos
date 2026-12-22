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
//     absolute or whose directory fails the same directory checks (each
//     entry links resolved, without repeats), so a program the CLI starts by
//     name (git, a shell, an interpreter) cannot come from a directory
//     another user can write. None left is refused.
//   - A program that starts with #! must name an absolute interpreter that
//     passes the same checks; with /usr/bin/env, the program env would run
//     must be found in the child's PATH and pass them too. One that is found
//     only in a PATH entry that was dropped is refused, saying so. Chains of
//     interpreters are followed up to maxInterpreterDepth.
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

// resolveChecked resolves every link in the absolute path p, component by
// component, and refuses a link that is not owned by this user or root or
// whose directory (or any directory above it) fails checkAncestors. It
// returns p with no link left in it.
func resolveChecked(p string) (string, error) {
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
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("%s: too many links", p)
		}
		if err := checkAncestors(cur); err != nil {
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
func checkSafeDir(dir string) error {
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
	return checkAncestors(dir)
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

// safePATH splits path into the entries the child may keep (absolute,
// links resolved by resolveChecked, passing checkSafeDir, without repeats)
// and the rest, as written.
func safePATH(path string) (safe, dropped []string) {
	seen := map[string]bool{}
	for _, e := range filepath.SplitList(path) {
		if e == "" || !filepath.IsAbs(e) {
			dropped = append(dropped, e)
			continue
		}
		real, err := resolveChecked(e)
		if err == nil {
			err = checkSafeDir(real)
		}
		if err != nil {
			dropped = append(dropped, e)
			continue
		}
		if !seen[real] {
			seen[real] = true
			safe = append(safe, real)
		}
	}
	return safe, dropped
}

// checkInterpreter refuses the program at real (already checked) when it
// starts with #! and its interpreter, or the program /usr/bin/env would run
// for it, fails checkExecutable or cannot be found in safe.
func checkInterpreter(real string, safe, dropped []string, depth int) error {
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
	name := ""
	for _, a := range fields[1:] {
		if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
			continue
		}
		name = a
		break
	}
	if name == "" {
		return fmt.Errorf("its #! line runs %s with no program this check can find", interp)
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
		if filepath.IsAbs(d) && isExecutableFile(filepath.Join(d, name)) {
			return fmt.Errorf("its #! line runs %s, found only in the PATH entry %s, which the child does not get because another user could write it (or a directory above it)", name, d)
		}
	}
	return fmt.Errorf("its #! line runs %s, which is not in the child's PATH", name)
}

// isExecutableFile reports whether p (links followed) is a regular file
// with an execute bit set.
func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}
