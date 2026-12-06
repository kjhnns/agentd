package workspace

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAutoCommitRunsNoHookOrFsmonitor: a hook (in .git/hooks and in a
// repo-configured core.hooksPath) and a core.fsmonitor command planted by the
// model do not run on autocommit. A plain git call afterwards runs them, so
// the plants are live.
func TestAutoCommitRunsNoHookOrFsmonitor(t *testing.T) {
	if !GitAvailable() {
		t.Skip("git not on PATH")
	}
	w, err := Init(filepath.Join(t.TempDir(), "ws"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hookMark, fsmMark := filepath.Join(dir, "hook.ran"), filepath.Join(dir, "fsmonitor.ran")
	hook := "#!/bin/sh\ntouch " + hookMark + "\n"
	hooksDir := filepath.Join(dir, "hooks")
	for _, d := range []string{filepath.Join(w.Root, ".git", "hooks"), hooksDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"pre-commit", "post-commit", "commit-msg", "post-index-change"} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	fsm := filepath.Join(dir, "fsmonitor")
	if err := os.WriteFile(fsm, []byte("#!/bin/sh\ntouch "+fsmMark+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"core.fsmonitor": fsm, "core.hooksPath": hooksDir} {
		if _, err := w.git("config", k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(w.Root, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := w.AutoCommit("turn h")
	if err != nil || sha == "" {
		t.Fatalf("AutoCommit: sha=%q err=%v", sha, err)
	}
	for _, m := range []string{hookMark, fsmMark} {
		if _, err := os.Stat(m); err == nil {
			t.Errorf("%s exists: a repo-planted command ran during autocommit", filepath.Base(m))
		}
	}
	// Control: plain git with the same repo config runs both plants.
	if err := os.WriteFile(filepath.Join(w.Root, "note.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := exec.Command("git", "-C", w.Root, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qam", "control")
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("control commit: %v: %s", err, out)
	}
	for _, m := range []string{hookMark, fsmMark} {
		if _, err := os.Stat(m); err != nil {
			t.Errorf("control: %s missing, the plant is not live: %v", filepath.Base(m), err)
		}
	}
}

// TestMaintenanceKeepsOldLock: an old objects/maintenance.lock is logged and
// left in place (age does not prove nobody holds it); the autocommit works.
func TestMaintenanceKeepsOldLock(t *testing.T) {
	if !GitAvailable() {
		t.Skip("git not on PATH")
	}
	w, err := Init(filepath.Join(t.TempDir(), "ws"))
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(w.Root, ".git", "objects", "maintenance.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Root, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	if sha, err := w.AutoCommit("turn m"); err != nil || sha == "" {
		t.Fatalf("AutoCommit: sha=%q err=%v", sha, err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("an existing maintenance.lock was removed: %v", err)
	}
	if !strings.Contains(buf.String(), "maintenance.lock") {
		t.Errorf("old maintenance.lock not logged; log:\n%s", buf.String())
	}
}
