package kernelrestart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Host is the machine itself: a kernel run as a systemd user unit, built with
// the Go toolchain and the module cache that are already on it.
type Host struct{ Target Target }

// Health reads the kernel's /health.
func (h Host) Health(ctx context.Context) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.Target.HealthURL, nil)
	if err != nil {
		return Health{}, err
	}
	// No proxy: this is the loopback address.
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return Health{}, err
	}
	defer resp.Body.Close()
	var b struct {
		Status    string `json:"status"`
		Version   string `json:"version"`
		Workspace string `json:"workspace"`
		BuildTags struct {
			Mismatch bool `json:"mismatch"`
		} `json:"build_tags"`
		ManagedSessions struct {
			TurnsRunning *int `json:"turns_running"`
		} `json:"managed_sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&b); err != nil {
		return Health{}, err
	}
	return Health{Status: b.Status, Version: b.Version, Workspace: b.Workspace,
		TurnsRunning: b.ManagedSessions.TurnsRunning, IndexBroken: b.BuildTags.Mismatch}, nil
}

// Unit asks systemd about the kernel's unit.
func (h Host) Unit(ctx context.Context) (UnitInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := userCommand(ctx, "systemctl", "--user", "show", "-p", "InvocationID,ActiveState,MainPID", "--", h.Target.Unit).Output()
	if err != nil {
		return UnitInfo{}, err
	}
	var u UnitInfo
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "InvocationID":
			u.InvocationID = v
		case "ActiveState":
			u.ActiveState = v
		case "MainPID":
			u.MainPID, _ = strconv.Atoi(v)
		}
	}
	return u, nil
}

// Restart restarts the kernel's unit, first clearing systemd's count of failed
// starts, which would make it refuse the rollback.
func (h Host) Restart(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	_ = userCommand(ctx, "systemctl", "--user", "reset-failed", "--", h.Target.Unit).Run()
	err := userCommand(ctx, "systemctl", "--user", "restart", "--", h.Target.Unit).Run()
	if ctx.Err() != nil {
		return nil // the order stands, systemd is still at it
	}
	return err
}

// Launch starts this same binary as the updater of run id, in a unit of its own.
func Launch(ctx context.Context, exe, workspace, id string) error {
	if !ValidID(id) {
		return errors.New("not a restart id")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := []string{"--user", "--collect", "--quiet", "--unit=cogos-restart-" + id, "--property=Type=exec",
		"--setenv=PATH=" + os.Getenv("PATH")}
	for _, k := range goVars { // or the build would look elsewhere than Preflight did
		if v := os.Getenv(k); v != "" {
			args = append(args, "--setenv="+k+"="+v)
		}
	}
	out, err := userCommand(ctx, "systemd-run", append(args,
		"--", exe, "--workspace", workspace, "kernel-restart", "run", "--id", id)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, clip(string(out), 200))
	}
	return nil
}

// userCommand is a command that talks to the user's own systemd.
func userCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
	}
	return cmd
}

// Build fetches exactly commit, with its history, into a new directory, hands
// the checkout to check, and builds it there if check lets it. It
// downloads no Go toolchain and no Go module: one that is not on the machine
// yet fails the build, because installing it is not a restart's to decide. The
// modules that are there are taken as they are. The sources lie beside dir, not
// in the shared temporary directory, so that they stay what was checked while
// they compile.
func (h Host) Build(ctx context.Context, commit, version, dir string, check SourceCheck) error {
	return buildFrom(ctx, RepoURL, commit, version, dir, check)
}

// Preflight does everything that Build does before it compiles, check
// included, keeps nothing, and says which Go would build commit.
func (h Host) Preflight(ctx context.Context, commit string, check SourceCheck) (goVersion string, err error) {
	return preflightFrom(ctx, RepoURL, commit, h.Target.Root, check)
}

// checkingPrefix keeps the directories of the kernel's own checks apart from the
// updater's, which clears away what an earlier updater left.
const checkingPrefix = ".checking-"

func preflightFrom(ctx context.Context, repo, commit, root string, check SourceCheck) (string, error) {
	left, _ := filepath.Glob(filepath.Join(root, checkingPrefix+"*")) // of a kernel that died: checks run one at a time
	for _, p := range left {
		_ = os.RemoveAll(p)
	}
	s, err := newSource(ctx, repo, commit, root, checkingPrefix, check)
	if err != nil {
		return "", err
	}
	defer s.remove()
	return s.goVersion, nil
}

func buildFrom(ctx context.Context, repo, commit, version, dir string, check SourceCheck) error {
	s, err := newSource(ctx, repo, commit, filepath.Dir(dir), ".source-", check)
	if err != nil {
		return err
	}
	defer s.remove()
	if out, err := s.run(ctx, s.src, "make", "build", "VERSION="+version); err != nil {
		if strings.Contains(out, "GOPROXY=off") {
			return errNoModule
		}
		return fmt.Errorf("the compiler stopped (%s)", clip(tail(out), 300))
	}
	bin := filepath.Join(dir, "cogos")
	if err := copyExecutable(filepath.Join(s.src, "cog"), bin); err != nil {
		return errors.New("the build left no kernel")
	}
	out, err := s.run(ctx, s.src, bin, "version")
	if err != nil || !strings.Contains(" "+out, " version="+version+" ") {
		return errors.New("the new kernel does not run, or does not say its version")
	}
	return nil
}

var errNoModule = errors.New("it needs a Go module that is not on this machine yet, and installing one is not done from here")

// source is a checkout of one commit that is ready to compile: a Go that is new
// enough for it is first on env's PATH, and every module it needs is there.
type source struct {
	work, src, tmp string
	env            []string
	goVersion      string // like go1.25.0
}

func (s *source) remove() { _ = os.RemoveAll(s.work) }

func (s *source) run(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, s.env, 5*time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	killWithChildren(cmd)
	err := cmd.Run()
	return out.String(), err
}

// newSource makes a source in a new directory under root, and hands it to check
// (when set) before anything in it runs. The caller removes it. What may pass on
// a second try, a lack of time or of GitHub, is a Refusal that says so.
func newSource(ctx context.Context, repo, commit, root, prefix string, check SourceCheck) (_ *source, err error) {
	work, err := os.MkdirTemp(root, prefix)
	if err != nil {
		return nil, errors.New("the builds directory cannot be written")
	}
	s := &source{work: work, src: filepath.Join(work, "src"), tmp: filepath.Join(work, "tmp")}
	defer func() {
		if err != nil {
			s.remove()
			if ctx.Err() != nil { // then what the killed command left says nothing
				err = &Refusal{Msg: "there was not enough time to fetch and check the sources", Later: true}
			}
		}
	}()
	for _, d := range []string{s.src, s.tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, errors.New("the builds directory cannot be written")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("no home directory")
	}
	s.env = buildEnv(home, s.tmp)
	if err := s.fetch(ctx, repo, commit); err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(ctx, gitCheckout{dir: s.src, target: commit, env: s.env}); err != nil {
			return nil, err
		}
	}
	goBin, err := s.findGo(ctx, home)
	if err != nil {
		return nil, err
	}
	if err := s.findTools(ctx, goBin); err != nil {
		return nil, err
	}
	if out, err := s.run(ctx, s.src, goBin, "list", "-deps", "-tags", "fts5", "./cmd/cogos"); err != nil {
		if strings.Contains(out, "GOPROXY=off") {
			return nil, errNoModule
		}
		return nil, fmt.Errorf("Go cannot load the sources (%s)", clip(tail(out), 300))
	}
	return s, nil
}

func (s *source) fetch(ctx context.Context, repo, commit string) error {
	git := func(args ...string) (string, error) {
		return s.run(ctx, s.src, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "init.defaultBranch=main"}, args...)...)
	}
	if _, err := git("init", "--quiet"); err != nil {
		return errors.New("git could not start")
	}
	// The whole history, for the content check (content.go) and to tell the
	// live build's commit by its short name.
	if out, err := git("fetch", "--quiet", "--no-tags", repo, commit); err != nil {
		return &Refusal{Msg: "the commit could not be fetched (" + clip(tail(out), 200) + ")", Later: true}
	}
	// The build compiles the bytes that were committed, which are what a
	// review and the content check read. A .gitattributes of the commit's could
	// otherwise have git write other bytes (working-tree-encoding, eol, ident,
	// filters), and the repository's own attributes file outranks it.
	info := filepath.Join(s.src, ".git", "info")
	if err := errors.Join(os.MkdirAll(info, 0o700), os.WriteFile(filepath.Join(info, "attributes"), []byte(noAttributes), 0o600)); err != nil {
		return errors.New("git could not start")
	}
	if out, err := git("checkout", "--quiet", "--detach", commit); err != nil {
		return fmt.Errorf("the commit could not be checked out (%s)", clip(tail(out), 200))
	}
	if head, err := git("rev-parse", "HEAD"); err != nil || strings.TrimSpace(head) != commit {
		return errors.New("the checkout is not the commit that was reviewed")
	}
	if left, err := git("status", "--porcelain"); err != nil || strings.TrimSpace(left) != "" {
		return errors.New("the checkout differs from the commit that was reviewed")
	}
	return s.committedBytes(git)
}

// noAttributes unsets every attribute that changes what a checkout writes, and
// has git merge every file as text, so that the content check's merge-tree
// sees a conflict that a committed merge=union or a merge driver would hide.
const noAttributes = "* -text -eol -crlf -ident -filter -working-tree-encoding merge=text\n"

// committedBytes wants every file of the checkout to hash to its blob, read
// without any filter: git status compares through the attributes, so it does
// not see bytes that they changed.
func (s *source) committedBytes(git func(args ...string) (string, error)) error {
	differs := errors.New("the checkout differs from the commit that was reviewed")
	out, err := git("ls-files", "--stage", "-z")
	if err != nil {
		return differs
	}
	var paths, blobs []string
	for _, e := range strings.Split(out, "\x00") {
		if e == "" {
			continue
		}
		info, name, ok := strings.Cut(e, "\t")
		f := strings.Fields(info)
		if !ok || len(f) != 3 || f[2] != "0" {
			return differs
		}
		switch f[0] {
		case "100644", "100755":
			paths, blobs = append(paths, name), append(blobs, f[1])
		case "120000":
			to, err := os.Readlink(filepath.Join(s.src, name))
			want, err2 := git("cat-file", "blob", f[1])
			if err != nil || err2 != nil || to != want {
				return differs
			}
		case "160000": // a submodule, which the checkout leaves empty
		default:
			return differs
		}
	}
	for len(paths) > 0 {
		n := min(len(paths), 500)
		got, err := git(append([]string{"hash-object", "--no-filters", "--"}, paths[:n]...)...)
		if err != nil || strings.Join(strings.Fields(got), " ") != strings.Join(blobs[:n], " ") {
			return differs
		}
		paths, blobs = paths[n:], blobs[n:]
	}
	return nil
}

// findGo puts the Go that builds the checkout first on env's PATH. The checkout
// declares which one it needs, on the go line of its go.work. The first that is
// new enough is taken: from PATH, from the usual places, and then the oldest of
// the toolchains that Go keeps in its module cache. Go would find those by
// itself with GOTOOLCHAIN=auto, but would also download one, or ask its checksum
// server first.
func (s *source) findGo(ctx context.Context, home string) (string, error) {
	need, err := neededGo(s.src)
	if err != nil {
		return "", err
	}
	path := os.Getenv("PATH")
	newest := ""
	for _, bin := range goCandidates(path, home) {
		if fi, err := os.Stat(bin); err != nil || fi.IsDir() {
			continue
		}
		// Not in the checkout, where a Go that is too old only complains.
		out, err := s.run(ctx, s.tmp, bin, "env", "GOVERSION")
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		f := strings.Fields(out)
		if err != nil || len(f) == 0 || !version.IsValid(f[0]) {
			continue
		}
		if version.Compare(f[0], need) >= 0 {
			s.goVersion = f[0]
			s.env = append(s.env, "PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+path)
			return bin, nil
		}
		if newest == "" || version.Compare(f[0], newest) > 0 {
			newest = f[0]
		}
	}
	if newest == "" {
		return "", fmt.Errorf("there is no Go toolchain on this machine, and it needs %s; installing one is not done from here", need)
	}
	return "", fmt.Errorf("it needs %s, and the newest Go on this machine is %s; installing one is not done from here", need, newest)
}

// findTools looks for what else a build starts.
func (s *source) findTools(ctx context.Context, goBin string) error {
	cc := "gcc"
	if out, err := s.run(ctx, s.src, goBin, "env", "CC"); err == nil && len(strings.Fields(out)) > 0 {
		cc = strings.Fields(out)[0]
	}
	for _, name := range []string{"make", cc} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("it needs %s, which is not on this machine, and installing it is not done from here", name)
		}
	}
	return nil
}

var goLine = regexp.MustCompile(`(?m)^go[ \t]+([0-9][^\s/]*)`)

func neededGo(src string) (string, error) {
	for _, name := range []string{"go.work", "go.mod"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if m := goLine.FindSubmatch(b); err == nil && m != nil && version.IsValid("go"+string(m[1])) {
			return "go" + string(m[1]), nil
		}
		break
	}
	return "", errors.New("the commit does not say which Go it needs")
}

// goCandidates is every place where a Go may be, the preferred ones first.
func goCandidates(path, home string) []string {
	var bins []string
	for _, d := range append(filepath.SplitList(path), "/usr/local/go/bin", filepath.Join(home, "go", "bin"), filepath.Join(home, ".local", "go", "bin")) {
		if filepath.IsAbs(d) {
			bins = append(bins, filepath.Join(d, "go"))
		}
	}
	cache := os.Getenv("GOMODCACHE")
	if cache == "" {
		gopath := filepath.Join(home, "go")
		if l := filepath.SplitList(os.Getenv("GOPATH")); len(l) > 0 && l[0] != "" {
			gopath = l[0]
		}
		cache = filepath.Join(gopath, "pkg", "mod")
	}
	before, after := filepath.Join(cache, "golang.org", "toolchain@v0.0.1-"), "."+runtime.GOOS+"-"+runtime.GOARCH
	kept, _ := filepath.Glob(before + "go*" + after)
	slices.SortFunc(kept, func(a, b string) int {
		cut := func(d string) string { return strings.TrimSuffix(strings.TrimPrefix(d, before), after) }
		return version.Compare(cut(a), cut(b))
	})
	for _, d := range kept {
		bins = append(bins, filepath.Join(d, "bin", "go"))
	}
	return bins
}

// goVars are the settings that say where Go keeps things.
var goVars = []string{"GOMODCACHE", "GOCACHE", "GOPATH"}

// buildEnv is all a build may see of the environment: no key or token of the
// kernel's gets into it, and no setting of the user's for git or Go. The
// repository's own go.work applies, as it does in CI: the build needs it.
func buildEnv(home, tmp string) []string {
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8",
		"GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local", "GOENV=off",
		"CGO_ENABLED=1", // or a missing C compiler leaves the search index out without a word
		"TMPDIR=" + tmp,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, k := range append([]string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "GIT_SSL_CAINFO"}, goVars...) {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func copyExecutable(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// tail is the end of a command's output, where the error is.
func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return s
}
