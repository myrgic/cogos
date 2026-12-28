//go:build unix

package cishadow

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// runInGroup starts cmd in its own process group and kills the whole group
// when the step's shell exits or ctx ends, so the step's children do not
// outlive it. cmd's output must be files, not pipes, so Wait returns when
// the shell exits whatever its children hold open.
func runInGroup(ctx context.Context, cmd *exec.Cmd) error {
	becomeSubreaper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return err
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
		return ctx.Err()
	}
}
