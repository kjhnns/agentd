//go:build linux

package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/harness"
	"github.com/kjhnns/agentd/internal/procgroup"
)

// TestAutoCommitBoundedOnHungGit: a git that hangs (and starts a grandchild
// that holds the output pipe) must not block AutoCommit, which runs under the
// session lock. The call returns a timeout error within the bound plus the
// pipe wait, and the whole process group is gone (hardening item 9).
func TestAutoCommitBoundedOnHungGit(t *testing.T) {
	dir := t.TempDir()
	// The fake git answers rev-parse like a real repo, and hangs on status.
	pidFile := fakeGit(t, dir, "sleep 300 &\necho $! > PIDFILE\nwait\n")

	old := gitOpTimeout
	gitOpTimeout = 500 * time.Millisecond
	defer func() { gitOpTimeout = old }()

	w := &Workspace{Name: "hung", Root: dir}
	start := time.Now()
	sha, err := w.AutoCommit("turn x")
	took := time.Since(start)
	if err == nil {
		t.Fatalf("AutoCommit on a hung git: sha=%q, no error", sha)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error does not say timed out: %v", err)
	}
	if took > gitOpTimeout+procgroup.DefaultWaitDelay+3*time.Second {
		t.Errorf("AutoCommit took %s, want about %s", took, gitOpTimeout)
	}

	waitGone(t, pidFile)
}

// TestGitPipeHolderDoesNotBlock: git exits (with success or failure) but
// leaves a child in its group that holds the output pipe. procgroup kills
// that child when git exits, so the call returns at once (well under
// WaitDelay), keeps git's own result and leaves no child behind.
func TestGitPipeHolderDoesNotBlock(t *testing.T) {
	for _, code := range []string{"0", "1"} {
		t.Run("exit"+code, func(t *testing.T) {
			dir := t.TempDir()
			pidFile := fakeGit(t, dir, "sleep 300 &\necho $! > PIDFILE\nexit "+code+"\n")
			w := &Workspace{Name: "holder", Root: dir}
			t.Cleanup(func() { killPidFile(pidFile) })
			start := time.Now()
			_, err := w.git("status", "--porcelain", "-z")
			if took := time.Since(start); took > procgroup.DefaultWaitDelay {
				t.Errorf("git took %s: the pipe holder was not killed", took)
			}
			var exit *exec.ExitError
			if code == "1" && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
				t.Errorf("exit 1: err = %v, want exit status 1 through the wrap", err)
			}
			if code == "0" && err != nil {
				t.Errorf("exit 0: err = %v", err)
			}
			waitGone(t, pidFile)
		})
	}
}

func killPidFile(pidFile string) {
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// fakeGit puts a git script on PATH: rev-parse answers like a repo, any other
// command runs body (PIDFILE is replaced by the pid file path).
func fakeGit(t *testing.T, dir, body string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "child.pid")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do case \"$a\" in rev-parse) echo true; exit 0;; esac; done\n" +
		strings.ReplaceAll(body, "PIDFILE", pidFile)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
}

// waitGone fails unless the pid in pidFile ends (exits or is a zombie that
// nobody reaped yet) within 3 s. It kills the pid on failure.
func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("fake git did not start its child: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(3 * time.Second)
	for {
		if syscall.Kill(pid, 0) != nil || isZombie(pid) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d still running: process group not killed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// isZombie reads the state field of /proc/<pid>/stat (Linux). Elsewhere it
// reports false and the kill(0) probe decides.
func isZombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && i+2 < len(s) && s[i+2] == 'Z'
}

// TestGitEnvHoldsOnlyAllowList: a workspace git child gets the child env
// allow list plus the two GIT_* switches agentd sets, never another variable
// of agentd's environment (a fake secret, an inherited GIT_* override).
func TestGitEnvHoldsOnlyAllowList(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env")
	// The fake git copies its exec-time environment (not the shell's view).
	fakeGit(t, dir, "tr '\\0' '\\n' < /proc/$$/environ > "+dump+"\n")
	t.Setenv("SECRET_X", "leak")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hookspath=/tmp/evil'")
	w := &Workspace{Name: "env", Root: dir}
	if _, err := w.git("status"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"GIT_TERMINAL_PROMPT": true, "GIT_OPTIONAL_LOCKS": true}
	for _, kv := range harness.ChildEnv(os.Environ(), nil, nil) {
		k, _, _ := strings.Cut(kv, "=")
		allowed[k] = true
	}
	if allowed["SECRET_X"] || allowed["GIT_CONFIG_PARAMETERS"] {
		t.Fatal("test setup: the allow list itself holds the probe variables")
	}
	var keys int
	for _, kv := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, _, _ := strings.Cut(kv, "=")
		keys++
		if !allowed[k] {
			t.Errorf("git child env holds %q, outside the allow list", k)
		}
	}
	if keys < 2 || !strings.Contains(string(raw), "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("env dump looks wrong:\n%s", raw)
	}
}
