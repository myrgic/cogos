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
