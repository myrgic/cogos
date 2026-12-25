// Package kernelrestart puts a reviewed build of this kernel live and restarts
// it, or puts the old one back. It is the updater behind the Stage tools
// restart_kernel and kernel_restart_status, and it follows the deploy piece of
// "RFC: Kernel-Native Mutation Capability": a caller records which commit it
// wants live, and a detached updater converges on it. A caller never names a
// path, an address or a command.
//
// The kernel only writes the run record and starts the updater as its own
// systemd user unit, because everything in the kernel's own unit stops with it.
// The updater then does the work. It takes the commit id from the request,
// checks everything about it again, and refuses a request whose version,
// installation or commit does not fit, or whose unit or health address is
// malformed:
//
//	verifying   the commit is on main, ahead of the live build, and every merge
//	            between them was reviewed and tested (see GitHub.Verify, also
//	            for how far that record can be trusted)
//	building    a fresh checkout of exactly that commit, beside the live build,
//	            with a Go toolchain and Go modules that are already on the
//	            machine (Host.Preflight says beforehand whether they are)
//	waiting     until no agent turn runs, for a bounded time
//	restarting  the "current" link moves in one rename, then one restart (a
//	            restart of the same build is tried a second time if need be)
//	checking    the new build answers healthy, as itself, several times
//
// and ends in exactly one terminal state. Nothing on the machine changes for
// refused, build_failed and busy. An unhealthy build ends in rolled_back: the
// link goes back and the old build is restarted and checked the same way.
//
// One run at a time: the updater holds a file lock for its whole life. Two
// restarts are at least ten minutes apart, and a commit that was rolled back is
// not taken again. The record is a file, so its result can be read after the
// restart has cut every connection. It lies beside the builds, where only
// someone who could replace the kernel itself can change it.
//
// What this does not do: it does not survive the machine going down between the
// swap and the check, it takes whatever answers on the kernel's port for the
// kernel, as every other local client does, and it is no boundary against someone who already has a
// shell as the kernel's own user, who can do all of this by hand.
package kernelrestart
