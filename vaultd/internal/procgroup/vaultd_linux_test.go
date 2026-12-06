package procgroup

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Tests that belong to the vaultd copy only (hardening item 26): the raw
// waitid replaces golang.org/x/sys/unix, and vaultd must not grow a second
// raw group kill.

// TestWaitidLeavesLeaderUnreaped: the syscall-level waitid returns when the
// leader exits and leaves it a zombie (WNOWAIT), so its pid stays pinned.
func TestWaitidLeavesLeaderUnreaped(t *testing.T) {
	c := CommandContext(context.Background(), "true")
	if err := c.Cmd.Start(); err != nil { // the raw Start: no exit watcher
		t.Fatal(err)
	}
	pid := c.Process.Pid
	if err := waitid(pid); err != nil {
		t.Fatalf("waitid: %v", err)
	}
	if ppid(pid) != os.Getpid() {
		t.Fatalf("leader %d is gone after waitid: it was reaped", pid)
	}
	if err := c.Cmd.Wait(); err != nil {
		t.Fatalf("reap after waitid: %v", err)
	}
}

// TestWaitidFailureSendsNoSignal: if waitid fails, nothing pins the leader,
// so the exit watcher must only mark it exited, never kill the group, and
// Wait must still return (Opus review 7a, runs/12/NEON-REVIEW.md).
func TestWaitidFailureSendsNoSignal(t *testing.T) {
	calls, _ := watchKills(t)
	orig := waitid
	waitid = func(int) error { return syscall.ECHILD }
	t.Cleanup(func() { waitid = orig })
	c := CommandContext(context.Background(), "sleep", "0.2")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after a failed waitid")
	}
	if n := calls(); n != 0 {
		t.Fatalf("%d group kills after a failed waitid", n)
	}
	if err := c.Cancel(); err != os.ErrProcessDone {
		t.Fatalf("Cancel after a failed waitid = %v, want os.ErrProcessDone", err)
	}
	if n := calls(); n != 0 {
		t.Fatalf("Cancel sent %d group kills after a failed waitid", n)
	}
}

// TestNoRawGroupKillOutsideProcgroup: every process group in vaultd goes
// through this package (8 raw kill(-pgid) copies before item 26).
func TestNoRawGroupKillOutsideProcgroup(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bad := regexp.MustCompile(`syscall\.Kill\(-|unix\.Kill\(-|Setpgid:\s*true|\.Cmd\.(Wait|Run|Output|CombinedOutput)\(|\.Process\.Wait\(`)
	self, _ := filepath.Abs(".")
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == self || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if bad.MatchString(line) {
				t.Errorf("%s:%d: raw process-group handling outside internal/procgroup: %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
