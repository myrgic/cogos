//go:build unix

package cishadow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunLeftovers(t *testing.T) {
	f := newFixture(t)
	sha := f.commit(decl(`
  job "bg" {
    timeout = "20s"
    step "leave_child" {
      run = "sleep 30 &"
    }
  }
  job "escaped" {
    timeout = "20s"
    requires = ["setsid"]
    step "leave_session" {
      run = <<-EOT
        f="$HOME/../escaped.pid"
        setsid sh -c 'echo $$ > "$1"; exec sleep 30' sh "$f" &
        # Wait until it has left the group, so the group kill cannot catch it.
        while [ ! -s "$f" ]; do sleep 0.05; done
      EOT
    }
  }
`), nil)
	cfg := f.config()
	cfg.Keep = true
	start := time.Now()
	rec, err := Run(context.Background(), cfg, sha)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the runner waited on leftover processes (took %s)", took)
	}
	got := byName(rec)
	if got["bg"].Status != StatusSuccess {
		t.Errorf("a step that exited 0 with a background child: %s (%s)", got["bg"].Status, got["bg"].Note)
	}
	if got["escaped"].Status == StatusUnavailable {
		t.Skip("setsid not installed")
	}
	if got["escaped"].Status != StatusSuccess {
		t.Errorf("escaped: %s (%s)", got["escaped"].Status, got["escaped"].Note)
	}
	raw, err := os.ReadFile(filepath.Join(rec.RunDir, "escaped", "escaped.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" {
		// Killed and reaped: the pid no longer names a process (or names
		// some unrelated new one, which is not a sleep of ours).
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil && strings.HasPrefix(string(b), "sleep") {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the process that left its group with setsid (%d) survived the job", pid)
		}
	}
	os.RemoveAll(rec.RunDir)
}

func TestRunLogLimit(t *testing.T) {
	f := newFixture(t)
	sha := f.commit(decl(`
  job "flood" {
    timeout = "30s"
    step "s" {
      run = "yes cishadow-flood"
    }
  }
  job "cut" {
    timeout = "30s"
    step "s" {
      run = "printf '%6000s\\nFINAL-LINE\\n' x; exit 3"
    }
  }
  job "blame" {
    timeout = "30s"
    step "loud" {
      run = "printf '%6000s\\n' x"
    }
    step "quiet" {
      run = "sleep 1"
    }
  }
`), nil)
	cfg := f.config()
	cfg.Keep = true
	cfg.LogLimit = 4096
	start := time.Now()
	rec, err := Run(context.Background(), cfg, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(rec.RunDir)
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("runaway output was not stopped (took %s)", took)
	}
	got := byName(rec)
	if got["flood"].Status != StatusError || !strings.Contains(got["flood"].Note, "log limit") {
		t.Errorf("flood: %s (%s)", got["flood"].Status, got["flood"].Note)
	}
	// A step that passes the limit and ends between two checks is the one
	// blamed, and the next step does not run.
	if b := got["blame"]; b.Status != StatusError || b.FailedStep != "loud" || !strings.Contains(b.Note, "log limit") {
		t.Errorf("blame: %s at %q (%s)", b.Status, b.FailedStep, b.Note)
	}
	for _, name := range []string{"flood", "cut", "blame"} {
		fi, err := os.Stat(filepath.Join(rec.RunDir, name, "job.log"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() > cfg.LogLimit+200 {
			t.Errorf("%s: log is %d bytes, limit %d", name, fi.Size(), cfg.LogLimit)
		}
	}
	// The tail is the output's real end, not the truncated file's.
	if !containsLine(got["cut"].Tail, "FINAL-LINE") {
		t.Errorf("cut: tail lost the last line: %q", got["cut"].Tail)
	}
}

func TestCheckPrivateDir(t *testing.T) {
	base := t.TempDir()
	ok := filepath.Join(base, "ok")
	if err := os.Mkdir(ok, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateDir(ok); err != nil {
		t.Errorf("private dir refused: %v", err)
	}
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{open, link, file} {
		if err := checkPrivateDir(p); err == nil {
			t.Errorf("%s: accepted", filepath.Base(p))
		}
	}
	// Run refuses such a work dir before it makes anything in it.
	f := newFixture(t)
	sha := f.commit(decl(`
  job "a" {
    timeout = "30s"
    step "s" {
      run = "true"
    }
  }
`), nil)
	cfg := f.config()
	cfg.WorkDir = open
	if _, err := Run(context.Background(), cfg, sha); err == nil || !strings.Contains(err.Error(), "open to other users") {
		t.Errorf("Run with an open work dir: %v", err)
	}
}

func TestRunUsesJobUmask(t *testing.T) {
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	f := newFixture(t)
	sha := f.commit(decl(`
  job "a" {
    timeout = "30s"
    step "s" {
      run = "test \"$(umask)\" = 0022 && mkdir d && test -z \"$(find . d -maxdepth 0 -perm -020)\""
    }
  }
`), nil)
	cfg := f.config()
	rec, err := Run(context.Background(), cfg, sha)
	if err != nil {
		t.Fatal(err)
	}
	if got := byName(rec)["a"]; got.Status != StatusSuccess {
		t.Errorf("job under a 0002 umask: %s (%s) %q", got.Status, got.Note, got.Tail)
	}
	if now := syscall.Umask(0o002); now != 0o002 {
		t.Errorf("Run left the umask at %o", now)
	}
}

func TestTempDirDefault(t *testing.T) {
	want := t.TempDir()
	t.Setenv("TMPDIR", want)
	cfg := Config{Repo: "example/repo", Source: "x", WorkDir: "w", CacheDir: "c"}
	if err := cfg.defaults(); err != nil {
		t.Fatal(err)
	}
	if cfg.TempDir != want {
		t.Fatalf("TempDir %q, want %q", cfg.TempDir, want)
	}
}
