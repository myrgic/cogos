//go:build !unix

package runner

import "os/exec"

// newProcessGroup is a no-op off unix. PROTOTYPE: on Windows only the
// command itself is killed on timeout; WaitDelay still bounds the wait.
func newProcessGroup(*exec.Cmd) {}

// killProcessGroup kills the command itself off unix.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	cmd.Process.Kill()
	return nil
}
