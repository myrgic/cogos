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
	"syscall"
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
	Jobs     []string // run only these jobs (and report the rest as not run); empty means all
	Keep     bool     // keep the run folder (checkouts and logs) after the run
	LogLimit int64    // bytes kept per job log (default 16 MiB)
	Git      string   // git program (default "git")
	Shell    string   // bash program (default "bash")
	Now      func() time.Time
	Environ  func() []string // the runner's own environment, checked by CheckRunnerEnv (default os.Environ)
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
	for _, d := range []*string{&c.WorkDir, &c.CacheDir} {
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

	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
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
			res = runJob(ctx, cfg, mirror, runDir, full, j)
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

// runJob makes a fresh checkout of sha and runs the job's steps in it.
func runJob(ctx context.Context, cfg Config, mirror, runDir, sha string, j JobDecl) (res JobResult) {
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
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		res.Status, res.Note = StatusError, err.Error()
		return res
	}
	defer lf.Close()
	log := &cappedWriter{w: lf, left: cfg.LogLimit}
	tail := &tailBuffer{max: 40}
	out := io.MultiWriter(log, tail)
	if cfg.Keep {
		res.Log = logPath
	}

	jctx, cancel := context.WithTimeout(ctx, j.TimeoutDuration())
	defer cancel()
	env := jobEnv(cfg, jobDir)
	res.Status = StatusSuccess
	for _, s := range j.Steps {
		fmt.Fprintf(out, "==> step %s\n", s.Name)
		cmd := exec.Command(cfg.Shell, "--noprofile", "--norc", "-eo", "pipefail", "-c", s.Run)
		cmd.Dir = src
		cmd.Env = env
		cmd.Stdin = nil
		cmd.Stdout, cmd.Stderr = out, out
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := runInGroup(jctx, cmd)
		if err == nil {
			continue
		}
		res.FailedStep = s.Name
		switch {
		case errors.Is(jctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
			res.Status = StatusTimeout
			res.Note = fmt.Sprintf("timed out after %s", j.TimeoutDuration())
		case ctx.Err() != nil:
			res.Status, res.Note = StatusError, "cancelled"
		default:
			res.Status = StatusFailure
			res.Note = err.Error()
		}
		break
	}
	if log.dropped > 0 {
		fmt.Fprintf(lf, "\n[log cut: %d more bytes not kept]\n", log.dropped)
	}
	res.Tail = tail.lines()
	return res
}

// runInGroup starts cmd in its own process group and kills the whole group
// when ctx ends, so a step's children do not outlive it.
func runInGroup(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		// The step's shell has exited; its background children, if any,
		// go with the group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return err
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
		return ctx.Err()
	}
}

// jobEnv is a job's whole environment, built from nothing.
func jobEnv(cfg Config, jobDir string) []string {
	return []string{
		"PATH=" + cfg.Path,
		"HOME=" + filepath.Join(jobDir, "home"),
		"TMPDIR=" + filepath.Join(jobDir, "tmp"),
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

// cappedWriter keeps at most left bytes and counts the rest.
type cappedWriter struct {
	w       io.Writer
	left    int64
	dropped int64
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	n := int64(len(p))
	if c.left <= 0 {
		c.dropped += n
		return len(p), nil
	}
	keep := p
	if n > c.left {
		keep = p[:c.left]
		c.dropped += n - c.left
	}
	if _, err := c.w.Write(keep); err != nil {
		return 0, err
	}
	c.left -= int64(len(keep))
	return len(p), nil
}

// tailBuffer keeps the last max lines written to it, each cut to 400 bytes.
type tailBuffer struct {
	max     int
	partial []byte
	buf     []string
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	data := append(t.partial, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		t.push(string(data[:i]))
		data = data[i+1:]
	}
	if len(data) > 4096 {
		data = data[len(data)-4096:]
	}
	t.partial = append([]byte(nil), data...)
	return len(p), nil
}

func (t *tailBuffer) push(line string) {
	if len(line) > 400 {
		line = line[:400] + "…"
	}
	t.buf = append(t.buf, line)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
}

func (t *tailBuffer) lines() []string {
	out := append([]string(nil), t.buf...)
	if len(t.partial) > 0 {
		line := string(t.partial)
		if len(line) > 400 {
			line = line[:400] + "…"
		}
		out = append(out, line)
		if len(out) > t.max {
			out = out[len(out)-t.max:]
		}
	}
	return out
}
