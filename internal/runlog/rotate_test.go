package runlog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var rotationNow = time.Date(2026, 11, 14, 12, 0, 0, 0, time.FixedZone("local", 3600))

func rotationLine(ts time.Time, kind string) string {
	return fmt.Sprintf("{\"ts\":%q,\"type\":%q,\"data\":{}}\n", ts.Format(time.RFC3339Nano), kind)
}

func largeOldLog() string {
	line := rotationLine(rotationNow.Add(-30*24*time.Hour), "turn")
	return strings.Repeat(line, rotationMaxBytes/len(line)+1)
}

func writeRotationLog(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertRotationFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, []byte(want)) {
		t.Fatalf("%s: content differs (got %d bytes, want %d), err=%v", path, len(got), len(want), err)
	}
}

func assertNoRotationTemp(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + ".rotate-tmp"); !os.IsNotExist(err) {
		t.Fatalf("rotation temp remains: %v", err)
	}
}

func TestRotateBelowLimitAndCleansTemp(t *testing.T) {
	for _, size := range []int{0, 100, rotationMaxBytes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runlog.jsonl")
			content := strings.Repeat("\n", size)
			writeRotationLog(t, path, content)
			writeRotationLog(t, path+".rotate-tmp", "leftover partial file")
			Rotate(path)
			assertRotationFile(t, path, content)
			assertNoRotationTemp(t, path)
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(entries) != 1 {
				t.Fatalf("unexpected files: %v, %v", entries, err)
			}
		})
	}
}

func TestRotatePolicyArchiveAndRestart(t *testing.T) {
	for _, copyFallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("copy=%v", copyFallback), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runlog.jsonl")
			cutoff := rotationNow.Add(-rotationMaxAge)
			kept := []string{
				rotationLine(cutoff.Add(-time.Hour), "session_create"),
				rotationLine(cutoff, "turn"),
				rotationLine(cutoff.Add(-time.Hour), "conversation_start"),
				rotationLine(rotationNow, "turn"),
				"{\"ts\":\"bad\",\"type\":\"turn\"}\n",
				"{\"type\":\"turn\"}\n",
				"{\"ts\":null}\n",
				"garbage\n",
				"\n",
			}
			original := largeOldLog() + kept[0] + rotationLine(cutoff.Add(-time.Nanosecond), "turn") + strings.Join(kept[1:], "")
			writeRotationLog(t, path, original)
			writeRotationLog(t, path+".rotate-tmp", "leftover partial file")
			link := os.Link
			if copyFallback {
				link = func(string, string) error { return errors.New("links unavailable") }
			}
			if err := rotate(path, rotationNow, retainRecords, link); err != nil {
				t.Fatal(err)
			}
			want := strings.Join(kept, "")
			assertRotationFile(t, path, want)
			archive := filepath.Join(filepath.Dir(path), "runlog-20261114-110000.jsonl")
			assertRotationFile(t, archive, original)
			assertNoRotationTemp(t, path)
			if err := rotate(path, rotationNow.Add(time.Second), retainRecords, link); err != nil {
				t.Fatal(err)
			}
			assertRotationFile(t, path, want)
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(entries) != 2 {
				t.Fatalf("unexpected files after restart: %v, %v", entries, err)
			}
			l, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Append("appended", map[string]string{"ok": "yes"}); err != nil {
				t.Fatal(err)
			}
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			records, err := Replay(path)
			if err != nil || len(records) == 0 || records[len(records)-1].Type != "appended" {
				t.Fatalf("append after rotation: records=%v err=%v", records, err)
			}
			assertRotationFile(t, archive, original)
		})
	}
}

func TestRotateWriteErrorKeepsOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runlog.jsonl")
	original := largeOldLog()
	writeRotationLog(t, path, original)
	injected := errors.New("injected write error")
	write := func(dst io.Writer, _ io.Reader, _ time.Time) error {
		if _, err := io.WriteString(dst, "partial content"); err != nil {
			t.Fatal(err)
		}
		return injected
	}
	if err := rotate(path, rotationNow, write, os.Link); !errors.Is(err, injected) {
		t.Fatalf("error = %v", err)
	}
	assertRotationFile(t, path, original)
	assertNoRotationTemp(t, path)
}

func TestRotateRepairsTailBeforeArchiving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runlog.jsonl")
	original := largeOldLog()
	writeRotationLog(t, path, original+"torn tail")
	if err := rotate(path, rotationNow, retainRecords, os.Link); err != nil {
		t.Fatal(err)
	}
	assertRotationFile(t, path, "")
	assertRotationFile(t, filepath.Join(filepath.Dir(path), "runlog-20261114-110000.jsonl"), original)
	torn, err := filepath.Glob(filepath.Join(filepath.Dir(path), "runlog.torn-*"))
	if err != nil || len(torn) != 1 {
		t.Fatalf("torn files=%v err=%v", torn, err)
	}
	assertRotationFile(t, torn[0], "torn tail")
}

func TestOpenDoesNotRotateSchedulerLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduler.jsonl")
	original := largeOldLog()
	writeRotationLog(t, path, original)
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	assertRotationFile(t, path, original)
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files: %v, %v", entries, err)
	}
}

func TestRotateArchiveCollisionKeepsOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runlog.jsonl")
	original := largeOldLog()
	writeRotationLog(t, path, original)
	archive := filepath.Join(filepath.Dir(path), "runlog-20261114-110000.jsonl")
	writeRotationLog(t, archive, "existing archive")
	if err := rotate(path, rotationNow, retainRecords, os.Link); err == nil {
		t.Fatal("expected archive collision error")
	}
	assertRotationFile(t, path, original)
	assertRotationFile(t, archive, "existing archive")
	assertNoRotationTemp(t, path)
}
