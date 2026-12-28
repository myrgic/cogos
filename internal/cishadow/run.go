package cishadow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// DeclPath is where the declaration lives in the repository.
const DeclPath = ".cog/workflows/ci.hcl"

// Job statuses. Only success and failure are compared with Actions; the
// others say why a job has no result of its own.
const (
	StatusSuccess     = "success"
	StatusFailure     = "failure"
	StatusTimeout     = "timeout"
	StatusSkipped     = "skipped"     // a job it needs did not succeed
	StatusUnavailable = "unavailable" // a program it requires is not on PATH
	StatusError       = "error"       // the runner could not run it
)

// Config is how one run is set up.
type Config struct {
	Repo     string   // owner/name
	Source   string   // where to fetch from: a git URL or a local repository path
	Branch   string   // the default branch (default "main")
	WorkDir  string   // run folders are made here and removed afterwards unless Keep
	CacheDir string   // persistent: the git mirror and the Go caches
	Path     string   // PATH given to every job
	GoProxy  string   // GOPROXY given to every job
	Jobs     []string // run only these jobs (the rest are left out of the record); empty means all
	Keep     bool     // keep the run folder (checkouts and logs) after the run
	LogLimit int64    // bytes kept per job log (default 16 MiB)
	Git      string   // git program (default "git")
	Shell    string   // bash program (default "bash")
	Now      func() time.Time
	Environ  func() []string // the runner's own environment, checked by CheckRunnerEnv (default os.Environ)
	// TempDir is the TMPDIR jobs get: by default the runner's own temp
	// directory (os.TempDir), which is the shared system one unless the
	// runner's TMPDIR says otherwise, as on GitHub's runners. Some of the
	// repository's tests accept the system temp directory as a sticky,
	// world-writable parent of their folders and refuse any other. WorkDir
	// must not lie inside it: a job's HOME is in its run folder, and some
	// tests refuse a temp folder that holds the user's home.
	TempDir string
}

func (c *Config) defaults() error {
	if !repoRe.MatchString(c.Repo) {
		return fmt.Errorf("repo %q: want owner/name", c.Repo)
	}
	if c.Source == "" {
		c.Source = "https://github.com/" + c.Repo + ".git"
	}
	if c.Branch == "" {
		c.Branch = "main"
	}
	if !branchRe.MatchString(c.Branch) {
		return fmt.Errorf("branch %q: not a plain branch name", c.Branch)
	}
	if c.WorkDir == "" || c.CacheDir == "" {
		return errors.New("work dir and cache dir are required")
	}
	if c.TempDir == "" {
		c.TempDir = os.TempDir()
	}
	for _, d := range []*string{&c.WorkDir, &c.CacheDir, &c.TempDir} {
		abs, err := filepath.Abs(*d)
		if err != nil {
			return err
		}
		*d = abs
	}
	if c.Path == "" {
		c.Path = os.Getenv("PATH")
	}
	if c.GoProxy == "" {
		c.GoProxy = "https://proxy.golang.org,direct"
	}
	if c.LogLimit <= 0 {
		c.LogLimit = 16 << 20
	}
	if c.Git == "" {
		c.Git = "git"
	}
	if c.Shell == "" {
		c.Shell = "bash"
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Environ == nil {
		c.Environ = os.Environ
	}
	return nil
}

var (
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
	shaRe    = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	fullSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// credRe matches environment names that look like they hold a
	// credential, or a way to one (an agent socket).
	credRe = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSW|API_?KEY|CREDENTIAL|PRIVATE_?KEY|GRANT|AUTH|_PAT$|COOKIE|SESSION)`)
)

// CheckRunnerEnv refuses an environment holding a credential-looking name.
// A job runs as the runner's user, so it could read the runner's environment
// from /proc even though none of it is passed on.
func CheckRunnerEnv(environ []string) error {
	var bad []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if credRe.MatchString(name) {
			bad = append(bad, name)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("the runner's environment holds %s; start it without them (for example with env -i), since a job could read them", strings.Join(bad, ", "))
	}
	return nil
}

// Run tests one commit of the default branch (its tip when sha is empty)
// and returns its record. The record is not written; see WriteRecord.
func Run(ctx context.Context, cfg Config, sha string) (Record, error) {
	if err := cfg.defaults(); err != nil {
		return Record{}, err
	}
	if sha != "" && !shaRe.MatchString(sha) {
		return Record{}, fmt.Errorf("commit %q: want 7 to 40 lowercase hex digits", sha)
	}
	if err := CheckRunnerEnv(cfg.Environ()); err != nil {
		return Record{}, err
	}
	rec := Record{
		Schema:    RecordSchema,
		Repo:      cfg.Repo,
		Branch:    cfg.Branch,
		Workflow:  Workflow,
		Isolation: "same-user, default-branch commits only",
		StartedAt: cfg.Now().UTC(),
	}

	mirror, err := syncMirror(ctx, cfg)
	if err != nil {
		return rec, err
	}
	if sha == "" {
		sha = "refs/heads/" + cfg.Branch
	}
	full, err := gitOut(ctx, cfg, mirror, "rev-parse", "--verify", "--end-of-options", sha+"^{commit}")
	if err != nil {
		return rec, fmt.Errorf("commit %s is not in %s's %s history (fetched from %s): %w", sha, cfg.Repo, cfg.Branch, cfg.Source, err)
	}
	if !fullSHA.MatchString(full) {
		return rec, fmt.Errorf("commit %s resolved to %q", sha, full)
	}
	tip, err := gitOut(ctx, cfg, mirror, "rev-parse", "--verify", "refs/heads/"+cfg.Branch)
	if err != nil {
		return rec, err
	}
	if _, err := gitOut(ctx, cfg, mirror, "merge-base", "--is-ancestor", full, tip); err != nil {
		return rec, fmt.Errorf("commit %s is not on %s (tip %s): this prototype runs only commits that reached the default branch", full, cfg.Branch, tip)
	}
	rec.SHA, rec.BranchTip = full, tip

	src, err := gitOut(ctx, cfg, mirror, "show", tip+":"+DeclPath)
	if err != nil {
		return rec, fmt.Errorf("read %s at %s: %w", DeclPath, tip, err)
	}
	sum := sha256.Sum256([]byte(src))
	rec.WorkflowSHA256 = hex.EncodeToString(sum[:])
	wf, err := ParseWorkflow([]byte(src), tip[:12]+":"+DeclPath)
	if err != nil {
		return rec, err
	}
	want := map[string]bool{}
	for _, j := range cfg.Jobs {
		want[j] = true
	}
	for name := range want {
		found := false
		for _, j := range wf.Jobs {
			found = found || j.Name == name
		}
		if !found {
			return rec, fmt.Errorf("--jobs names %q, which the workflow does not declare", name)
		}
	}

	defer useJobUmask()()
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return rec, err
	}
	if err := checkPrivateDir(cfg.WorkDir); err != nil {
		return rec, err
	}
	if err := checkOutsideTemp(cfg.WorkDir, cfg.TempDir); err != nil {
		return rec, err
	}
	runDir, err := os.MkdirTemp(cfg.WorkDir, "run-"+full[:12]+"-")
	if err != nil {
		return rec, err
	}
	if !cfg.Keep {
		defer os.RemoveAll(runDir)
	} else {
		rec.RunDir = runDir
	}

	done := map[string]string{}
	stuck := map[int]bool{}
	for _, j := range wf.Jobs {
		if len(want) > 0 && !want[j.Name] {
			continue
		}
		res := JobResult{Name: j.Name}
		var blocked []string
		for _, n := range j.Needs {
			if done[n] != StatusSuccess {
				blocked = append(blocked, n)
			}
		}
		if len(blocked) > 0 {
			res.Status = StatusSkipped
			res.Note = "needs " + strings.Join(blocked, ", ") + ", which did not succeed or did not run"
		} else if missing := missingTools(append(append([]string{}, wf.RunsOn.Require...), j.Requires...), cfg.Path); len(missing) > 0 {
			res.Status = StatusUnavailable
			res.Missing = missing
		} else {
			res = runJob(ctx, cfg, mirror, runDir, full, j, stuck)
		}
		done[j.Name] = res.Status
		rec.Jobs = append(rec.Jobs, res)
		if ctx.Err() != nil {
			break
		}
	}
	rec.FinishedAt = cfg.Now().UTC()
	return rec, ctx.Err()
}

// syncMirror keeps a bare mirror of the default branch in the cache and
// fetches it up to date. Only the branch is fetched: no tags, no other refs.
func syncMirror(ctx context.Context, cfg Config) (string, error) {
	dir := filepath.Join(cfg.CacheDir, "git", strings.ReplaceAll(cfg.Repo, "/", "__")+".git")
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if _, err := gitOut(ctx, cfg, dir, "init", "-q", "--bare"); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	ref := "+refs/heads/" + cfg.Branch + ":refs/heads/" + cfg.Branch
	if _, err := gitOut(ctx, cfg, dir, "fetch", "-q", "--no-tags", "--prune", "--end-of-options", cfg.Source, ref); err != nil {
		return "", fmt.Errorf("fetch %s from %s: %w", cfg.Branch, cfg.Source, err)
	}
	return dir, nil
}

// checkOutsideTemp refuses a work dir that is, or lies inside, the temp
// directory jobs get as TMPDIR. Each job's HOME is in its run folder, and
// some of the repository's tests use the temp directory itself as a folder
// that must not hold the user's home.
func checkOutsideTemp(work, temp string) error {
	w, err := filepath.EvalSymlinks(work)
	if err != nil {
		return err
	}
	t, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return fmt.Errorf("temp dir %s: %w", temp, err)
	}
	if rel, err := filepath.Rel(t, w); err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return fmt.Errorf("work dir %s lies inside the temp directory %s that jobs get as TMPDIR; use a private folder outside it and outside your home", work, temp)
	}
	return nil
}

// runJob makes a fresh checkout of sha and runs the job's steps in it.
// stuck holds the leftovers of earlier jobs that could not be stopped, so
// they are reported once, by the job that left them, and not again by every
// later job.
func runJob(ctx context.Context, cfg Config, mirror, runDir, sha string, j JobDecl, stuck map[int]bool) (res JobResult) {
	res = JobResult{Name: j.Name}
	start := cfg.Now()
	defer func() { res.Seconds = cfg.Now().Sub(start).Seconds() }()

	jobDir := filepath.Join(runDir, j.Name)
	src := filepath.Join(jobDir, "src")
	for _, d := range []string{"home", "tmp", "xdg-cache", "xdg-config"} {
		if err := os.MkdirAll(filepath.Join(jobDir, d), 0o700); err != nil {
			res.Status, res.Note = StatusError, err.Error()
			return res
		}
	}
	if _, err := gitOut(ctx, cfg, runDir, "clone", "-q", "--no-checkout", "--no-hardlinks", "--end-of-options", mirror, src); err != nil {
		res.Status, res.Note = StatusError, "checkout: "+err.Error()
		return res
	}
	if _, err := gitOut(ctx, cfg, src, "checkout", "-q", "--detach", sha); err != nil {
		res.Status, res.Note = StatusError, "checkout: "+err.Error()
		return res
	}

	logPath := filepath.Join(jobDir, "job.log")
	// Steps write straight to the log file, not through a pipe: a child a
	// step leaves behind can then never hold the runner waiting for output
	// to close.
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0o600)
	if err != nil {
		res.Status, res.Note = StatusError, err.Error()
		return res
	}
	defer lf.Close()
	if cfg.Keep {
		res.Log = logPath
	}

	jctx, cancel := context.WithTimeout(ctx, j.TimeoutDuration())
	defer cancel()
	env := jobEnv(cfg, jobDir)
	res.Status = StatusSuccess
	for _, s := range j.Steps {
		fmt.Fprintf(lf, "==> step %s\n", s.Name)
		cmd := exec.Command(cfg.Shell, "--noprofile", "--norc", "-eo", "pipefail", "-c", s.Run)
		cmd.Dir = src
		cmd.Env = env
		cmd.Stdin = nil
		cmd.Stdout, cmd.Stderr = lf, lf
		sctx, stopStep := context.WithCancel(jctx)
		w := watchLog(sctx, lf, cfg.LogLimit, stopStep)
		err := runInGroup(sctx, cmd)
		stopStep()
		// The watcher may also fire just after the step ended on its own; only
		// a step it actually stopped (one that did not exit with a code of its
		// own) counts as stopped at the limit.
		stoppedAtLimit := w.wait() && !exitedOnItsOwn(err)
		killed, left := reapLeftovers(5*time.Second, stuck)
		if killed > 0 {
			fmt.Fprintf(lf, "[runner: killed %d process(es) the step left outside its process group]\n", killed)
		}
		if left > 0 {
			fmt.Fprintf(lf, "[runner: %d process(es) the step left behind could not be stopped]\n", left)
		}
		// The limit counts the whole job log, checked again once the step is
		// over, so a step that passed it and ended between two checks is the
		// one blamed, and no later step runs.
		overAfter := false
		if fi, err := lf.Stat(); err == nil && fi.Size() > cfg.LogLimit {
			overAfter = true
		}
		if err == nil && left == 0 && !overAfter {
			continue
		}
		res.FailedStep = s.Name
		var exitErr *exec.ExitError
		switch {
		case stoppedAtLimit:
			res.Status = StatusError
			res.Note = fmt.Sprintf("the step's output passed the %d-byte log limit, so it was stopped", cfg.LogLimit)
		case err == nil && left > 0:
			res.Status = StatusError
			res.Note = fmt.Sprintf("%d process(es) the step left behind could not be stopped", left)
		case err == nil:
			res.Status = StatusError
			res.Note = fmt.Sprintf("the step's output passed the %d-byte log limit", cfg.LogLimit)
		case errors.Is(jctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
			res.Status = StatusTimeout
			res.Note = fmt.Sprintf("timed out after %s", j.TimeoutDuration())
		case ctx.Err() != nil:
			res.Status, res.Note = StatusError, "cancelled"
		case errors.As(err, &exitErr):
			res.Status = StatusFailure
			res.Note = err.Error()
		default:
			// The step never ran (the shell would not start, or this OS
			// cannot run jobs): no result of the job's own.
			res.Status = StatusError
			res.Note = err.Error()
		}
		break
	}
	// The tail is read before the log is cut, so it keeps the output's end.
	res.Tail = tailLines(logPath, 40)
	if fi, err := lf.Stat(); err == nil && fi.Size() > cfg.LogLimit {
		if err := lf.Truncate(cfg.LogLimit); err == nil {
			fmt.Fprintf(lf, "\n[log cut: %d more bytes not kept]\n", fi.Size()-cfg.LogLimit)
		}
	}
	return res
}

// logCheckEvery is how often a running step's log size is checked.
const logCheckEvery = 200 * time.Millisecond

// watchLog stops the step (through stop) once the log file grows past
// limit, so runaway output cannot fill the disk. It ends with ctx.
func watchLog(ctx context.Context, lf *os.File, limit int64, stop func()) *logWatch {
	w := &logWatch{done: make(chan struct{})}
	go func() {
		defer close(w.done)
		t := time.NewTicker(logCheckEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if fi, err := lf.Stat(); err == nil && fi.Size() > limit {
					w.over.Store(true)
					stop()
					return
				}
			}
		}
	}()
	return w
}

type logWatch struct {
	over atomic.Bool
	done chan struct{}
}

// wait blocks until the watcher has ended (its context must be done) and
// reports whether it stopped the step for the log limit.
func (w *logWatch) wait() bool {
	<-w.done
	return w.over.Load()
}

// exitedOnItsOwn reports whether the step's shell ended with an exit code
// of its own, rather than being killed or never finishing.
func exitedOnItsOwn(err error) bool {
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() >= 0
}

// tailLines returns the last n lines of the file, each cut to 400 bytes.
func tailLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	const window = 64 << 10
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	off := fi.Size() - window
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if off > 0 && len(lines) > 1 {
		lines = lines[1:] // the first is probably partial
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		if len(l) > 400 {
			lines[i] = l[:400] + "…"
		}
	}
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

// jobEnv is a job's whole environment, built from nothing.
func jobEnv(cfg Config, jobDir string) []string {
	return []string{
		"PATH=" + cfg.Path,
		"HOME=" + filepath.Join(jobDir, "home"),
		"TMPDIR=" + cfg.TempDir,
		"XDG_CACHE_HOME=" + filepath.Join(jobDir, "xdg-cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(jobDir, "xdg-config"),
		"GOCACHE=" + filepath.Join(cfg.CacheDir, "go-build"),
		"GOMODCACHE=" + filepath.Join(cfg.CacheDir, "go-mod"),
		"GOLANGCI_LINT_CACHE=" + filepath.Join(cfg.CacheDir, "golangci-lint"),
		"GOPATH=" + filepath.Join(jobDir, "gopath"),
		"GOPROXY=" + cfg.GoProxy,
		"GOTOOLCHAIN=local",
		"GOFLAGS=",
		"CGO_ENABLED=1",
		"E2E_WORKSPACE=" + filepath.Join(jobDir, "tmp", "e2e-workspace"),
		"CI=true",
		"LANG=C.UTF-8",
		"TERM=dumb",
	}
}

// missingTools lists the programs not found on path.
func missingTools(tools []string, path string) []string {
	var missing []string
	seen := map[string]bool{}
	for _, t := range tools {
		if seen[t] {
			continue
		}
		seen[t] = true
		if !onPath(t, path) {
			missing = append(missing, t)
		}
	}
	return missing
}

func onPath(name, path string) bool {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

// gitOut runs git in dir with a minimal environment and returns its trimmed
// standard output.
func gitOut(ctx context.Context, cfg Config, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, cfg.Git, args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + cfg.Path,
		"HOME=" + filepath.Join(cfg.CacheDir, "git-home"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LANG=C",
	}
	if err := os.MkdirAll(filepath.Join(cfg.CacheDir, "git-home"), 0o700); err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = msg[:500] + "…"
		}
		if msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}
