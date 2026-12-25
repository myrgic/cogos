//go:build !windows

package kernelrestart

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeBin(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestHost_Health(t *testing.T) {
	body := `{"status":"ok","version":"dev-main-gaaaaaaa","workspace":"/ws","build_tags":{"mismatch":true},"managed_sessions":{"turns_running":2}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	h := Host{Target{HealthURL: srv.URL}}
	got, err := h.Health(context.Background())
	if err != nil || got.Status != "ok" || got.Version != "dev-main-gaaaaaaa" || got.Workspace != "/ws" || !got.IndexBroken || got.TurnsRunning == nil || *got.TurnsRunning != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	body = `{"status":"ok"}`
	if got, err := h.Health(context.Background()); err != nil || got.TurnsRunning != nil {
		t.Errorf("a missing count reads as %v, %v", got.TurnsRunning, err)
	}
	body = `<html>`
	if _, err := h.Health(context.Background()); err == nil {
		t.Error("a page that is not health was read as health")
	}
}

func TestHost_Systemctl(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("LOG", log)
	t.Setenv("XDG_RUNTIME_DIR", "")
	fakeBin(t, "systemctl", `echo "$XDG_RUNTIME_DIR $*" >> "$LOG"
case "$2" in show) printf 'MainPID=42\nActiveState=active\nInvocationID=abc\n';; restart) exit 3;; esac`)
	h := Host{Target{Unit: "cogos-kernel.service"}}
	u, err := h.Unit(context.Background())
	if err != nil || u != (UnitInfo{InvocationID: "abc", ActiveState: "active", MainPID: 42}) {
		t.Fatalf("%+v, %v", u, err)
	}
	if err := h.Restart(context.Background()); err == nil {
		t.Error("a refused restart is no error")
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || !strings.HasSuffix(lines[1], " --user reset-failed cogos-kernel.service") || !strings.HasSuffix(lines[2], " --user restart cogos-kernel.service") {
		t.Errorf("commands:\n%s", b)
	}
	if !strings.HasPrefix(lines[0], "/run/user/") {
		t.Errorf("no runtime directory: %s", lines[0])
	}
}

func TestLaunch(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("LOG", log)
	fakeBin(t, "systemd-run", `for a in "$@"; do echo "$a"; done > "$LOG"`)
	id, err := NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := Launch(context.Background(), "/b/cogos", "/w s", id); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	got := string(b)
	if !strings.HasSuffix(got, "--\n/b/cogos\n--workspace\n/w s\nkernel-restart\nrun\n--id\n"+id+"\n") || !strings.Contains(got, "--unit=cogos-restart-"+id+"\n") {
		t.Errorf("arguments:\n%s", got)
	}
	if err := Launch(context.Background(), "/b/cogos", "/w", "x; rm -rf"); err == nil {
		t.Error("took an id that is none")
	}
}

// A repository whose "build" is a small script stands in for the kernel's.
func TestBuildFrom(t *testing.T) {
	for _, n := range []string{"git", "make", "go"} {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip("no " + n)
		}
	}
	t.Setenv("SOME_TOKEN", "do-not-leak")
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "uploadpack.allowAnySHA1InWant=true"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commitMakefile := func(recipe string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "Makefile"), []byte("build:\n"+recipe), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "--allow-empty", "-m", "x")
		return git("rev-parse", "HEAD")
	}
	git("init", "-q")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	script := "\t@printf '#!/bin/sh\\necho \"cogos version=%s build=now\"\\n' \"$(VERSION)\" > cog; chmod +x cog\n"
	good := commitMakefile("\t@test \"$$GOPROXY\" = off && test -z \"$$SOME_TOKEN\"\n" + script)
	lies := commitMakefile("\t@printf '#!/bin/sh\\necho \"cogos version=other build=now\"\\n' > cog; chmod +x cog\n")
	needs := commitMakefile("\t@echo 'module lookup disabled by GOPROXY=off' >&2; exit 1\n")
	breaks := commitMakefile("\t@echo 'undefined: foo' >&2; exit 1\n")
	nothing := commitMakefile("\t@true\n")

	dir := t.TempDir()
	if err := buildFrom(context.Background(), repo, good, "dev-main-gabc", dir); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(dir, "cogos"), "version").Output(); err != nil || !strings.Contains(string(out), "version=dev-main-gabc ") {
		t.Errorf("built %q, %v", out, err)
	}
	for c, want := range map[string]string{
		lies: "does not say its version", needs: "a Go module that is not on this machine", breaks: "undefined: foo",
		nothing: "left no kernel", sha('d'): "could not be fetched",
	} {
		if err := buildFrom(context.Background(), repo, c, "dev-main-gabc", t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", c[:7], err, want)
		}
	}
}
