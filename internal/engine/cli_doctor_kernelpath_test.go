//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFakeClaude(t *testing.T, dir, version string) string {
	t.Helper()
	p := filepath.Join(dir, "claude")
	writeFileMode(t, p, "#!/bin/sh\necho '"+version+" (Claude Code)'\n", 0o755)
	return p
}

// kernel service PATH lacks claude, caller's PATH has it: the shell lied.
func TestDoctorClaudeCode_KernelPathMissesWhatShellHas(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	shellBin := t.TempDir()
	writeFakeClaude(t, shellBin, "9.8.7")
	t.Setenv("PATH", shellBin)

	fp := newFakeProc(t)
	fp.add(500, 1000, "cogos", map[string]string{"PATH": "/usr/bin:/bin"}, "/system.slice/cogos-kernel.service", 6931)
	opts := DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"}

	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if len(g.Checks) != 1 || g.Checks[0].Status != StatusWarn {
		t.Fatalf("want one WARN, got %s", allDetail(g))
	}
	d := g.Checks[0].Detail
	for _, want := range []string{"kernel cannot find", "/proc/500/environ", claudeCodeVersionFallback, "NOT representative", shellBin} {
		if !strings.Contains(d, want) {
			t.Errorf("detail missing %q:\n%s", want, d)
		}
	}
}

// kernel PATH has claude though the shell does not: must be OK, with the PATH named.
func TestDoctorClaudeCode_KernelPathFindsWhatShellLacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	svcBin := t.TempDir()
	writeFakeClaude(t, svcBin, "9.8.7")

	fp := newFakeProc(t)
	fp.add(500, 1000, "cogos", map[string]string{"PATH": svcBin}, "/system.slice/cogos-kernel.service", 6931)
	opts := DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"}

	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if g.Checks[0].Status != StatusOK || !strings.Contains(g.Checks[0].Detail, "9.8.7") || !strings.Contains(g.Checks[0].Detail, "/proc/500/environ") {
		t.Fatalf("want OK naming version and PATH source, got %s", allDetail(g))
	}
}

func TestDoctorClaudeCode_KernelPathUndiscoverable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	shellBin := t.TempDir()
	writeFakeClaude(t, shellBin, "9.8.7")
	t.Setenv("PATH", shellBin)
	fp := newFakeProc(t) // no listener
	opts := DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"}

	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if g.Checks[0].Status != StatusUnknown || !strings.Contains(g.Checks[0].Detail, "not discoverable") {
		t.Fatalf("want UNKNOWN, got %s", allDetail(g))
	}

	t.Setenv("PATH", t.TempDir())
	g = &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), opts)
	if g.Checks[0].Status != StatusWarn || !strings.Contains(g.Checks[0].Detail, claudeCodeVersionFallback) {
		t.Fatalf("want WARN, got %s", allDetail(g))
	}
}

func TestDiscoverKernelPATH_SystemdUnitFallbackWhenEnvironUnreadable(t *testing.T) {
	home := t.TempDir()
	fp := newFakeProc(t)
	fp.add(500, 1000, "cogos", nil, "/system.slice/cogos-kernel.service", 6931)
	if err := os.Remove(filepath.Join(fp.root, "500", "environ")); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, filepath.Join(home, ".config", "systemd", "user", "cogos-kernel.service"),
		"[Service]\nEnvironment=\"HOME=/x\" \"PATH=/opt/a:/opt/b\"\n", 0o644)
	kp := discoverKernelPATH(t.TempDir(), DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"})
	if !kp.Found || kp.PATH != "/opt/a:/opt/b" || !strings.Contains(kp.Source, "cogos-kernel.service") {
		t.Fatalf("got %+v", kp)
	}
}

func TestDiscoverKernelPATH_DarwinPlist(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	writeFileMode(t, filepath.Join(home, "Library", "LaunchAgents", "com.cogos.kernel.plist"), `<?xml version="1.0"?>
<plist><dict><key>Label</key><string>com.cogos.kernel</string>
<key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/bin</string></dict></dict></plist>`, 0o644)
	h := &doctorHost{procRoot: t.TempDir(), goos: "darwin", home: home, uid: 501}
	kp := discoverKernelPATH(ws, DoctorOptions{host: h})
	if !kp.Found || kp.OtherUser || kp.PATH != "/opt/homebrew/bin:/usr/bin" {
		t.Fatalf("got %+v", kp)
	}

	// No EnvironmentVariables: launchd's default PATH, said out loud.
	writeFileMode(t, filepath.Join(home, "Library", "LaunchAgents", "com.cogos.kernel.plist"),
		`<plist><dict><key>Label</key><string>com.cogos.kernel</string></dict></plist>`, 0o644)
	kp = discoverKernelPATH(ws, DoctorOptions{host: h})
	if !kp.Found || kp.PATH != launchdDefaultPATH || !strings.Contains(kp.Source, "launchd default") {
		t.Fatalf("got %+v", kp)
	}
}

func TestCheckArgvContractsOnPath_KernelPathMissingIsWarn(t *testing.T) {
	shellBin := t.TempDir()
	writeFileMode(t, filepath.Join(shellBin, "fakecli"), "#!/bin/sh\necho '--flag'\n", 0o755)
	t.Setenv("PATH", shellBin)
	t.Setenv("HOME", t.TempDir())
	g := &DoctorGroup{Name: "t"}
	checkArgvContractsOnPath(g, []cliArgvContract{{provider: "p", bin: "fakecli", flags: []string{"--flag"}}},
		kernelPathInfo{PATH: "/usr/bin", Found: true, Source: "/proc/9/environ"})
	if g.Checks[0].Status != StatusWarn || !strings.Contains(g.Checks[0].Detail, "not on the kernel's PATH") {
		t.Fatalf("got %s", allDetail(g))
	}

	g = &DoctorGroup{Name: "t"}
	checkArgvContractsOnPath(g, []cliArgvContract{{provider: "p", bin: "fakecli", flags: []string{"--flag"}}},
		kernelPathInfo{PATH: shellBin, Found: true, Source: "/proc/9/environ"})
	if g.Checks[0].Status != StatusOK || !strings.Contains(g.Checks[0].Detail, "resolved on the kernel's PATH") {
		t.Fatalf("got %s", allDetail(g))
	}
}

func TestLookPathInOS_WindowsPathext(t *testing.T) {
	dir := t.TempDir()
	writeFileMode(t, filepath.Join(dir, "claude.exe"), "x", 0o644) // no exec bit: windows has none
	if got := lookPathInOS("claude", dir, "windows", ".COM;.EXE"); len(got) != 1 || !strings.HasSuffix(got[0], "claude.exe") {
		t.Fatalf("windows: %v", got)
	}
	if got := lookPathInOS("claude", dir, "linux", ""); len(got) != 0 {
		t.Fatalf("linux must not resolve claude.exe or non-exec files: %v", got)
	}
}

func TestProcStartTime_UsesStatFieldNotDirMtime(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(7, 1000, "x", nil, "", 0)
	want := time.Now().Add(-time.Hour).Truncate(time.Second)
	fp.setStart(t, 7, want)
	if got := procStartTime(fp.root, 7); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if !procStartTime(fp.root, 8).IsZero() {
		t.Fatal("missing pid must be zero")
	}
}

func TestDiscoverKernelPATH_UnitFileWhenNoPidVisible(t *testing.T) {
	home := t.TempDir()
	writeFileMode(t, filepath.Join(home, ".config", "systemd", "user", "cogos-kernel.service"),
		"[Service]\nEnvironment=\"PATH=/opt/unit/bin:/usr/bin\"\n", 0o644)
	fp := newFakeProc(t) // nothing listening: kernel runs as another user
	kp := discoverKernelPATH(t.TempDir(), DoctorOptions{host: fp.host(home), kernelEndpoint: "http://127.0.0.1:6931"})
	if !kp.Found || kp.OtherUser || kp.PATH != "/opt/unit/bin:/usr/bin" || !strings.Contains(kp.Source, "cogos-kernel.service") {
		t.Fatalf("got %+v", kp)
	}
}

func TestSystemdUnitPATH_Quoting(t *testing.T) {
	for _, tc := range []struct{ name, env, want string }{
		{"bare", `Environment=PATH=/a:/b FOO=1`, "/a:/b"},
		{"double quoted with a space", `Environment="PATH=/opt/my tools/bin:/b"`, "/opt/my tools/bin:/b"},
		{"single quoted with a space", `Environment='PATH=/opt/my tools/bin:/b'`, "/opt/my tools/bin:/b"},
		{"other variable first", `Environment="HOME=/x y" "PATH=/a:/b"`, "/a:/b"},
		{"last assignment wins", "Environment=PATH=/a\nEnvironment=PATH=/b", "/b"},
		{"not a PATH suffix", `Environment=GOPATH=/go`, ""},
	} {
		home := t.TempDir()
		writeFileMode(t, filepath.Join(home, ".config", "systemd", "user", "cogos-test-quoting.service"), "[Service]\n"+tc.env+"\n", 0o644)
		if got, _ := systemdUnitPATH(home, "cogos-test-quoting.service"); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	home := t.TempDir()
	writeFileMode(t, filepath.Join(home, ".config", "systemd", "user", "cogos-test-quoting.service"), "[Service]\nEnvironment=PATH=%h/.local/bin:/usr/bin\n", 0o644)
	if got, _ := systemdUnitPATH(home, "cogos-test-quoting.service"); got != home+"/.local/bin:/usr/bin" {
		t.Errorf("%%h: got %q", got)
	}
}

// An empty or relative element means the KERNEL's working directory; doctor
// must not look in (or run from) its own.
func TestLookPathInKernel_SkipsRelativeElements(t *testing.T) {
	cwd, good := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	writeFakeClaude(t, cwd, "6.6.6")
	writeFakeClaude(t, filepath.Join(cwd, "rel"), "6.6.6")
	want := writeFakeClaude(t, good, "9.8.7")
	got := lookPathInKernel("claude", ":.:rel:"+good+":")
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %v, want only %s", got, want)
	}
}

// A system unit runs as root or its User=, so with no visible listener its PATH
// is not known to be this user's.
func TestIsUserUnit(t *testing.T) {
	home := t.TempDir()
	if !isUserUnit(home, filepath.Join(home, ".config", "systemd", "user", "cogos-kernel.service")) {
		t.Error("a unit in the user's own directory must count as this user's")
	}
	for _, f := range []string{"/etc/systemd/system/cogos-kernel.service", "/usr/lib/systemd/system/cogos-kernel.service"} {
		if isUserUnit(home, f) {
			t.Errorf("%s must not count as this user's", f)
		}
	}
}

// A LaunchDaemon runs as root or its UserName: name its claude, never run it.
func TestDoctorClaudeCode_LaunchDaemonIsNotRun(t *testing.T) {
	home, daemons, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	old := launchDaemonsDir
	launchDaemonsDir = daemons
	t.Cleanup(func() { launchDaemonsDir = old })
	ran := filepath.Join(t.TempDir(), "ran")
	writeFileMode(t, filepath.Join(bin, "claude"), "#!/bin/sh\ntouch '"+ran+"'\necho 9.8.7\n", 0o755)
	writeFileMode(t, filepath.Join(daemons, "com.cogos.kernel.plist"),
		"<plist><dict><key>EnvironmentVariables</key><dict><key>PATH</key><string>"+bin+"</string></dict></dict></plist>", 0o644)
	g := &DoctorGroup{Name: "t"}
	doctorClaudeCode(g, t.TempDir(), DoctorOptions{host: &doctorHost{procRoot: t.TempDir(), goos: "darwin", home: home, uid: 501}})
	if len(g.Checks) != 1 || g.Checks[0].Status != StatusUnknown || !strings.Contains(g.Checks[0].Detail, "another user") {
		t.Fatalf("want UNKNOWN, got %s", allDetail(g))
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatal("doctor ran a binary from a LaunchDaemon's PATH")
	}
}
