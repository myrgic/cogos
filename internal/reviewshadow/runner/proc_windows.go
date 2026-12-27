//go:build windows

package runner

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procGroup is a CLI reviewer's Job Object, set to kill every process in it
// when the job is terminated or its last handle closes, so a shim such as
// a .cmd launcher cannot leave its real process running past a timeout.
// PROTOTYPE. The command is assigned to the job right after it starts; a
// process it spawns before that assignment escapes the job.
type procGroup struct{ job windows.Handle }

func newProcGroup() (*procGroup, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	return &procGroup{job: job}, nil
}

func (*procGroup) prepare(*exec.Cmd) {}

func (g *procGroup) attach(cmd *exec.Cmd) error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.AssignProcessToJobObject(g.job, h)
}

func (g *procGroup) kill(*exec.Cmd) error { return windows.TerminateJobObject(g.job, 1) }

func (g *procGroup) close() { windows.CloseHandle(g.job) }
