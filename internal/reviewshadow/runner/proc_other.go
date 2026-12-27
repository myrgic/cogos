//go:build !unix && !windows

package runner

import (
	"errors"
	"os/exec"
)

// procGroup cannot be built here: with no way to kill what a command
// starts, the CLI reviewer refuses to run (fails closed). PROTOTYPE.
type procGroup struct{}

func newProcGroup() (*procGroup, error) {
	return nil, errors.New("the CLI reviewer needs process groups or Job Objects, which this platform lacks")
}

func (*procGroup) prepare(*exec.Cmd)      {}
func (*procGroup) attach(*exec.Cmd) error { return nil }
func (*procGroup) kill(*exec.Cmd) error   { return nil }
func (*procGroup) close()                 {}
