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
	if len(lines) != 3 || !strings.HasSuffix(lines[1], " --user reset-failed -- cogos-kernel.service") || !strings.HasSuffix(lines[2], " --user restart -- cogos-kernel.service") {
		t.Errorf("commands:\n%s", b)
	}
	if !strings.HasPrefix(lines[0], "/run/user/") {
		t.Errorf("no runtime directory: %s", lines[0])
	}
}

// An order that systemd is still carrying out when the wait for it ends stands.
func TestHost_RestartStillUnderWay(t *testing.T) {
	fakeBin(t, "systemctl", "case \"$*\" in *restart*) sleep 5 ;; esac\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := (Host{Target: Target{Unit: "kernel.service"}}).Restart(ctx); err != nil {
		t.Errorf("= %v", err)
	}
}

func TestLaunch(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("LOG", log)
	fakeBin(t, "systemd-run", `for a in "$@"; do echo "$a"; done > "$LOG"`)
	id := NewID(time.Now())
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
	builds := t.TempDir()
	good := commitMakefile("\t@test \"$$GOPROXY\" = off && test -z \"$$SOME_TOKEN\" && test \"$$CGO_ENABLED\" = 1\n" +
		"\t@case \"$$PWD $$TMPDIR\" in " + builds + "/.source-*/src\\ " + builds + "/.source-*/tmp) ;; *) exit 1 ;; esac\n" + script)
	lies := commitMakefile("\t@printf '#!/bin/sh\\necho \"cogos version=other build=now\"\\n' > cog; chmod +x cog\n")
	needs := commitMakefile("\t@echo 'module lookup disabled by GOPROXY=off' >&2; exit 1\n")
	breaks := commitMakefile("\t@echo 'undefined: foo' >&2; exit 1\n")
	nothing := commitMakefile("\t@true\n")

	dir := filepath.Join(builds, "new")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := buildFrom(context.Background(), repo, good, "dev-main-gabc", dir); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(builds); err != nil || len(left) != 1 {
		t.Errorf("the sources were left behind: %v, %v", left, err)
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

// The repository builds only as a workspace: its go.mod names modules that only
// go.work resolves. And no setting of the user's reaches the build.
func TestBuildFrom_GoWorkspace(t *testing.T) {
	for _, n := range []string{"git", "make", "go"} {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip("no " + n)
		}
	}
	repo, home := t.TempDir(), t.TempDir()
	write := func(root, name, body string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cache, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", strings.TrimSpace(string(cache)))
	write(repo, "go.work", "go 1.21\n\nuse (\n\t.\n\t./lib\n)\n")
	write(repo, "go.mod", "module example.invalid/app\n\ngo 1.21\n")
	write(repo, "main.go", "package main\n\nimport \"example.invalid/lib\"\n\nvar version string\n\nfunc main() { println(lib.Name, version) }\n")
	write(repo, "lib/go.mod", "module example.invalid/lib\n\ngo 1.21\n")
	write(repo, "lib/lib.go", "package lib\n\nimport \"fmt\"\n\nvar Name = fmt.Sprint(\"reviewed\")\n")
	write(repo, ".gitattributes", "*.go filter=swap\n")
	write(repo, "Makefile", "build:\n\t@test -z \"$$(go env CGO_CFLAGS | grep evil)\"\n\tgo build -o app .\n\t@printf '#!/bin/sh\\necho \"cogos version=$(VERSION) build=now\"\\n' > cog; chmod +x cog\n")
	for _, args := range [][]string{{"init", "-q"}, {"config", "uploadpack.allowAnySHA1InWant", "true"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	write(home, ".gitconfig", "[filter \"swap\"]\n\tsmudge = sed s/reviewed/swapped/\n\trequired = true\n")
	write(home, ".config/go/env", "CGO_CFLAGS=-Devil\nGOFLAGS=-tags=evil\n")
	if err := buildFrom(context.Background(), repo, strings.TrimSpace(string(head)), "dev-main-gabc", t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
