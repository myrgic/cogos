//go:build !windows

package kernelrestart

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	t.Setenv("GOMODCACHE", "/kept/mod")
	t.Setenv("GOPATH", "")
	t.Setenv("SOME_TOKEN", "do-not-leak")
	id := NewID(time.Now())
	if err := Launch(context.Background(), "/b/cogos", "/w s", id); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	got := string(b)
	if !strings.HasSuffix(got, "--\n/b/cogos\n--workspace\n/w s\nkernel-restart\nrun\n--id\n"+id+"\n") || !strings.Contains(got, "--unit=cogos-restart-"+id+"\n") {
		t.Errorf("arguments:\n%s", got)
	}
	// The build looks for Go where the dry run did, and gets no more than that.
	if !strings.Contains(got, "\n--setenv=PATH=") || !strings.Contains(got, "\n--setenv=GOMODCACHE=/kept/mod\n") || strings.Contains(got, "GOPATH") || strings.Contains(got, "do-not-leak") {
		t.Errorf("environment:\n%s", got)
	}
	if err := Launch(context.Background(), "/b/cogos", "/w", "x; rm -rf"); err == nil {
		t.Error("took an id that is none")
	}
}

// A repository whose "build" is a small script stands in for the kernel's.
func TestBuildFrom(t *testing.T) {
	for _, n := range []string{"git", "make", "go", "gcc"} {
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
	write(t, repo, "go.mod", "module example.invalid/app\n\ngo 1.21\n")
	write(t, repo, "cmd/cogos/main.go", "package main\n\nfunc main() {}\n")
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
	good := commitMakefile("\t@test \"$$GOPROXY\" = off && test \"$$GOTOOLCHAIN\" = local && test -z \"$$SOME_TOKEN\" && test \"$$CGO_ENABLED\" = 1\n" +
		"\t@case \"$$PWD $$TMPDIR\" in " + builds + "/.source-*/src\\ " + builds + "/.source-*/tmp) ;; *) exit 1 ;; esac\n" + script)
	lies := commitMakefile("\t@printf '#!/bin/sh\\necho \"cogos version=other build=now\"\\n' > cog; chmod +x cog\n")
	needs := commitMakefile("\t@echo 'module lookup disabled by GOPROXY=off' >&2; exit 1\n")
	breaks := commitMakefile("\t@echo 'undefined: foo' >&2; exit 1\n")
	nothing := commitMakefile("\t@true\n")
	// These two never get as far as make.
	write(t, repo, "cmd/cogos/index.go", "//go:build fts5\n\npackage main\n\nimport _ \"example.invalid/missing\"\n")
	write(t, repo, "go.mod", "module example.invalid/app\n\ngo 1.21\n\nrequire example.invalid/missing v1.0.0\n")
	write(t, repo, "go.sum", "example.invalid/missing v1.0.0 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\nexample.invalid/missing v1.0.0/go.mod h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n")
	missing := commitMakefile("\t@echo 'make ran' >&2; exit 1\n")
	write(t, repo, "go.mod", "module example.invalid/app\n\ngo 1.999\n")
	newer := commitMakefile("\t@echo 'make ran' >&2; exit 1\n")

	dir := filepath.Join(builds, "new")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := buildFrom(context.Background(), repo, good, "dev-main-gabc", dir, nil); err != nil {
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
		missing: "a Go module that is not on this machine", newer: "it needs go1.999, and the newest Go on this machine is go1.",
	} {
		if err := buildFrom(context.Background(), repo, c, "dev-main-gabc", t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", c[:7], err, want)
		}
	}

	// The check of the sources runs on the fetched commit, with its history,
	// before make; what it refuses is not built.
	var full string
	check := func(ctx context.Context, co Checkout) error {
		var err error
		full, err = co.FullCommit(ctx, good[:7])
		return errors.Join(err, errors.New("the sources say no"))
	}
	if err := buildFrom(context.Background(), repo, good, "dev-main-gabc", t.TempDir(), check); err == nil ||
		err.Error() != "the sources say no" || full != good {
		t.Errorf("checked build: %v, live %q", err, full)
	}
	if _, err := preflightFrom(context.Background(), repo, good, t.TempDir(), check); err == nil || err.Error() != "the sources say no" {
		t.Errorf("checked preflight: %v", err)
	}

	// The check before a build refuses what the build would, and leaves nothing.
	root := t.TempDir()
	if v, err := preflightFrom(context.Background(), repo, good, root, nil); err != nil || !strings.HasPrefix(v, "go1.") {
		t.Errorf("preflight = %q, %v", v, err)
	}
	for c, want := range map[string]string{missing: "a Go module that is not on this machine", newer: "it needs go1.999", sha('d'): "could not be fetched"} {
		if v, err := preflightFrom(context.Background(), repo, c, root, nil); err == nil || v != "" || !strings.Contains(err.Error(), want) {
			t.Errorf("preflight of %s = %q, %v, want %q", c[:7], v, err, want)
		}
	}
	// An earlier check's directory goes, an updater's that is at work stays.
	write(t, root, ".checking-1/src/x", "")
	write(t, root, ".source-1/src/x", "")
	late, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	var r *Refusal
	if _, err := preflightFrom(late, repo, good, root, nil); !errors.As(err, &r) || !r.Later || !strings.Contains(err.Error(), "not enough time") {
		t.Errorf("no time: %v", err)
	}
	if _, err := preflightFrom(context.Background(), repo, sha('d'), root, nil); !errors.As(err, &r) || !r.Later {
		t.Errorf("nothing to fetch: %v", err)
	}
	bare := t.TempDir() // a PATH with git and Go, but nothing to build with
	for _, n := range []string{"git", "go"} {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(bare, n)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bare)
	if _, err := preflightFrom(context.Background(), repo, good, root, nil); err == nil || !strings.Contains(err.Error(), "it needs make, ") {
		t.Errorf("no make: %v", err)
	}
	if left, err := os.ReadDir(root); err != nil || len(left) != 1 || left[0].Name() != ".source-1" {
		t.Errorf("the check left something behind: %v, %v", left, err)
	}
}

// What a command started ends with it when the time is up.
func TestSource_RunKillsChildren(t *testing.T) {
	s := &source{env: os.Environ()}
	mark := filepath.Join(t.TempDir(), "mark")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := s.run(ctx, t.TempDir(), "sh", "-c", "(sleep 1; echo alive > '"+mark+"') & wait"); err == nil {
		t.Error("it was not stopped")
	}
	if took := time.Since(began); took > 900*time.Millisecond {
		t.Errorf("it took %s", took)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Error("the child went on")
	}
}

func TestFindTools(t *testing.T) {
	dir := t.TempDir()
	putGo(t, filepath.Join(dir, "go"), "go1.900.0")
	t.Setenv("PATH", dir)
	s := &source{src: dir, env: os.Environ()}
	if err := s.findTools(context.Background(), filepath.Join(dir, "go")); err == nil || !strings.Contains(err.Error(), "it needs make, ") {
		t.Errorf("no make: %v", err)
	}
	if err := os.Symlink("go", filepath.Join(dir, "make")); err != nil {
		t.Fatal(err)
	}
	if err := s.findTools(context.Background(), filepath.Join(dir, "go")); err == nil || !strings.Contains(err.Error(), "it needs gcc, ") {
		t.Errorf("no C compiler: %v", err)
	}
}

func write(t *testing.T, root, name, body string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// putGo writes a stand-in for a Go of that version, which does nothing else.
func putGo(t *testing.T, bin, version string) {
	t.Helper()
	write(t, filepath.Dir(bin), "go", "#!/bin/sh\n[ \"$*\" = 'env GOVERSION' ] && echo "+version+"\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
}

func keptGo(cache, version string) string {
	return filepath.Join(cache, "golang.org", "toolchain@v0.0.1-"+version+"."+runtime.GOOS+"-"+runtime.GOARCH, "bin", "go")
}

// The checkout's go line decides which Go builds it.
func TestFindGo(t *testing.T) {
	dir, home, cache := t.TempDir(), t.TempDir(), t.TempDir()
	onPath := filepath.Join(dir, "bin", "go")
	t.Setenv("PATH", filepath.Dir(onPath)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOMODCACHE", cache)
	// Newer than any real Go that the machine may have in the usual places.
	putGo(t, onPath, "go1.900.2")
	for _, v := range []string{"go1.910.12", "go1.910.0", "go1.903.0", "go1.910.5"} {
		putGo(t, keptGo(cache, v), v)
	}
	putGo(t, keptGo(cache, "go1.910.1"), "not a version")
	for need, want := range map[string]string{
		"1.900.2": onPath, "1.900": onPath, "1.903.0": keptGo(cache, "go1.903.0"),
		"1.910.0": keptGo(cache, "go1.910.0"), "1.910.1": keptGo(cache, "go1.910.5"), "1.910.12": keptGo(cache, "go1.910.12"),
	} {
		s := &source{src: t.TempDir(), tmp: t.TempDir()}
		s.env = buildEnv(home, s.tmp)
		write(t, s.src, "go.mod", "module m\n\ngo 1.21\n")
		write(t, s.src, "go.work", "// the workspace\ngo "+need+" // declared here\n\nuse .\n")
		got, err := s.findGo(context.Background(), home)
		if err != nil || got != want {
			t.Errorf("for %s: %q, %v, want %q", need, got, err, want)
			continue
		}
		// What make starts as plain "go" is that one too.
		if out, err := s.run(context.Background(), s.src, "sh", "-c", "command -v go"); err != nil || strings.TrimSpace(out) != want {
			t.Errorf("for %s, go is %q, %v", need, out, err)
		}
	}
	s := &source{src: t.TempDir(), tmp: t.TempDir()}
	s.env = buildEnv(home, s.tmp)
	if _, err := s.findGo(context.Background(), home); err == nil || !strings.Contains(err.Error(), "does not say which Go") {
		t.Errorf("no go line: %v", err)
	}
	write(t, s.src, "go.mod", "module m\n\ngo 1.911\n")
	if _, err := s.findGo(context.Background(), home); err == nil || err.Error() != "it needs go1.911, and the newest Go on this machine is go1.910.12; installing one is not done from here" {
		t.Errorf("none new enough: %v", err)
	}
	// With no GOMODCACHE it is where Go puts it by default.
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOPATH", "")
	kept := keptGo(filepath.Join(home, "go", "pkg", "mod"), "go1.911.0")
	putGo(t, kept, "go1.911.0")
	if got, err := s.findGo(context.Background(), home); err != nil || got != kept {
		t.Errorf("default cache: %q, %v", got, err)
	}
}

// The repository builds only as a workspace: its go.mod names modules that only
// go.work resolves. And no setting of the user's reaches the build.
func TestBuildFrom_GoWorkspace(t *testing.T) {
	for _, n := range []string{"git", "make", "go", "gcc"} {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip("no " + n)
		}
	}
	repo, home := t.TempDir(), t.TempDir()
	cache, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", strings.TrimSpace(string(cache)))
	write(t, repo, "go.work", "go 1.21\n\nuse (\n\t.\n\t./lib\n)\n")
	write(t, repo, "go.mod", "module example.invalid/app\n\ngo 1.21\n")
	write(t, repo, "cmd/cogos/main.go", "package main\n\nimport \"example.invalid/lib\"\n\nvar version string\n\nfunc main() { println(lib.Name, version) }\n")
	write(t, repo, "lib/go.mod", "module example.invalid/lib\n\ngo 1.21\n")
	write(t, repo, "lib/lib.go", "package lib\n\nimport \"fmt\"\n\nvar Name = fmt.Sprint(\"reviewed\")\n")
	write(t, repo, ".gitattributes", "*.go filter=swap\n")
	write(t, repo, "Makefile", "build:\n\t@test -z \"$$(go env CGO_CFLAGS | grep evil)\"\n\tgo build -o app ./cmd/cogos\n\t@printf '#!/bin/sh\\necho \"cogos version=$(VERSION) build=now\"\\n' > cog; chmod +x cog\n")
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
	write(t, home, ".gitconfig", "[filter \"swap\"]\n\tsmudge = sed s/reviewed/swapped/\n\trequired = true\n")
	write(t, home, ".config/go/env", "CGO_CFLAGS=-Devil\nGOFLAGS=-tags=evil\n")
	// A Go that is too old comes first on PATH, and a real one is in Go's cache.
	old, modules := filepath.Join(t.TempDir(), "go"), t.TempDir()
	putGo(t, old, "go1.20.14")
	kept := filepath.Dir(filepath.Dir(keptGo(modules, "go1.21.0")))
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strings.TrimSpace(string(goroot)), kept); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", modules)
	t.Setenv("PATH", filepath.Dir(old)+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	if err := buildFrom(context.Background(), repo, strings.TrimSpace(string(head)), "dev-main-gabc", t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
}

// A .gitattributes can have a checkout write other bytes than were committed:
// with working-tree-encoding, the review and the content check read one text
// and git writes another. The fetch writes the committed bytes, and checks that
// it did.
func TestFetch_WritesTheCommittedBytes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	committed := "package main\n\nfunc main() {}\n"
	utf16 := []byte{0xff, 0xfe} // what the working tree holds, little-endian with a mark
	for _, r := range committed {
		utf16 = append(utf16, byte(r), 0)
	}
	git(repo, "init", "-q")
	git(repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	write(t, repo, ".gitattributes", "*.go working-tree-encoding=UTF-16\n")
	if err := os.WriteFile(filepath.Join(repo, "main.go"), utf16, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.go", filepath.Join(repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "-A")
	git(repo, "commit", "-q", "-m", "x")
	commit := git(repo, "rev-parse", "HEAD")
	if blob := git(repo, "cat-file", "blob", "HEAD:main.go"); blob+"\n" != committed {
		t.Fatalf("the blob is %q", blob)
	}
	// An ordinary checkout writes the other bytes.
	plain := t.TempDir()
	git(plain, "clone", "-q", repo, ".")
	if b, err := os.ReadFile(filepath.Join(plain, "main.go")); err != nil || string(b) == committed {
		t.Fatalf("an ordinary checkout wrote %q, %v", b, err)
	}

	home := t.TempDir()
	work := t.TempDir()
	s := &source{work: work, src: filepath.Join(work, "src"), tmp: filepath.Join(work, "tmp")}
	for _, d := range []string{s.src, s.tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.env = buildEnv(home, s.tmp)
	ctx := context.Background()
	if err := s.fetch(ctx, repo, commit); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(s.src, "main.go")); err != nil || string(b) != committed {
		t.Errorf("the fetch wrote %q, %v", b, err)
	}
	gitIn := func(args ...string) (string, error) { return s.run(ctx, s.src, "git", args...) }
	// A checkout that writes a link as a file of its target passes git
	// status, and not the fetch.
	other := &source{work: work, src: filepath.Join(work, "other"), tmp: s.tmp,
		env: append(buildEnv(home, s.tmp), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.symlinks", "GIT_CONFIG_VALUE_0=false")}
	if err := os.Mkdir(other.src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := other.fetch(ctx, repo, commit); err == nil || !strings.Contains(err.Error(), "differs from the commit") {
		t.Errorf("a link written as a file: %v", err)
	}
	if err := s.committedBytes(gitIn); err != nil {
		t.Errorf("committed bytes: %v", err)
	}
	// The bytes that the commit's attributes would have written.
	if err := os.WriteFile(filepath.Join(s.src, "main.go"), utf16, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.committedBytes(gitIn); err == nil || !strings.Contains(err.Error(), "differs from the commit") {
		t.Errorf("other bytes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.src, "main.go"), []byte(committed), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.src, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.go", filepath.Join(s.src, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := s.committedBytes(gitIn); err == nil {
		t.Error("a link to elsewhere passed")
	}
}
