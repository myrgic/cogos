package kernelrestart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	out, err := userCommand(ctx, "systemd-run", "--user", "--collect", "--quiet",
		"--unit=cogos-restart-"+id, "--property=Type=exec",
		"--setenv=PATH="+os.Getenv("PATH"),
		"--", exe, "--workspace", workspace, "kernel-restart", "run", "--id", id).CombinedOutput()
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

// Build fetches exactly commit into a new directory and builds it there. It
// downloads no Go module: one that is not on the machine yet fails the build,
// because installing it is not a restart's to decide. The modules that are
// there are taken as they are. The sources lie beside dir, not in the shared
// temporary directory, so that they stay what was checked while they compile.
func (h Host) Build(ctx context.Context, commit, version, dir string) error {
	return buildFrom(ctx, RepoURL, commit, version, dir)
}

func buildFrom(ctx context.Context, repo, commit, version, dir string) error {
	work, err := os.MkdirTemp(filepath.Dir(dir), ".source-")
	if err != nil {
		return errors.New("the builds directory cannot be written")
	}
	defer os.RemoveAll(work)
	src, tmp := filepath.Join(work, "src"), filepath.Join(work, "tmp")
	for _, d := range []string{src, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return errors.New("the builds directory cannot be written")
		}
	}
	env, err := buildEnv(tmp)
	if err != nil {
		return err
	}
	run := func(name string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir, cmd.Env, cmd.WaitDelay = src, env, 5*time.Second
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	git := func(args ...string) (string, error) {
		return run("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "init.defaultBranch=main"}, args...)...)
	}
	if _, err := git("init", "--quiet"); err != nil {
		return errors.New("git could not start")
	}
	if out, err := git("fetch", "--quiet", "--depth=1", "--no-tags", repo, commit); err != nil {
		return fmt.Errorf("the commit could not be fetched (%s)", clip(tail(out), 200))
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
	if out, err := run("make", "build", "VERSION="+version); err != nil {
		if strings.Contains(out, "GOPROXY=off") {
			return errors.New("it needs a Go module that is not on this machine yet, and installing one is not done from here")
		}
		return fmt.Errorf("the compiler stopped (%s)", clip(tail(out), 300))
	}
	bin := filepath.Join(dir, "cogos")
	if err := copyExecutable(filepath.Join(src, "cog"), bin); err != nil {
		return errors.New("the build left no kernel")
	}
	out, err := run(bin, "version")
	if err != nil || !strings.Contains(" "+out, " version="+version+" ") {
		return errors.New("the new kernel does not run, or does not say its version")
	}
	return nil
}

// buildEnv is all a build may see of the environment: no key or token of the
// kernel's gets into it, and no setting of the user's for git or Go. The
// repository's own go.work applies, as it does in CI: the build needs it.
func buildEnv(tmp string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("no home directory")
	}
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("go"); err != nil {
		found := false
		for _, d := range []string{"/usr/local/go/bin", filepath.Join(home, "go", "bin"), filepath.Join(home, ".local", "go", "bin")} {
			if _, err := os.Stat(filepath.Join(d, "go")); err == nil {
				path, found = d+string(os.PathListSeparator)+path, true
				break
			}
		}
		if !found {
			return nil, errors.New("there is no Go toolchain on this machine")
		}
	}
	env := []string{"HOME=" + home, "PATH=" + path, "LANG=C.UTF-8",
		"GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local", "GOENV=off",
		"CGO_ENABLED=1", // or a missing C compiler leaves the search index out without a word
		"TMPDIR=" + tmp,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, k := range []string{"GOMODCACHE", "GOCACHE", "GOPATH",
		"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "GIT_SSL_CAINFO"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env, nil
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
