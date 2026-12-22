//go:build unix

package runner

import (
	"errors"
	"os/exec"
	"syscall"
)

// procGroup is a CLI reviewer's process group: the command leads a group
// of its own, and killing the group kills everything still in it.
// PROTOTYPE. A descendant that calls setsid or setpgid has left the group
// and is not killed.
type procGroup struct{}

func newProcGroup() (*procGroup, error) { return &procGroup{}, nil }

func (*procGroup) prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setPdeathsig(cmd.SysProcAttr)
}

func (*procGroup) attach(*exec.Cmd) error { return nil }

// kill kills the whole group. A group that is already gone is not an error.
func (*procGroup) kill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (*procGroup) close() {}
