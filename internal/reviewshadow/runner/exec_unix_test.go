//go:build unix

package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolsOffArgv is toolsOff as an argv tail.
var toolsOffArgv = []string{"-p", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"}

// privateDir is a fresh directory, 0700, under t.TempDir.
func privateDir(t *testing.T, name string, mode os.FileMode) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, mode); err != nil {
		t.Fatal(err)
	}
	return d
}

// writeExe writes an executable file name in dir and returns its path.
func writeExe(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func realOf(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func wantRefused(t *testing.T, what, argv0, want string) {
	t.Helper()
	x, err := planCLIExec(argv0)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: planCLIExec(%q) = %+v, %v; want an error containing %q", what, argv0, x, err, want)
	}
}

// The program a command given the login token runs, and its PATH, must be
// writable by no one but this user or root, links and interpreters
// included.
func TestCLIExecIsChecked(t *testing.T) {
	orig := os.Getenv("PATH")
	safe := privateDir(t, "safe", 0o700)
	claude := writeExe(t, safe, "claude", fakeClaudeScript, 0o700)

	// Happy path: absolute, bare through PATH, and through a link between
	// safe directories, each run by its resolved path.
	x, err := planCLIExec(claude)
	if err != nil || x.path != realOf(t, claude) {
		t.Fatalf("absolute: %+v %v", x, err)
	}
	t.Setenv("PATH", safe+string(os.PathListSeparator)+orig)
	if x, err := planCLIExec("claude"); err != nil || x.path != realOf(t, claude) {
		t.Fatalf("bare: %+v %v", x, err)
	}
	links := privateDir(t, "links", 0o755)
	if err := os.Symlink(claude, filepath.Join(links, "claude")); err != nil {
		t.Fatal(err)
	}
	if x, err := planCLIExec(filepath.Join(links, "claude")); err != nil || x.path != realOf(t, claude) {
		t.Fatalf("link between safe directories: %+v %v", x, err)
	}
	wantRefused(t, "relative path", "./claude", "relative path")

	// A group-writable directory, and a group-writable file.
	gw := privateDir(t, "group-writable", 0o770)
	writeExe(t, gw, "claude", fakeClaudeScript, 0o700)
	wantRefused(t, "group-writable directory", filepath.Join(gw, "claude"), "writable by its group or by others")
	writeExe(t, safe, "claude-gw", fakeClaudeScript, 0o770)
	wantRefused(t, "group-writable file", filepath.Join(safe, "claude-gw"), "writable by its group or by others")

	// A link from a safe directory into a world-writable one, and a link
	// in a world-writable one into a safe one.
	ww := privateDir(t, "world-writable", 0o777)
	writeExe(t, ww, "claude", fakeClaudeScript, 0o700)
	into := privateDir(t, "into", 0o700)
	if err := os.Symlink(filepath.Join(ww, "claude"), filepath.Join(into, "claude")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "link into a writable directory", filepath.Join(into, "claude"), "writable by its group or by others")
	from := privateDir(t, "from", 0o777)
	if err := os.Symlink(claude, filepath.Join(from, "claude")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "link in a writable directory", filepath.Join(from, "claude"), "the link")

	// A bare claude whose first match in PATH is in an unsafe entry is
	// refused, not skipped; an unsafe entry without one is dropped from
	// the child's PATH.
	t.Setenv("PATH", gw+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+orig)
	wantRefused(t, "bare claude through an unsafe PATH entry", "claude", "writable by its group or by others")
	empty := privateDir(t, "empty-ww", 0o777)
	t.Setenv("PATH", empty+string(os.PathListSeparator)+safe)
	x, err = planCLIExec("claude")
	if err != nil {
		t.Fatalf("with an unsafe PATH entry before a safe one: %v", err)
	}
	if strings.Contains(x.envPath, empty) || !strings.Contains(x.envPath, realOf(t, safe)) {
		t.Errorf("child PATH %q: want %s dropped and %s kept", x.envPath, empty, safe)
	}
	t.Setenv("PATH", empty)
	wantRefused(t, "no safe PATH entry", claude, "no PATH entry")

	// #! interpreters: absolute in an unsafe directory, and found by env
	// only in a dropped PATH entry, are refused; found in a safe one, it
	// passes.
	interp := writeExe(t, gw, "interp", "#!/bin/sh\nexec /bin/sh \"$@\"\n", 0o700)
	writeExe(t, safe, "claude-abs", "#!"+interp+"\n", 0o700)
	t.Setenv("PATH", safe+string(os.PathListSeparator)+orig)
	wantRefused(t, "interpreter in an unsafe directory", filepath.Join(safe, "claude-abs"), "interpreter")
	if _, err := os.Stat("/usr/bin/env"); err == nil {
		name := fmt.Sprintf("cog-test-interp-%d", time.Now().UnixNano())
		writeExe(t, safe, "claude-env", "#!/usr/bin/env -S "+name+" --flag\n", 0o700)
		writeExe(t, ww, name, "#!/bin/sh\n", 0o700)
		t.Setenv("PATH", ww+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+orig)
		wantRefused(t, "env interpreter only in an unsafe PATH entry", filepath.Join(safe, "claude-env"), "found only in the PATH entry")
		okDir := privateDir(t, "interp-ok", 0o700)
		writeExe(t, okDir, name, "#!/bin/sh\n", 0o700)
		t.Setenv("PATH", ww+string(os.PathListSeparator)+okDir+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+orig)
		if _, err := planCLIExec(filepath.Join(safe, "claude-env")); err != nil {
			t.Errorf("env interpreter in a safe PATH entry: %v", err)
		}
	}

	// Owned by another user: only root can make such files here.
	if os.Getuid() != 0 {
		t.Log("not root: skipping the other-owner cases")
		return
	}
	t.Setenv("PATH", safe+string(os.PathListSeparator)+orig)
	other := privateDir(t, "other", 0o755)
	writeExe(t, other, "claude", fakeClaudeScript, 0o755)
	if err := os.Chown(other, 65534, -1); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "directory owned by another user", filepath.Join(other, "claude"), "neither this user nor root")
	theirs := writeExe(t, safe, "claude-theirs", fakeClaudeScript, 0o755)
	if err := os.Chown(theirs, 65534, -1); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "file owned by another user", theirs, "neither this user nor root")
	sticky := privateDir(t, "sticky", 0o777|os.ModeSticky)
	link := filepath.Join(sticky, "claude")
	if err := os.Symlink(claude, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, 65534, -1); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "link owned by another user in a sticky directory", link, "neither this user nor root")
	t.Setenv("PATH", other+string(os.PathListSeparator)+safe)
	wantRefused(t, "bare claude in a PATH entry owned by another user", "claude", "neither this user nor root")
}

// A token review with a planted program never starts it, at config load or
// at review time; the same program in a safe directory runs, by its
// resolved path. Review also checks the argv.
func TestOAuthRefusesAPlantedProgram(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	marker := filepath.Join(t.TempDir(), "started")
	body := "#!/bin/sh\ntouch '" + marker + "'\n" + strings.TrimPrefix(fakeClaudeScript, "#!/bin/sh\n")
	gw := privateDir(t, "group-writable", 0o770)
	planted := writeExe(t, gw, "claude", body, 0o700)
	review := func(argv0 string, tail []string) error {
		os.Remove(marker)
		c := CLIReviewer{Command: append([]string{argv0}, tail...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Timeout: time.Minute}
		_, err := c.Review(context.Background(), blindIn)
		return err
	}
	cfg := func(argv0 string) error {
		_, err := ParseConfig([]byte(fmt.Sprintf(`{"reviewers": {"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": [%q, `+toolsOff+`], "claude_oauth_token_from_env": true}}}`, argv0)))
		return err
	}
	for what, err := range map[string]error{"config": cfg(planted), "review": review(planted, toolsOffArgv)} {
		if err == nil || !strings.Contains(err.Error(), "writable by its group or by others") {
			t.Errorf("planted, %s: %v", what, err)
		}
		noValue(t, "planted "+what, err, "FAKE-TOKEN-123")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted program started")
	}
	// Bare claude, first found in an unsafe PATH entry.
	t.Setenv("PATH", gw+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := review("claude", toolsOffArgv); err == nil || !strings.Contains(err.Error(), "writable by its group or by others") {
		t.Errorf("bare claude through an unsafe PATH entry: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted program started through PATH")
	}
	// The same program in a safe directory runs.
	safe := privateDir(t, "safe", 0o700)
	good := writeExe(t, safe, "claude", body, 0o700)
	if err := cfg(good); err != nil {
		t.Errorf("safe, config: %v", err)
	}
	if err := review(good, toolsOffArgv); err != nil {
		t.Errorf("safe, review: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the safe program did not run: %v", err)
	}
	// The child gets the checked PATH: an unsafe entry is dropped.
	ww := privateDir(t, "world-writable", 0o777)
	pathOut := writeExe(t, privateDir(t, "path-out", 0o700), "claude", "#!/bin/sh\ncat >/dev/null\nprintf '{\"verdict\":\"approve\",\"summary\":\"%s\",\"findings\":[],\"escalate\":false}' \"$PATH\"\n", 0o700)
	t.Setenv("PATH", ww+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := CLIReviewer{Command: append([]string{pathOut}, toolsOffArgv...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Timeout: time.Minute}
	v, err := c.Review(context.Background(), blindIn)
	if err != nil || strings.Contains(v.Summary, ww) || !strings.Contains(v.Summary, realOf(t, safe)) {
		t.Errorf("child PATH %q (%v): want %s dropped and %s kept", v.Summary, err, ww, safe)
	}
	// Review checks the argv too, not only config load.
	if err := review(good, []string{"-p", "--tools", "", "--strict-mcp-config", "--setting-sources", ""}); err == nil || !strings.Contains(err.Error(), "visibly disable") {
		t.Errorf("review without --restricted: %v", err)
	}
}
