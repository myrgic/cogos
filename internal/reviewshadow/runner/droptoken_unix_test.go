//go:build unix

package runner

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// dropLoginToken replaces this test binary, when its environment holds the
// login token's variable (whatever its value, unread), with itself started
// again without it, so the variable is gone from /proc/self/environ too
// (os.Unsetenv clears only the Go runtime's copy). It returns only when the
// variable is not set; if the exec fails it exits.
func dropLoginToken() {
	if _, ok := os.LookupEnv(ClaudeOAuthEnv); !ok {
		return
	}
	exe, err := os.Executable()
	if err == nil {
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, ClaudeOAuthEnv+"=") {
				env = append(env, kv)
			}
		}
		err = syscall.Exec(exe, os.Args, env)
	}
	fmt.Fprintf(os.Stderr, "%s is set; starting the tests again without it failed (%v): unset it and run the tests again\n", ClaudeOAuthEnv, err)
	os.Exit(2)
}

// The binary's own initial environment, as other processes of this user
// read it, never holds the login token's variable (dropLoginToken).
func TestNoLoginTokenInProcEnviron(t *testing.T) {
	b, err := os.ReadFile("/proc/self/environ")
	if err != nil {
		t.Skip("no /proc/self/environ here")
	}
	for _, kv := range strings.Split(string(b), "\x00") {
		if strings.HasPrefix(kv, ClaudeOAuthEnv+"=") {
			t.Fatalf("/proc/self/environ holds %s", ClaudeOAuthEnv)
		}
	}
}
