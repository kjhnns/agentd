package procgroup

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

// pPID is P_PID of <linux/wait.h> (not in package syscall).
const pPID = 1

// waitid is waitid(P_PID, pid, &info, WEXITED|WNOWAIT): it blocks until the
// leader exits and leaves it unreaped. A var so tests can make it fail.
var waitid = func(pid int) error {
	var info [16]uint64 // siginfo_t is 128 bytes on every Linux arch
	_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
		uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// cancel is the exec.Cmd Cancel hook: SIGKILL to the group while the leader
// is not marked exited, else os.ErrProcessDone (exec treats that as no error).
func (c *Cmd) cancel() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exited {
		return os.ErrProcessDone
	}
	return killGroup(c.Process.Pid)
}

// holdExit blocks until the leader exits and leaves it unreaped (waitid
// WNOWAIT), so its pid and group id stay pinned. The exit watcher started by
// Start runs it; Wait reaps only after it returned. It then marks the leader
// exited and kills what is left of the group (a child that holds a pipe, a
// hook's background job). If waitid fails, nothing is pinned: the leader is
// only marked exited, no signal is sent.
func (c *Cmd) holdExit() {
	var err error
	for {
		err = waitid(c.Process.Pid)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exited {
		return
	}
	c.exited = true
	if err == nil {
		_ = killGroup(c.Process.Pid)
	}
}

// killGroup sends SIGKILL to the group that pid leads. Callers hold c.mu and
// know the leader is not reaped. A var so tests can watch every call.
var killGroup = func(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
