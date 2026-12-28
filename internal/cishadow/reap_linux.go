//go:build linux

package cishadow

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const prSetChildSubreaper = 36

var subreaperOnce sync.Once

// becomeSubreaper makes the runner the parent of any process a step
// orphans, including one that left the step's process group with setsid,
// so reapLeftovers can find and kill it.
func becomeSubreaper() {
	subreaperOnce.Do(func() {
		_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	})
}

// reapLeftovers kills and reaps every child of the runner still alive once
// a step has ended. Steps run one at a time and the runner starts nothing
// else meanwhile, so any such child is something a step left behind. It
// repeats while killing one hands the runner that one's own children, and
// gives up after wait, returning how many it killed and how many are left.
// It never blocks waiting on a child. Pids in stuck are left out: an
// earlier step left them and they could not be stopped then. Those left at
// the end are added to stuck.
func reapLeftovers(wait time.Duration, stuck map[int]bool) (killed, left int) {
	self := os.Getpid()
	deadline := time.Now().Add(wait)
	signalled := map[int]bool{}
	for {
		kids := leftovers(self, stuck)
		if len(kids) == 0 {
			return killed, 0
		}
		for _, pid := range kids {
			if !signalled[pid] {
				signalled[pid] = true
				if syscall.Kill(pid, syscall.SIGKILL) == nil {
					killed++
				}
			}
			var ws syscall.WaitStatus
			_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		}
		if time.Now().After(deadline) {
			// Count again after this round's reaping, so a child reaped
			// just now is not reported as left behind.
			rest := leftovers(self, stuck)
			for _, pid := range rest {
				stuck[pid] = true
			}
			return killed, len(rest)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// leftovers lists the runner's children that are not in stuck.
func leftovers(self int, stuck map[int]bool) []int {
	var out []int
	for _, pid := range childrenOf(self) {
		if !stuck[pid] {
			out = append(out, pid)
		}
	}
	return out
}

// childrenOf lists the pids whose parent is ppid, from /proc.
func childrenOf(ppid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name is in parentheses and may hold spaces; the
		// fields after its closing parenthesis are state, then ppid.
		s := string(raw)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			continue
		}
		if p, err := strconv.Atoi(f[1]); err == nil && p == ppid {
			out = append(out, pid)
		}
	}
	return out
}
