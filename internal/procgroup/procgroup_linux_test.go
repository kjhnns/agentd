package procgroup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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
