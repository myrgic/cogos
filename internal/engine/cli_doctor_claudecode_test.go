//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Kernel PATH not discoverable and claude absent from the shell: WARN with the fallback version.
func TestDoctorClaudeCode_MissingWarns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir()) // empty dir: no claude, no claude-code
	opts := DoctorOptions{host: newFakeProc(t).host(home), kernelEndpoint: "http://127.0.0.1:6931"}

	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if len(g.Checks) != 1 || g.Checks[0].Status != StatusWarn {
		t.Fatalf("want one WARN, got %+v", g.Checks)
	}
	d := g.Checks[0].Detail
	for _, want := range []string{"not found", claudeCodeVersionFallback, "claude.ai/install.sh", "ensure-claude-code.sh"} {
		if !strings.Contains(d, want) {
			t.Errorf("detail missing %q:\n%s", want, d)
		}
	}
}

func TestDoctorClaudeCode_KernelOlderThanBinaryWarnsRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := t.TempDir()
	writeFileMode(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho '2.1.314 (Claude Code)'\n", 0o755)
	fp := newFakeProc(t)
	fp.add(100, 1000, "cogos", map[string]string{"PATH": bin}, "/system.slice/cogos-kernel.service", 6931)
	started := time.Now().Add(-2 * time.Hour)
	fp.setStart(t, 100, started)
	// The /proc/<pid> dir mtime is inode creation (later than the real start)
	// and must not be what decides.
	late := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(filepath.Join(fp.root, "100"), late, late); err != nil {
		t.Fatal(err)
	}
	opts := DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"}
	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if c := groupCheck(g, "claude code"); c == nil || c.Status != StatusWarn || !strings.Contains(c.Detail, "restart the kernel") || !strings.Contains(c.Detail, "after the kernel process started") {
		t.Fatalf("got %s", allDetail(g))
	}

	// binary older than the kernel: OK
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(filepath.Join(bin, "claude"), old, old); err != nil {
		t.Fatal(err)
	}
	g = &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if c := groupCheck(g, "claude code"); c == nil || c.Status != StatusOK {
		t.Fatalf("got %s", allDetail(g))
	}
}

// The kernel's PATH may belong to another user: name the binary, never run it.
func TestDoctorClaudeCode_OtherUsersKernelIsNotRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	bin := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"claude", "fakecli"} {
		writeFileMode(t, filepath.Join(bin, name), "#!/bin/sh\ntouch '"+ran+"'\necho '9.8.7 --flag'\n", 0o755)
	}
	fp := newFakeProc(t)
	fp.add(100, 4242, "cogos", map[string]string{"PATH": bin}, "", 6931) // host() runs as uid 1000
	opts := DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"}
	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	checkArgvContractsOnPath(g, []cliArgvContract{{provider: "p", bin: "fakecli", flags: []string{"--flag"}}},
		discoverKernelPATH(t.TempDir(), opts))
	if len(g.Checks) != 2 {
		t.Fatalf("want 2 checks, got %s", allDetail(g))
	}
	for _, c := range g.Checks {
		if c.Status != StatusUnknown || !strings.Contains(c.Detail, "another user") {
			t.Errorf("want UNKNOWN naming the other user, got %s: %s", c.Status, c.Detail)
		}
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatal("doctor ran a binary from another user's PATH")
	}
}
