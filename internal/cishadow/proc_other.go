//go:build !unix

package cishadow

import (
	"context"
	"errors"
	"os/exec"
)

// runInGroup is not supported here: without process groups a step's
// children could outlive its timeout, so the runner refuses to run jobs.
func runInGroup(context.Context, *exec.Cmd) error {
	return errors.New("cishadow: running jobs needs process groups, which this OS build does not support")
}
