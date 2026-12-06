package runlog

import (
	"bytes"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoteCountsAndLogsOncePerKind: a best-effort append that fails is
// counted per error kind and logged at the 1st and 10th failure only, and the
// payload never reaches the log (hardening item 9).
func TestNoteCountsAndLogsOncePerKind(t *testing.T) {
	l, err := Open(filepath.Join(t.TempDir(), "run.jsonl"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(prev); log.SetFlags(flags) }()

	// A payload whose marshaler fails with private text in its error.
	l.Note("event", leakyMarshaler{})
	if got := l.Failures(FailMarshal); got != 1 {
		t.Fatalf("marshal failures = %d, want 1", got)
	}

	// A closed file: every append fails at the stat step.
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for i := 0; i < 12; i++ {
		l.Note("input", map[string]string{"text": "PRIVATE-MESSAGE-TEXT"})
	}
	if got := l.Failures(FailStat); got != 12 {
		t.Fatalf("stat failures = %d, want 12", got)
	}
	out := buf.String()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 log lines (marshal 1st, stat 1st, stat 10th), got %d:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "kind=marshal record=event failures_of_kind=1") {
		t.Errorf("line 1 = %q", lines[0])
	}
	if !strings.Contains(lines[1], "kind=stat record=input failures_of_kind=1:") {
		t.Errorf("line 2 = %q", lines[1])
	}
	if !strings.Contains(lines[2], "kind=stat record=input failures_of_kind=10:") {
		t.Errorf("line 3 = %q", lines[2])
	}
	if strings.Contains(out, "PRIVATE-MESSAGE-TEXT") || strings.Contains(out, "PRIVATE-MARSHAL-TEXT") {
		t.Errorf("payload leaked into the log:\n%s", out)
	}

	var nilLog *Log
	nilLog.Note("input", "x") // must not panic
}

func TestLogWorthy(t *testing.T) {
	for n, want := range map[int]bool{1: true, 2: false, 9: false, 10: true, 11: false, 20: false, 100: true, 1000: true, 1001: false} {
		if got := logWorthy(n); got != want {
			t.Errorf("logWorthy(%d) = %v, want %v", n, got, want)
		}
	}
}

type leakyMarshaler struct{}

func (leakyMarshaler) MarshalJSON() ([]byte, error) {
	return nil, errors.New("cannot encode PRIVATE-MARSHAL-TEXT")
}
