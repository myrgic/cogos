//go:build unix

package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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

// markerScript is fakeClaudeScript that first creates marker, with a
// shell redirection rather than touch (see drainStdin), so that the file
// shows the program ran whatever the child's PATH holds.
func markerScript(marker string) string {
	return "#!/bin/sh\n: >'" + marker + "'\n" + strings.TrimPrefix(fakeClaudeScript, "#!/bin/sh\n")
}

// childPATHReport says what planCLIExec would give a child as its PATH
// under the current PATH, and why each other entry was dropped, for a
// test failure.
func childPATHReport() string {
	safe, dropped := safePATH(os.Getenv("PATH"))
	var b strings.Builder
	fmt.Fprintf(&b, "child PATH %q", strings.Join(safe, string(os.PathListSeparator)))
	for _, d := range dropped {
		fmt.Fprintf(&b, "; dropped %s: %v", d.entry, d.why)
	}
	return b.String()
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
	// (Not in safe: a group-writable file drops its directory from PATH.)
	gwFile := privateDir(t, "group-writable-file", 0o700)
	writeExe(t, gwFile, "claude-gw", fakeClaudeScript, 0o770)
	wantRefused(t, "group-writable file", filepath.Join(gwFile, "claude-gw"), "writable by its group or by others")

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
		writeExe(t, safe, "claude-env", "#!/usr/bin/env -S "+name+"\n", 0o700)
		// An argument after the program could make it load a file no
		// check looks at, so it is refused.
		writeExe(t, safe, "claude-env-args", "#!/usr/bin/env -S "+name+" --require ./x.js\n", 0o700)
		wantRefused(t, "env -S with arguments after the program", filepath.Join(safe, "claude-env-args"), "after the program")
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
	theirs := writeExe(t, privateDir(t, "theirs", 0o755), "claude-theirs", fakeClaudeScript, 0o755)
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
	body := markerScript(marker)
	gw := privateDir(t, "group-writable", 0o770)
	planted := writeExe(t, gw, "claude", body, 0o700)
	review := func(argv0 string, tail []string) error {
		os.Remove(marker)
		c := CLIReviewer{Command: append([]string{argv0}, tail...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Workdir: privateWorkdir(t), Timeout: time.Minute}
		_, err := c.Review(context.Background(), blindIn)
		return err
	}
	cfg := func(argv0 string) error {
		_, err := ParseConfig([]byte(fmt.Sprintf(`{"reviewers": {"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": [%q, `+toolsOff+`], "claude_oauth_token_from_env": true`+withWorkdir(t)+`}}}`, argv0)))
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
		t.Errorf("the safe program did not run: %v (%s)", err, childPATHReport())
	}
	// The child gets the checked PATH: an unsafe entry is dropped.
	ww := privateDir(t, "world-writable", 0o777)
	pathOut := writeExe(t, privateDir(t, "path-out", 0o700), "claude", "#!/bin/sh\n"+drainStdin+"printf '{\"verdict\":\"approve\",\"summary\":\"%s\",\"findings\":[],\"escalate\":false}' \"$PATH\"\n", 0o700)
	t.Setenv("PATH", ww+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := CLIReviewer{Command: append([]string{pathOut}, toolsOffArgv...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Workdir: privateWorkdir(t), Timeout: time.Minute}
	v, err := c.Review(context.Background(), blindIn)
	if err != nil || strings.Contains(v.Summary, ww) || !strings.Contains(v.Summary, realOf(t, safe)) {
		t.Errorf("child PATH %q (%v): want %s dropped and %s kept", v.Summary, err, ww, safe)
	}
	// Review checks the argv too, not only config load.
	if err := review(good, []string{"-p", "--tools", "", "--strict-mcp-config", "--setting-sources", ""}); err == nil || !strings.Contains(err.Error(), "visibly disable") {
		t.Errorf("review without --restricted: %v", err)
	}
}

// While the login token is in the runner's environment, every CLI
// reviewer, given the token or not, must pass a token reviewer's checks
// (argv allowlist, program and PATH), at config load and at review time,
// since any program it runs could read the token from the runner's
// process. Without the token anywhere, a plain reviewer is the operator's
// choice.
func TestTokenInTheEnvironmentChecksEveryCLIReviewer(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	home := privateDir(t, "home", 0o700)
	// The review folders' default base must not hold the home.
	t.Setenv("TMPDIR", privateDir(t, "tmp", 0o700))
	mixed := `{"reviewers": {
		"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["claude", ` + toolsOff + `], "claude_oauth_token_from_env": true` + withWorkdir(t) + `},
		"blind_b": {"kind": "cli", "class": "sonnet", "model": "m-b", "command": [%s], "home": %q` + withWorkdir(t) + `},
		"blind_c": {"kind": "http", "class": "local", "model": "m-c", "endpoint": "http://127.0.0.1:1/v1/chat/completions"}}}`
	plain := `"claude", "-p"`
	_, err := ParseConfig([]byte(fmt.Sprintf(mixed, plain, home)))
	if err == nil || !strings.Contains(err.Error(), `reviewer "blind_b"`) || !strings.Contains(err.Error(), "runner's environment") ||
		!strings.Contains(err.Error(), "visibly disable") || strings.Contains(err.Error(), `reviewer "blind_a"`) {
		t.Errorf("a plain cli reviewer beside the token: %v", err)
	}
	noValue(t, "mixed", err, "FAKE-TOKEN-123")
	if _, err := ParseConfig([]byte(fmt.Sprintf(mixed, `"claude", `+toolsOff, home))); err != nil {
		t.Errorf("a checked cli reviewer beside the token: %v", err)
	}
	// A planted program is refused for the plain reviewer too.
	gw := privateDir(t, "group-writable", 0o770)
	planted := writeExe(t, gw, "claude", fakeClaudeScript, 0o700)
	if _, err := ParseConfig([]byte(fmt.Sprintf(mixed, strconv.Quote(planted)+`, `+toolsOff, home))); err == nil ||
		!strings.Contains(err.Error(), `reviewer "blind_b"`) || !strings.Contains(err.Error(), "writable by its group or by others") {
		t.Errorf("a planted program for the plain reviewer: %v", err)
	}
	// The token set (to anything) without any reviewer taking it still
	// makes every cli reviewer checked.
	const plainOnly = `{"reviewers": {"blind_b": {"kind": "cli", "class": "sonnet", "model": "m-b", "command": [%s], "home": %q}}}`
	if _, err := ParseConfig([]byte(fmt.Sprintf(plainOnly, plain, home))); err == nil || !strings.Contains(err.Error(), `reviewer "blind_b"`) {
		t.Errorf("a plain cli reviewer, token set but not configured: %v", err)
	}
	withoutToken(t, func() {
		if _, err := ParseConfig([]byte(fmt.Sprintf(plainOnly, plain, home))); err != nil {
			t.Errorf("a plain cli reviewer without the token: %v", err)
		}
		// blind_a itself needs the token, so leave it out.
		const noToken = `{"reviewers": {
			"blind_b": {"kind": "cli", "class": "sonnet", "model": "m-b", "command": [%s], "home": %q},
			"blind_c": {"kind": "http", "class": "local", "model": "m-c", "endpoint": "http://127.0.0.1:1/v1/chat/completions"}}}`
		if _, err := ParseConfig([]byte(fmt.Sprintf(noToken, plain, home))); err != nil {
			t.Errorf("a mixed config without the token: %v", err)
		}
	})

	// Review time: the argv is checked, and a planted program never
	// starts.
	marker := filepath.Join(t.TempDir(), "started")
	body := markerScript(marker)
	planted = writeExe(t, privateDir(t, "group-writable-2", 0o770), "claude", body, 0o700)
	safe := privateDir(t, "safe", 0o700)
	good := writeExe(t, safe, "claude", body, 0o700)
	review := func(c CLIReviewer) error {
		os.Remove(marker)
		_, err := c.Review(context.Background(), blindIn)
		return err
	}
	plainCLI := func(argv ...string) CLIReviewer {
		return CLIReviewer{Command: argv, ModelID: revModel, ClassTok: "sonnet", Workdir: privateWorkdir(t), Timeout: time.Minute}
	}
	if err := review(plainCLI(good, "-p")); err == nil || !strings.Contains(err.Error(), "visibly disable") {
		t.Errorf("review, plain argv: %v", err)
	}
	if err := review(plainCLI(append([]string{planted}, toolsOffArgv...)...)); err == nil || !strings.Contains(err.Error(), "writable by its group or by others") {
		t.Errorf("review, planted program: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a refused plain reviewer started its command")
	}
	if err := review(plainCLI(append([]string{good}, toolsOffArgv...)...)); err != nil {
		t.Errorf("review, checked plain reviewer: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the checked plain reviewer did not run: %v (%s)", err, childPATHReport())
	}
	// It gets the checked PATH, and not the token.
	ww := privateDir(t, "world-writable", 0o777)
	pathOut := writeExe(t, privateDir(t, "path-out", 0o700), "claude", "#!/bin/sh\n"+drainStdin+"printf '{\"verdict\":\"approve\",\"summary\":\"%s|%s\",\"findings\":[],\"escalate\":false}' \"$PATH\" \"${"+ClaudeOAuthEnv+"-unset}\"\n", 0o700)
	t.Setenv("PATH", ww+string(os.PathListSeparator)+safe+string(os.PathListSeparator)+os.Getenv("PATH"))
	v, err := plainCLI(append([]string{pathOut}, toolsOffArgv...)...).Review(context.Background(), blindIn)
	if err != nil || strings.Contains(v.Summary, ww) || !strings.Contains(v.Summary, realOf(t, safe)) || !strings.HasSuffix(v.Summary, "|unset") {
		t.Errorf("plain reviewer's child PATH and token %q (%v): want %s dropped, %s kept, token unset", v.Summary, err, ww, safe)
	}
	// Without the token anywhere, the plain argv runs as configured.
	withoutToken(t, func() {
		if err := review(plainCLI(good, "-p")); err != nil {
			t.Errorf("review, plain argv without the token: %v", err)
		}
	})
}

// Each directory kept in the child's PATH must hold only entries no other
// user can change or point elsewhere: one that does not is dropped whole.
func TestSafePATHChecksEveryEntry(t *testing.T) {
	kept := func(dir string) bool {
		safe, _ := safePATH(dir)
		return len(safe) == 1 && safe[0] == realOf(t, dir)
	}
	why := func(dir string) string {
		_, dropped := safePATH(dir)
		if len(dropped) != 1 {
			return ""
		}
		return dropped[0].why.Error()
	}

	// Happy path: regular files, a non-executable file, a subdirectory, a
	// link between safe directories, and a link to a missing name in a
	// safe directory.
	clean := privateDir(t, "clean", 0o755)
	writeExe(t, clean, "git", "#!/bin/sh\n", 0o755)
	writeExe(t, clean, "README", "text", 0o644)
	if err := os.Mkdir(filepath.Join(clean, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := privateDir(t, "other-safe", 0o755)
	target := writeExe(t, other, "tool", "#!/bin/sh\n", 0o755)
	if err := os.Symlink(target, filepath.Join(clean, "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "absent"), filepath.Join(clean, "dangling")); err != nil {
		t.Fatal(err)
	}
	if !kept(clean) {
		t.Fatalf("a clean directory was dropped: %s", why(clean))
	}

	// A group-writable file, even one not executable, drops its directory.
	gwf := privateDir(t, "gw-file", 0o755)
	writeExe(t, gwf, "git", "#!/bin/sh\n", 0o775)
	if w := why(gwf); !strings.Contains(w, "writable by its group or by others") || !strings.Contains(w, "git") {
		t.Errorf("a group-writable git: %q", w)
	}
	gwn := privateDir(t, "gw-nonexec", 0o755)
	writeExe(t, gwn, "notes", "text", 0o666)
	if kept(gwn) {
		t.Error("a world-writable file kept its directory")
	}

	// A link into a writable place, to a file or to a missing name there.
	ww := privateDir(t, "world-writable", 0o777|os.ModeSticky)
	wwFile := writeExe(t, ww, "git", "#!/bin/sh\n", 0o755)
	linkDir := privateDir(t, "link-out", 0o755)
	if err := os.Symlink(wwFile, filepath.Join(linkDir, "git")); err != nil {
		t.Fatal(err)
	}
	if w := why(linkDir); !strings.Contains(w, "writable by its group or by others") {
		t.Errorf("a link to a file in a writable directory: %q", w)
	}
	missDir := privateDir(t, "link-missing", 0o755)
	if err := os.Symlink(filepath.Join(ww, "not-yet"), filepath.Join(missDir, "git")); err != nil {
		t.Fatal(err)
	}
	if w := why(missDir); !strings.Contains(w, "missing name") {
		t.Errorf("a link to a name anyone could create: %q", w)
	}

	// A bare claude found in a directory dropped for an entry is refused,
	// and so is an env interpreter found only there.
	withClaude := privateDir(t, "with-claude", 0o755)
	writeExe(t, withClaude, "claude", fakeClaudeScript, 0o755)
	writeExe(t, withClaude, "git", "#!/bin/sh\n", 0o775)
	orig := os.Getenv("PATH")
	t.Setenv("PATH", withClaude+string(os.PathListSeparator)+clean+string(os.PathListSeparator)+orig)
	wantRefused(t, "bare claude beside a group-writable git", "claude", "which the child does not get")
	if x, err := planCLIExec(filepath.Join(withClaude, "claude")); err != nil || strings.Contains(x.envPath, withClaude) {
		t.Errorf("absolute claude beside a group-writable git: %+v %v; want it run, its directory dropped", x, err)
	}
	if _, err := os.Stat("/usr/bin/env"); err == nil {
		name := fmt.Sprintf("cog-test-interp-%d", time.Now().UnixNano())
		writeExe(t, withClaude, name, "#!/bin/sh\n", 0o755)
		script := writeExe(t, clean, "claude-env", "#!/usr/bin/env "+name+"\n", 0o755)
		wantRefused(t, "env interpreter only beside a group-writable git", script, "the interpreter would not resolve")
	}

	// Owned by another user: only root can make such files here.
	if os.Getuid() != 0 {
		t.Log("not root: skipping the other-owner cases")
		return
	}
	// A root-owned 0755 directory holding someone else's git.
	theirs := privateDir(t, "theirs", 0o755)
	git := writeExe(t, theirs, "git", "#!/bin/sh\n", 0o755)
	if err := os.Chown(git, 65534, -1); err != nil {
		t.Fatal(err)
	}
	if w := why(theirs); !strings.Contains(w, "neither this user nor root") || !strings.Contains(w, "git") {
		t.Errorf("a git owned by another user: %q", w)
	}
	// A link owned by another user.
	theirLink := privateDir(t, "their-link", 0o755)
	l := filepath.Join(theirLink, "git")
	if err := os.Symlink(target, l); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(l, 65534, -1); err != nil {
		t.Fatal(err)
	}
	if w := why(theirLink); !strings.Contains(w, "neither this user nor root") {
		t.Errorf("a link owned by another user: %q", w)
	}
}

// An env #! line may give only the program, or -S and the program; any
// other option (several take a value), an assignment or an argument after
// the program is refused.
func TestEnvShebangOptions(t *testing.T) {
	for _, ok := range [][]string{{"node"}, {"-S", "node"}} {
		if name, err := envProgram(ok); err != nil || name != "node" {
			t.Errorf("%q: %q %v", ok, name, err)
		}
	}
	for _, bad := range [][]string{{}, {"-S"}, {"-u", "NAME", "node"}, {"--unset", "NAME", "node"}, {"--unset=NAME", "node"},
		{"-C", "/tmp", "node"}, {"--chdir", "/tmp", "node"}, {"-S", "-u", "X", "node"}, {"--split-string", "node"},
		{"--split-string=node"}, {"-P", "/tmp", "node"}, {"-i", "node"}, {"-", "node"}, {"A=B", "node"}, {"-S", "A=B", "node"},
		{"-S", "${X}"}, {"-S", `node\ x`}, {"-S", `"node"`}, {"-Snode"}, {"-S", "node", "--flag"}, {"node", "--x"},
		{"-S", "node", "--require", "./x.js"}} {
		if name, err := envProgram(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, name)
		}
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("no /usr/bin/env")
	}
	safe := privateDir(t, "safe", 0o700)
	writeExe(t, safe, "sh-like", "#!/bin/sh\n", 0o700)
	t.Setenv("PATH", safe+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, line := range []string{"-u FOO sh-like", "-C /tmp sh-like", "--unset=FOO sh-like", "-S -u FOO sh-like"} {
		p := writeExe(t, safe, "claude", "#!/usr/bin/env "+line+"\n", 0o700)
		wantRefused(t, "env "+line, p, "refused")
	}
	p := writeExe(t, safe, "claude", "#!/usr/bin/env -S sh-like\n", 0o700)
	if _, err := planCLIExec(p); err != nil {
		t.Errorf("env -S sh-like: %v", err)
	}
	p = writeExe(t, safe, "claude", "#!/usr/bin/env -S sh-like --flag\n", 0o700)
	wantRefused(t, "env -S sh-like --flag", p, "after the program")
}

// With the token in the runner's environment, a workdir below a shared
// directory is refused outright (checkPrivateAncestors), and with no
// workdir there is no review at all; where a shared sticky directory is let
// through anyway (stickyAncestorsAllowed, as the suite does for the system
// temp directory), a .git above the review folder still stops the review
// before the command starts: the CLI would run git there.
func TestGitAboveTheReviewFolderIsRefused(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	shared := privateDir(t, "shared", 0o777|os.ModeSticky)
	marker := filepath.Join(t.TempDir(), "started")
	review := func(pass bool, workdir string) error {
		os.Remove(marker)
		c := cli(t, "touch", marker)
		c.PassClaudeOAuth, c.Workdir = pass, workdir
		_, err := c.Review(context.Background(), blindIn)
		if _, statErr := os.Stat(marker); err != nil && statErr == nil {
			t.Errorf("refused (%v) but the command started", err)
		}
		return err
	}
	t.Setenv("TMPDIR", shared)
	for _, pass := range []bool{true, false} {
		if err := review(pass, ""); err == nil || !strings.Contains(err.Error(), "no workdir is configured") {
			t.Errorf("no workdir, token passed %v: %v", pass, err)
		}
	}
	wd := filepath.Join(shared, "wd")
	if err := os.Mkdir(wd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := review(true, wd); err == nil || !strings.Contains(err.Error(), "sticky or not") {
		t.Errorf("a workdir below a shared directory: %v", err)
	}
	allowed := stickyAncestorsAllowed
	t.Cleanup(func() { stickyAncestorsAllowed = allowed })
	stickyAncestorsAllowed = append(append([]string{}, allowed...), realOf(t, shared))
	if err := review(true, wd); err != nil {
		t.Fatalf("no .git, the shared directory let through: %v", err)
	}
	gitDir := filepath.Join(shared, ".git")
	for what, plant := range map[string]func() error{
		"directory": func() error { return os.Mkdir(gitDir, 0o700) },
		"file":      func() error { return os.WriteFile(gitDir, []byte("gitdir: /elsewhere\n"), 0o600) },
	} {
		if err := plant(); err != nil {
			t.Fatal(err)
		}
		for _, pass := range []bool{true, false} {
			if err := review(pass, wd); err == nil || !strings.Contains(err.Error(), "would run git") {
				t.Errorf(".git %s, token passed %v: %v", what, pass, err)
			}
		}
		// Without the token anywhere it is not checked.
		withoutToken(t, func() {
			if err := review(false, ""); err != nil {
				t.Errorf(".git %s without the token: %v", what, err)
			}
		})
		os.RemoveAll(gitDir)
	}
}

// A review base, a reviewer home (while a credential is in the runner's
// environment) or a system temp directory reached through a link, anyone's,
// is refused at config load and at review time: a link in the path could
// be pointed elsewhere between the check and the review folder being made
// or the command started in it.
func TestTokenBaseRefusesLinks(t *testing.T) {
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	base := privateDir(t, "base", 0o700)
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(real, "wd")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	ownLink := filepath.Join(base, "link")
	if err := os.Symlink(real, ownLink); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	good := writeExe(t, privateDir(t, "safe", 0o700), "claude", markerScript(marker), 0o700)
	refused := func(what, workdir, want string) {
		t.Helper()
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, fmt.Sprintf(`, "claude_oauth_token_from_env": true, "workdir": %q`, workdir))))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s, config: %v", what, err)
		}
		os.Remove(marker)
		c := CLIReviewer{Command: append([]string{good}, toolsOffArgv...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Workdir: workdir, Timeout: time.Minute}
		if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s, review: %v", what, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: the command started", what)
		}
	}
	refused("the workdir is the operator's own link", ownLink, "links are refused anywhere in its path")
	refused("the workdir is below the operator's own link", filepath.Join(ownLink, "wd"), "links are refused anywhere in its path")
	// The same directory by its own path is accepted.
	if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, fmt.Sprintf(`, "claude_oauth_token_from_env": true, "workdir": %q`, sub)))); err != nil {
		t.Errorf("the workdir by its own path: %v", err)
	}

	// No workdir is refused whatever the system temp directory is.
	t.Setenv("TMPDIR", sub)
	refused("no workdir", "", "no workdir is configured")

	// A reviewer not given the token, with a home through a link.
	home := filepath.Join(base, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(base, "home-link")
	if err := os.Symlink(home, homeLink); err != nil {
		t.Fatal(err)
	}
	plainHome := `{"reviewers": {"blind_b": {"kind": "cli", "class": "sonnet", "model": "m-b", "command": ["claude", ` + toolsOff + `], "home": %q` + withWorkdir(t) + `}}}`
	for _, h := range []string{homeLink + "/", filepath.Join(homeLink, ".")} {
		if _, err := ParseConfig([]byte(fmt.Sprintf(plainHome, h))); err == nil || !strings.Contains(err.Error(), "links are refused anywhere in its path") {
			t.Errorf("a home through a link (%s), token in the environment: %v", h, err)
		}
	}
	if _, err := ParseConfig([]byte(fmt.Sprintf(plainHome, home))); err != nil {
		t.Errorf("a home by its own path, token in the environment: %v", err)
	}

	// Another user's link in a sticky directory: only root can make one.
	if os.Getuid() != 0 {
		t.Log("not root: skipping the other user's link")
		return
	}
	sticky := privateDir(t, "sticky", 0o777|os.ModeSticky)
	theirs := filepath.Join(sticky, "theirs")
	if err := os.Symlink(real, theirs); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(theirs, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	refused("the workdir is below another user's link", filepath.Join(theirs, "wd"), "links are refused anywhere in its path")
}

// recheck, just before each run, refuses a review folder whose path now
// passes through a different directory or a link, though the folder
// itself is the one made: the command's working directory and HOME are
// used by path.
func TestRecheckCatchesAReplacedAncestor(t *testing.T) {
	base := privateDir(t, "base", 0o700)
	a := filepath.Join(base, "a")
	wd := filepath.Join(a, "wd")
	if err := os.MkdirAll(wd, 0o700); err != nil {
		t.Fatal(err)
	}
	c := CLIReviewer{Command: []string{"claude"}, Workdir: wd}
	d, err := c.newReviewDirs(wd, "")
	if err != nil {
		t.Fatal(err)
	}
	d.private = true
	if err := d.recheck(); err != nil {
		t.Fatalf("a fresh review folder: %v", err)
	}
	// Move the folder, with its parent, under a new directory of the same
	// name: the folder is the same file, an ancestor is not.
	moved := filepath.Join(base, "a-old")
	if err := os.Rename(a, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(moved, "wd"), wd); err != nil {
		t.Fatal(err)
	}
	if err := d.recheck(); err == nil || !strings.Contains(err.Error(), "was replaced") {
		t.Errorf("an ancestor replaced: %v", err)
	}
	// Put the old directory back behind a link of the same name.
	if err := os.Rename(wd, filepath.Join(moved, "wd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, a); err != nil {
		t.Fatal(err)
	}
	if err := d.recheck(); err == nil || !strings.Contains(err.Error(), "links are refused") {
		t.Errorf("an ancestor turned into a link: %v", err)
	}
}

// A link in a PATH directory drops it when its target's directory, or a
// directory target itself, is not this user's or root's to change, whatever
// the target's type; a link to a safe directory (as /usr/bin/X11 -> .) does
// not.
func TestSafePATHChecksEveryLinkTarget(t *testing.T) {
	kept := func(dir string) bool {
		safe, _ := safePATH(dir)
		return len(safe) == 1 && safe[0] == realOf(t, dir)
	}
	dirLink := privateDir(t, "dir-link", 0o755)
	if err := os.Symlink(".", filepath.Join(dirLink, "X11")); err != nil {
		t.Fatal(err)
	}
	if !kept(dirLink) {
		t.Errorf("a link to its own directory dropped it: %s", childPATHReport())
	}
	// A link to a directory in a directory others can write.
	ww := privateDir(t, "ww", 0o777)
	if err := os.Mkdir(filepath.Join(ww, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	toWW := privateDir(t, "to-ww", 0o755)
	if err := os.Symlink(filepath.Join(ww, "sub"), filepath.Join(toWW, "git")); err != nil {
		t.Fatal(err)
	}
	if kept(toWW) {
		t.Error("a link to a directory inside a world-writable directory was kept")
	}
	// A link to a directory others can write.
	toOpen := privateDir(t, "to-open", 0o755)
	if err := os.Symlink(ww, filepath.Join(toOpen, "git")); err != nil {
		t.Fatal(err)
	}
	if kept(toOpen) {
		t.Error("a link to a world-writable directory was kept")
	}
	if os.Getuid() != 0 {
		t.Log("not root: skipping the other user's directory")
		return
	}
	// A root-owned link to a directory inside another user's directory.
	theirs := privateDir(t, "theirs", 0o755)
	if err := os.Mkdir(filepath.Join(theirs, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(theirs, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	toTheirs := privateDir(t, "to-theirs", 0o755)
	if err := os.Symlink(filepath.Join(theirs, "sub"), filepath.Join(toTheirs, "git")); err != nil {
		t.Fatal(err)
	}
	if kept(toTheirs) {
		t.Error("a link to a directory inside another user's directory was kept")
	}
}

// While a configured grant is in the runner's environment, as with the
// login token, every CLI reviewer gets the token reviewer's checks, at
// config load and at review time.
func TestGrantInTheEnvironmentChecksEveryCLIReviewer(t *testing.T) {
	t.Setenv(grantVar, "FAKE-GRANT-456")
	t.Setenv("TMPDIR", privateDir(t, "tmp", 0o700))
	withGrant := `{"reviewers": {
		"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": [%s]` + withWorkdir(t) + `},
		"blind_b": {"kind": "http", "class": "local", "model": "local", "endpoint": "http://127.0.0.1:6931/v1/chat/completions", "grant_env": "` + grantVar + `", "unsafe_grant_before_kernel_fix": true}}}`
	_, err := ParseConfig([]byte(fmt.Sprintf(withGrant, `"claude", "-p"`)))
	if err == nil || !strings.Contains(err.Error(), grantVar+" is in the runner's environment") || !strings.Contains(err.Error(), "visibly disable") {
		t.Errorf("a plain cli reviewer beside a grant: %v", err)
	}
	noValue(t, "grant", err, "FAKE-GRANT-456")
	if _, err := ParseConfig([]byte(fmt.Sprintf(withGrant, `"claude", `+toolsOff))); err != nil {
		t.Errorf("a checked cli reviewer beside a grant: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	good := writeExe(t, privateDir(t, "safe", 0o700), "claude", markerScript(marker), 0o700)
	c := CLIReviewer{Command: []string{good, "-p"}, ModelID: revModel, ClassTok: "sonnet", GuardEnv: []string{grantVar}, Workdir: privateWorkdir(t), Timeout: time.Minute}
	if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "visibly disable") {
		t.Errorf("review, plain argv beside a grant: %v", err)
	}
	// Built in code without the grant's name (no GuardEnv), it is held to
	// the same checks: every grant name contains GRANT (grantNamesInEnv).
	bare := c
	bare.GuardEnv = nil
	if _, err := bare.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "visibly disable") || !strings.Contains(err.Error(), grantVar) {
		t.Errorf("review, plain argv beside a grant, no GuardEnv: %v", err)
	}
	t.Setenv("UNRELATED_grant_like", "1")
	if got := heldCredentials(nil); !slices.Contains(got, grantVar) || !slices.Contains(got, "UNRELATED_grant_like") {
		t.Errorf("heldCredentials(nil) = %v, want %s and UNRELATED_grant_like", got, grantVar)
	}
	os.Unsetenv("UNRELATED_grant_like")
	if _, err := os.Stat(marker); err == nil {
		t.Error("a refused plain reviewer started its command")
	}
	c.Command = append([]string{good}, toolsOffArgv...)
	c.EnvAllow = []string{"NODE_OPTIONS"}
	if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "could change what the command runs") {
		t.Errorf("review, a steering env_allow beside a grant: %v", err)
	}
	c.EnvAllow = nil
	if _, err := c.Review(context.Background(), blindIn); err != nil {
		t.Errorf("review, checked reviewer beside a grant: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the checked reviewer did not run: %v (%s)", err, childPATHReport())
	}
}

// Every name that changes what a program runs, loads or trusts, or where
// its requests go, is refused while a credential is in the runner's
// environment; others pass.
func TestStrictEnvAllow(t *testing.T) {
	for _, n := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "DYLD_INSERT_LIBRARIES", "GIT_EXEC_PATH", "GIT_CONFIG_COUNT",
		"GIT_CONFIG_KEY_0", "GIT_DIR", "BASH_ENV", "ENV", "NODE_OPTIONS", "NODE_PATH", "PYTHONPATH", "PYTHONSTARTUP", "PERL5LIB", "PERL5OPT",
		"RUBYOPT", "ANTHROPIC_BASE_URL", "anthropic_base_url", "CLAUDE_CODE_USE_VERTEX", "HTTP_PROXY", "https_proxy", "All_Proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "PATH", "HOME", "XDG_CONFIG_HOME", "TMPDIR",
		"GCONV_PATH", "LOCPATH", "TERMINFO", "TERMINFO_DIRS", "SHELL", "ZDOTDIR", "EDITOR", "VISUAL", "PAGER", "GIT_PAGER",
		"OPENSSL_CONF", "OPENSSL_MODULES", "openssl_engines", "NODE_TLS_REJECT_UNAUTHORIZED", "BUN_INSTALL", "BUN_CONFIG_REGISTRY",
		"npm_config_registry", "NPM_CONFIG_USERCONFIG", "HOSTALIASES", "RES_OPTIONS", "LOCALDOMAIN", "shell", "Pager"} {
		if err := checkStrictEnvAllow([]string{n}); err == nil {
			t.Errorf("%s: accepted", n)
		}
	}
	if err := checkStrictEnvAllow([]string{"LANG", "EXTRA_OK", "LDAP_HOST", "ENVIRONMENT", "GITLAB_HOST", "SHELLCHECK_OPTS_X", "BUNDLE_X", "NPM_TOKEN_X"}); err != nil {
		t.Errorf("plain names: %v", err)
	}
}

// The login token is found in any entry of the environment the runner was
// started with, not only the first Go keeps, and a token set twice with
// different values is refused.
func TestTokenFoundInEveryEntry(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc/self/environ here")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(env ...string) string {
		t.Helper()
		// os.StartProcess, not os/exec, which would keep only the last of
		// a duplicated name.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		devnull, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer devnull.Close()
		p, err := os.StartProcess(exe, []string{exe, helperArg, "token-env"}, &os.ProcAttr{Env: env, Files: []*os.File{devnull, w, os.Stderr}})
		w.Close()
		if err != nil {
			r.Close()
			t.Fatal(err)
		}
		out, _ := io.ReadAll(r)
		r.Close()
		p.Wait()
		return string(out)
	}
	if got := run("PATH=/usr/bin:/bin"); got != "held=false once=true" {
		t.Errorf("no token: %q", got)
	}
	if got := run(ClaudeOAuthEnv+"=", ClaudeOAuthEnv+"=FAKE-HIDDEN-789"); got != "held=true once=false" {
		t.Errorf("a token behind an empty first entry: %q", got)
	}
	if got := run(ClaudeOAuthEnv+"=FAKE-TOKEN-123", ClaudeOAuthEnv+"=FAKE-TOKEN-123"); got != "held=true once=true" {
		t.Errorf("the same token twice: %q", got)
	}
}

// A review given the login token is refused when another user could put a
// file at a path the Claude Code CLI reads whatever HOME is, or create one
// there later.
func TestCLIFixedFilesAreChecked(t *testing.T) {
	orig := cliFixedHome
	t.Cleanup(func() { cliFixedHome = orig })
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	parent := privateDir(t, "parent", 0o755)
	cliFixedHome = filepath.Join(parent, "claude")
	if err := checkCLIFixedFiles(); err != nil {
		t.Errorf("no such home, its parent safe: %v", err)
	}
	remote := filepath.Join(cliFixedHome, ".claude", "remote")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(remote, ".api_key")
	if err := os.WriteFile(key, []byte("fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkCLIFixedFiles(); err != nil {
		t.Errorf("this user's own files: %v", err)
	}
	if err := os.Chmod(key, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := checkCLIFixedFiles(); err == nil {
		t.Error("a world-writable key was accepted")
	}
	os.Chmod(key, 0o600)
	if err := os.Chmod(cliFixedHome, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if err := checkCLIFixedFiles(); err != nil {
		t.Errorf("a sticky home holding this user's .claude: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(cliFixedHome, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := checkCLIFixedFiles(); err == nil || !strings.Contains(err.Error(), "writable by its group or by others") {
		t.Errorf("a sticky home others could add .claude to: %v", err)
	}
	// Config load and review refuse it, before the command starts.
	_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "claude_oauth_token_from_env": true`+withWorkdir(t))))
	if err == nil || !strings.Contains(err.Error(), "reads whatever HOME is") {
		t.Errorf("config: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	good := writeExe(t, privateDir(t, "safe", 0o700), "claude", markerScript(marker), 0o700)
	c := CLIReviewer{Command: append([]string{good}, toolsOffArgv...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: true, Workdir: privateWorkdir(t), Timeout: time.Minute}
	if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "reads whatever HOME is") {
		t.Errorf("review: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command started")
	}
	os.Chmod(cliFixedHome, 0o755)
	if os.Getuid() != 0 {
		t.Log("not root: skipping the other user's home")
		return
	}
	if err := os.Chown(cliFixedHome, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if err := checkCLIFixedFiles(); err == nil || !strings.Contains(err.Error(), "neither this user nor root") {
		t.Errorf("a home owned by another user: %v", err)
	}
}

// While a credential is held, a CLI review is refused when another user
// could change the CLI's managed settings (cliManagedDirs, the directory,
// everything below it and every directory above it) or git's system
// configuration (cliSystemFiles), or create either: an env block there
// would send the token wherever it names. Absent is fine.
func TestCLIManagedSettingsAreChecked(t *testing.T) {
	origDirs, origFiles := cliManagedDirs, cliSystemFiles
	t.Cleanup(func() { cliManagedDirs, cliSystemFiles = origDirs, origFiles })
	t.Setenv(ClaudeOAuthEnv, "FAKE-TOKEN-123")
	parent := privateDir(t, "etc", 0o755)
	managed := filepath.Join(parent, "claude-code")
	gitconfig := filepath.Join(parent, "gitconfig")
	cliManagedDirs, cliSystemFiles = []string{managed}, []string{gitconfig}
	ok := func(what string) {
		t.Helper()
		if err := checkCLIFixedFiles(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused := func(what, want string) {
		t.Helper()
		if err := checkCLIFixedFiles(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	ok("absent, parent safe")
	if err := os.Chmod(parent, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	refused("absent, in a directory others could create it in", "writable by its group or by others")
	os.Chmod(parent, 0o755)
	if err := os.Mkdir(managed, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(managed, "managed-settings.json")
	if err := os.WriteFile(settings, []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:9"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dropins := filepath.Join(managed, "managed-settings.d")
	if err := os.Mkdir(dropins, 0o755); err != nil {
		t.Fatal(err)
	}
	ok("this user's own managed settings")
	os.Chmod(settings, 0o666)
	refused("a world-writable managed-settings.json", "writable by its group or by others")
	os.Chmod(settings, 0o644)
	os.Chmod(dropins, 0o777|os.ModeSticky)
	refused("a sticky managed-settings.d others can add to", "writable by its group or by others")
	os.Chmod(dropins, 0o755)
	os.Chmod(managed, 0o775)
	refused("a group-writable managed directory", "writable by its group or by others")
	os.Chmod(managed, 0o755)
	link := filepath.Join(dropins, "10-link.json")
	if err := os.Symlink(settings, link); err != nil {
		t.Fatal(err)
	}
	refused("a link below the managed directory", "is a link")
	os.Remove(link)
	if err := os.WriteFile(gitconfig, []byte("[safe]\n\tdirectory = *\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok("this user's own gitconfig")
	os.Chmod(gitconfig, 0o666)
	refused("a world-writable gitconfig", "writable by its group or by others")
	os.Chmod(gitconfig, 0o644)
	// The managed directory reached through a link.
	real := filepath.Join(parent, "real")
	if err := os.Rename(managed, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, managed); err != nil {
		t.Fatal(err)
	}
	refused("the managed directory is a link", "is a link")
	os.Remove(managed)
	if err := os.Rename(real, managed); err != nil {
		t.Fatal(err)
	}
	ok("restored")

	// Config load and review refuse it, given the token or not, before the
	// command starts.
	os.Chmod(settings, 0o666)
	for _, extra := range []string{`, "claude_oauth_token_from_env": true`, ``} {
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, extra+withWorkdir(t))))
		if err == nil || !strings.Contains(err.Error(), "managed settings") {
			t.Errorf("config %q: %v", extra, err)
		}
		noValue(t, "config", err, "FAKE-TOKEN-123")
	}
	marker := filepath.Join(t.TempDir(), "started")
	good := writeExe(t, privateDir(t, "safe", 0o700), "claude", markerScript(marker), 0o700)
	for _, pass := range []bool{true, false} {
		c := CLIReviewer{Command: append([]string{good}, toolsOffArgv...), ModelID: revModel, ClassTok: "sonnet", PassClaudeOAuth: pass, Workdir: privateWorkdir(t), Timeout: time.Minute}
		if _, err := c.Review(context.Background(), blindIn); err == nil || !strings.Contains(err.Error(), "managed settings") {
			t.Errorf("review, token passed %v: %v", pass, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command started")
	}
	os.Chmod(settings, 0o644)

	if os.Getuid() != 0 {
		t.Log("not root: skipping the other user's files")
		return
	}
	for _, p := range []string{settings, dropins, managed, gitconfig} {
		if err := os.Lchown(p, 65534, -1); err != nil {
			t.Fatal(err)
		}
		refused(p+" owned by another user", "neither this user nor root")
		if err := os.Lchown(p, 0, -1); err != nil {
			t.Fatal(err)
		}
	}
	ok("root's own")
}

// On Linux, when the environment the runner was started with cannot be
// read, the login token counts as held and set more than once could not be
// ruled out, so every CLI reviewer is held to the token checks and refused.
func TestUnreadableStartupEnvironmentFailsClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procEnviron is read on Linux only")
	}
	orig := procEnviron
	t.Cleanup(func() { procEnviron = orig })
	withoutToken(t, func() {
		if tokenInRunnerEnv() {
			t.Fatal("held with no token and a readable environment")
		}
		procEnviron = "/nonexistent-cog-review-shadow-environ"
		if !tokenInRunnerEnv() {
			t.Error("an unreadable environment counted as not held")
		}
		if err := checkTokenSetOnce(); err == nil || !strings.Contains(err.Error(), "could not be read") {
			t.Errorf("checkTokenSetOnce: %v", err)
		}
		if got := heldCredentials(nil); len(got) == 0 || !strings.Contains(got[0], "could not be read") {
			t.Errorf("heldCredentials: %v", got)
		}
		_, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, withWorkdir(t))))
		if err == nil || !strings.Contains(err.Error(), "could not be read") {
			t.Errorf("config: %v", err)
		}
		procEnviron = orig
	})
}
