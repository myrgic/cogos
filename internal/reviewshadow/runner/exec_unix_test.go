//go:build unix

package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	const mixed = `{"reviewers": {
		"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["claude", ` + toolsOff + `], "claude_oauth_token_from_env": true},
		"blind_b": {"kind": "cli", "class": "sonnet", "model": "m-b", "command": [%s], "home": %q},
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
	body := "#!/bin/sh\ntouch '" + marker + "'\n" + strings.TrimPrefix(fakeClaudeScript, "#!/bin/sh\n")
	planted = writeExe(t, privateDir(t, "group-writable-2", 0o770), "claude", body, 0o700)
	safe := privateDir(t, "safe", 0o700)
	good := writeExe(t, safe, "claude", body, 0o700)
	review := func(c CLIReviewer) error {
		os.Remove(marker)
		_, err := c.Review(context.Background(), blindIn)
		return err
	}
	plainCLI := func(argv ...string) CLIReviewer {
		return CLIReviewer{Command: argv, ModelID: revModel, ClassTok: "sonnet", Timeout: time.Minute}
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
		t.Errorf("the checked plain reviewer did not run: %v", err)
	}
	// It gets the checked PATH, and not the token.
	ww := privateDir(t, "world-writable", 0o777)
	pathOut := writeExe(t, privateDir(t, "path-out", 0o700), "claude", "#!/bin/sh\ncat >/dev/null\nprintf '{\"verdict\":\"approve\",\"summary\":\"%s|%s\",\"findings\":[],\"escalate\":false}' \"$PATH\" \"${"+ClaudeOAuthEnv+"-unset}\"\n", 0o700)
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
// other option (several take a value) or an assignment is refused.
func TestEnvShebangOptions(t *testing.T) {
	for _, ok := range [][]string{{"node"}, {"-S", "node", "--flag"}, {"node", "--x"}} {
		if name, err := envProgram(ok); err != nil || name != "node" {
			t.Errorf("%q: %q %v", ok, name, err)
		}
	}
	for _, bad := range [][]string{{}, {"-S"}, {"-u", "NAME", "node"}, {"--unset", "NAME", "node"}, {"--unset=NAME", "node"},
		{"-C", "/tmp", "node"}, {"--chdir", "/tmp", "node"}, {"-S", "-u", "X", "node"}, {"--split-string", "node"},
		{"--split-string=node"}, {"-P", "/tmp", "node"}, {"-i", "node"}, {"-", "node"}, {"A=B", "node"}, {"-S", "A=B", "node"},
		{"-S", "${X}"}, {"-S", `node\ x`}, {"-S", `"node"`}, {"-Snode"}} {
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
	p := writeExe(t, safe, "claude", "#!/usr/bin/env -S sh-like --flag\n", 0o700)
	if _, err := planCLIExec(p); err != nil {
		t.Errorf("env -S sh-like: %v", err)
	}
}

// With the token in the runner's environment and no workdir (or one under
// a shared directory, such as the system temp directory), a .git above the
// review folder stops the review before the command starts: the CLI would
// run git there.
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
	if err := review(true, ""); err != nil {
		t.Fatalf("no .git: %v", err)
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
			if err := review(pass, ""); err == nil || !strings.Contains(err.Error(), "would run git") {
				t.Errorf(".git %s, no workdir, token passed %v: %v", what, pass, err)
			}
		}
		// A private workdir under the same shared directory: still refused.
		wd := filepath.Join(shared, fmt.Sprintf("wd-%s", what))
		if err := os.Mkdir(wd, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := review(true, wd); err == nil || !strings.Contains(err.Error(), "would run git") {
			t.Errorf(".git %s, workdir under a shared directory: %v", what, err)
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
