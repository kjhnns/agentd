package procgroup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// watchKills replaces killGroup for one test. Every call records whether the
// leader was still unreaped at that moment: /proc/<pid> exists and its parent
// is this test process (alive or zombie). A kill after the reap fails that.
func watchKills(t *testing.T) (calls func() int, afterReap func() int) {
	t.Helper()
	var mu sync.Mutex
	n, bad := 0, 0
	orig := killGroup
	killGroup = func(pid int) error {
		mu.Lock()
		n++
		if ppid(pid) != os.Getpid() {
			bad++
		}
		mu.Unlock()
		return orig(pid)
	}
	t.Cleanup(func() { killGroup = orig })
	return func() int { mu.Lock(); defer mu.Unlock(); return n },
		func() int { mu.Lock(); defer mu.Unlock(); return bad }
}

// TestNoSignalAfterWait: once Wait returned, the Cancel hook is a no-op that
// reports os.ErrProcessDone and sends no signal (hardening item 24).
func TestNoSignalAfterWait(t *testing.T) {
	calls, afterReap := watchKills(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := CommandContext(ctx, "true")
	if err := c.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	before := calls()
	if err := c.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel after Wait = %v, want os.ErrProcessDone", err)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	if calls() != before {
		t.Fatalf("a group kill ran after Wait returned (%d calls, %d before)", calls(), before)
	}
	if afterReap() != 0 {
		t.Fatalf("%d group kills ran after the leader was reaped", afterReap())
	}
}

// TestCancelRacingExitNeverSignalsAfterReap: cancel fires around the moment a
// short child exits, many times. exec.Cmd may call the Cancel hook after its
// Wait reaped the child; every group kill must still see the leader unreaped.
// Without the guard in cancel, some runs kill after the reap and this fails.
func TestCancelRacingExitNeverSignalsAfterReap(t *testing.T) {
	calls, afterReap := watchKills(t)
	for i := 0; i < 300; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		c := CommandContext(ctx, "true")
		if err := c.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		go func(d time.Duration) { time.Sleep(d); cancel() }(time.Duration(i%30) * 100 * time.Microsecond)
		_ = c.Wait()
		cancel()
	}
	time.Sleep(100 * time.Millisecond)
	if afterReap() != 0 {
		t.Fatalf("%d of %d group kills ran after the leader was reaped", afterReap(), calls())
	}
}

// TestCancelHookAfterReapIsNoop forces the dangerous order: exec's Cancel
// hook runs only after Wait reaped the leader. The hook must then send no
// signal (deterministic version of the race test above).
func TestCancelHookAfterReapIsNoop(t *testing.T) {
	calls, afterReap := watchKills(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := CommandContext(ctx, "true")
	var hookErr error
	entered := make(chan struct{})
	orig := c.Cancel
	c.Cancel = func() error {
		close(entered)
		for ppid(c.Process.Pid) == os.Getpid() { // until Wait reaped the leader
			time.Sleep(time.Millisecond)
		}
		n := calls()
		hookErr = orig()
		if calls() != n {
			t.Error("the Cancel hook signalled the group after the reap")
		}
		return hookErr
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancel()
	<-entered // the hook runs before Wait, so exec cannot skip it
	if err := c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !errors.Is(hookErr, os.ErrProcessDone) {
		t.Fatalf("Cancel hook after the reap = %v, want os.ErrProcessDone", hookErr)
	}
	if afterReap() != 0 {
		t.Fatalf("%d group kills ran after the leader was reaped", afterReap())
	}
}

// TestReapWaitsForInFlightKill: while the Cancel hook is inside a group kill,
// the leader stays an unreaped zombie and Wait does not return.
func TestReapWaitsForInFlightKill(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	orig := killGroup
	killGroup = func(pid int) error {
		err := orig(pid)
		if n.Add(1) == 1 { // only the first call (the Cancel hook) blocks
			close(entered)
			<-release
		}
		return err
	}
	t.Cleanup(func() { killGroup = orig })
	ctx, cancel := context.WithCancel(context.Background())
	c := CommandContext(ctx, "sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	pid := c.Process.Pid
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	var released atomic.Bool
	t.Cleanup(func() { // on an early failure: unblock the hook, join Wait
		if released.CompareAndSwap(false, true) {
			close(release)
		}
		<-done
	})
	cancel()
	select {
	case <-entered: // SIGKILL sent, the hook still holds the lock
	case <-time.After(3 * time.Second):
		t.Fatal("the Cancel hook did not run")
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Wait returned (%v) while a group kill was in flight", err)
	default:
	}
	if ppid(pid) != os.Getpid() || state(pid) != 'Z' {
		t.Fatalf("leader %d is not our unreaped zombie during the kill (state %q)", pid, state(pid))
	}
	released.Store(true)
	close(release)
	select {
	case <-done:
		done <- nil // for the cleanup
	case <-time.After(3 * time.Second):
		t.Fatal("Wait did not return after the kill finished")
	}
	if ppid(pid) == os.Getpid() {
		t.Fatalf("leader %d not reaped after Wait", pid)
	}
}

// TestStdoutReaderGetsEOFWhenLeaderExits: the callers read StdoutPipe to EOF
// before Wait. A child that keeps stdout open after the leader exited is
// killed by the exit watcher, so the reader is not stuck until a deadline.
func TestStdoutReaderGetsEOFWhenLeaderExits(t *testing.T) {
	pidFile := t.TempDir() + "/pid"
	c := CommandContext(context.Background(), "sh", "-c", "sleep 300 & echo $! > "+pidFile+"; echo hi")
	stdout, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	read := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(stdout); read <- b }()
	select {
	case b := <-read:
		if strings.TrimSpace(string(b)) != "hi" {
			t.Errorf("stdout = %q", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stdout reader blocked: the pipe holder was not killed when the leader exited")
	}
	if err := c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	waitGone(t, pidFile)
}

// TestCancelKillsWholeGroup: a timeout kills the leader and its child.
func TestCancelKillsWholeGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	pidFile := t.TempDir() + "/pid"
	c := CommandContext(ctx, "sh", "-c", "sleep 300 & echo $! > "+pidFile+"; wait")
	start := time.Now()
	err := c.Run()
	if err == nil {
		t.Fatal("Run of a hung group: no error")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Run took %s after a 300ms timeout", took)
	}
	waitGone(t, pidFile)
}

// TestExitKillsLeftovers: the leader exits (0 or 1) and leaves a child that
// holds the output pipe. That child is killed before the reap, so the call
// returns at once instead of after WaitDelay, and an exit status survives.
func TestExitKillsLeftovers(t *testing.T) {
	for _, code := range []string{"0", "1"} {
		t.Run("exit"+code, func(t *testing.T) {
			pidFile := t.TempDir() + "/pid"
			c := CommandContext(context.Background(), "sh", "-c", "sleep 300 & echo $! > "+pidFile+"; echo out; exit "+code)
			c.WaitDelay = 30 * time.Second
			start := time.Now()
			out, err := c.CombinedOutput()
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("CombinedOutput took %s: the pipe holder was not killed", took)
			}
			if strings.TrimSpace(string(out)) != "out" {
				t.Errorf("output = %q", out)
			}
			var exit *exec.ExitError
			if code == "1" && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
				t.Errorf("err = %v, want exit status 1", err)
			}
			if code == "0" && err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			waitGone(t, pidFile)
		})
	}
}

// ppid reads the parent pid from /proc/<pid>/stat, or -1.
func ppid(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 2 {
		return -1
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// waitGone fails unless the pid in pidFile is gone or a zombie within 3 s.
func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	for deadline := time.Now().Add(3 * time.Second); ; {
		if syscall.Kill(pid, 0) != nil || state(pid) == 'Z' {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d still running: group not killed", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func state(pid int) byte {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 || i+2 >= len(b) {
		return 0
	}
	return b[i+2]
}
