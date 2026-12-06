// Package procgroup runs a child in its own process group and kills the
// whole group without the pid-reuse race of a raw kill(-pgid).
//
// The race: exec.Cmd calls Cancel from a goroutine that can run after Wait
// has reaped the child. Once the leader is reaped and its group is empty,
// the group id is a free number, and kill(-pgid) can hit an unrelated group.
//
// The fix: a process id, and so the group id of the group it leads, cannot be
// reused while the leader is a zombie. Wait first waits for the leader to
// exit WITHOUT reaping it (waitid WNOWAIT), marks it exited under a lock,
// kills what is left of its group, and only then reaps. Cancel takes the same
// lock and signals the group only while the leader is not marked exited, so
// every group kill happens while the leader is alive or a zombie.
//
// Use Cmd like exec.Cmd, but always through its own Wait, Run, Output or
// CombinedOutput (never c.Cmd.Wait or c.Process.Wait).
package procgroup

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// DefaultWaitDelay bounds the wait for output pipes that a process outside
// the group (one that called setsid) still holds after the leader exited.
const DefaultWaitDelay = 2 * time.Second

// Cmd is an exec.Cmd whose process group is killed when ctx ends and when
// the leader exits.
type Cmd struct {
	*exec.Cmd
	mu     sync.Mutex
	exited bool // the leader exited; it may already be reaped
}

// CommandContext is exec.CommandContext with the child in its own process
// group, a group kill on cancel and WaitDelay set to DefaultWaitDelay.
func CommandContext(ctx context.Context, name string, args ...string) *Cmd {
	c := &Cmd{Cmd: exec.CommandContext(ctx, name, args...)}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = c.cancel
	c.WaitDelay = DefaultWaitDelay
	return c
}

// Wait waits for the leader to exit, kills the rest of its group, then reaps
// the leader and returns what exec.Cmd.Wait returns.
func (c *Cmd) Wait() error {
	if c.Process != nil && c.ProcessState == nil {
		c.holdExit()
	}
	return c.Cmd.Wait()
}

// Run starts the command and waits for it.
func (c *Cmd) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

// Output runs the command and returns its stdout.
func (c *Cmd) Output() ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var b bytes.Buffer
	c.Stdout = &b
	err := c.Run()
	return b.Bytes(), err
}

// CombinedOutput runs the command and returns stdout and stderr together.
func (c *Cmd) CombinedOutput() ([]byte, error) {
	if c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("exec: Stdout or Stderr already set")
	}
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	err := c.Run()
	return b.Bytes(), err
}
