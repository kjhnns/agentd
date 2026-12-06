// Package procgroup runs a child in its own process group and kills the
// whole group without the pid-reuse race of a raw kill(-pgid).
//
// The race: exec.Cmd calls Cancel from a goroutine that can run after Wait
// has reaped the child. Once the leader is reaped and its group is empty,
// the group id is a free number, and kill(-pgid) can hit an unrelated group.
//
// The fix: a process id, and so the group id of the group it leads, cannot be
// reused while the leader is a zombie. Right after Start, a watcher waits for
// the leader to exit WITHOUT reaping it (waitid WNOWAIT), marks it exited
// under a lock and kills what is left of its group (for example a child that
// still holds stdout, so a reader of StdoutPipe gets EOF). Wait reaps only
// after the watcher is done. Cancel takes the same lock and signals the group
// only while the leader is not marked exited, so every group kill happens
// while the leader is alive or a zombie.
//
// Use Cmd like exec.Cmd, but always through its own Start, Wait, Run, Output
// or CombinedOutput (never c.Cmd.Start, c.Cmd.Wait or c.Process.Wait).
//
// Origin: a copy of github.com/kjhnns/agentd/internal/procgroup (agentd commit
// 48f38d4, hardening item 24, design runs/12/DESIGN.md of the hardening loop).
// vaultd is its own module and cannot import agentd/internal; it also keeps
// no third-party dependency, so procgroup_linux.go calls waitid through
// syscall instead of golang.org/x/sys/unix. Keep the two copies in step.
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
	exited bool          // the leader exited; it may already be reaped
	held   chan struct{} // closed when the exit watcher is done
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

// Start starts the command and the exit watcher.
func (c *Cmd) Start() error {
	if err := c.Cmd.Start(); err != nil {
		return err
	}
	c.held = make(chan struct{})
	go func() {
		defer close(c.held)
		c.holdExit()
	}()
	return nil
}

// Wait waits for the exit watcher (the leader exited, its group is killed),
// then reaps the leader and returns what exec.Cmd.Wait returns.
func (c *Cmd) Wait() error {
	if c.held != nil {
		<-c.held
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

// Output runs the command and returns its stdout. Like exec.Cmd.Output, an
// *exec.ExitError carries stderr when Stderr was not set (the first 64 KiB).
func (c *Cmd) Output() ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var out bytes.Buffer
	stderr := &capped{max: 64 << 10}
	c.Stdout = &out
	capture := c.Stderr == nil
	if capture {
		c.Stderr = stderr
	}
	err := c.Run()
	var ee *exec.ExitError
	if capture && errors.As(err, &ee) {
		ee.Stderr = stderr.b.Bytes()
	}
	return out.Bytes(), err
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

// capped keeps the first max bytes written and drops the rest.
type capped struct {
	b   bytes.Buffer
	max int
}

func (w *capped) Write(p []byte) (int, error) {
	if room := w.max - w.b.Len(); room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
