package workspace

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotateContext(t *testing.T) {
	for _, line := range []string{"checkpoint 界\n"} {
		t.Run(line, func(t *testing.T) {
			w, err := Init(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte(line), 10000)
			if err := os.WriteFile(w.ContextMD(), data, 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := w.ComposeSystemPrompt()
			if err != nil {
				t.Fatal(err)
			}
			if err := w.RotateContext(); err != nil {
				t.Fatal(err)
			}
			after, err := w.ComposeSystemPrompt()
			// Same injected text; only the note changes: the older text
			// moved from context.md to context-archive/.
			wantAfter := strings.Replace(before, handoffNote(true, false), handoffNote(false, true), 1)
			if err != nil || wantAfter == before || after != wantAfter {
				t.Fatalf("injection changed after rotation: %v", err)
			}
			cut := sectionBoundary(data, maxSectionBytes)
			live, err := os.ReadFile(w.ContextMD())
			if err != nil || !bytes.Equal(live, data[:cut]) {
				t.Fatalf("wrong live prefix: %v", err)
			}
			path := filepath.Join(w.Root, "context-archive", time.Now().Format("2006-01")+".md")
			archive, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(archive, data[cut:]) {
				t.Fatalf("wrong archive tail: %v", err)
			}
			if err := w.RotateContext(); err != nil {
				t.Fatal(err)
			}
			again, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(archive, again) {
				t.Fatalf("second rotation changed archive: %v", err)
			}
			if err := os.WriteFile(w.ContextMD(), data, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := w.RotateContext(); err != nil {
				t.Fatal(err)
			}
			again, err = os.ReadFile(path)
			if err != nil || !bytes.Equal(again, append(archive, data[cut:]...)) {
				t.Fatalf("rotation did not append: %v", err)
			}
		})
	}
}

func TestRotateContextFailurePreservesLiveFile(t *testing.T) {
	w, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("checkpoint\n"), 10000)
	if err := os.WriteFile(w.ContextMD(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Root, "context-archive"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.RotateContext(); err == nil {
		t.Fatal("rotation succeeded with blocked archive")
	}
	got, err := os.ReadFile(w.ContextMD())
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("live file changed on failure: %v", err)
	}
}

// A file without a line boundary inside the budget is left alone.
func TestRotateContextKeepsAFileWithoutLineBoundary(t *testing.T) {
	w, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("one very long line without a newline"), 10000)
	if err := os.WriteFile(w.ContextMD(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.RotateContext(); err != nil {
		t.Fatal(err)
	}
	live, err := os.ReadFile(w.ContextMD())
	if err != nil || !bytes.Equal(live, data) {
		t.Fatalf("live file changed: %v", err)
	}
	if archives, _ := filepath.Glob(filepath.Join(w.Root, "context-archive", "*.md")); len(archives) != 0 {
		t.Fatalf("unexpected archive: %v", archives)
	}
}

func TestStoreHandoffBudget(t *testing.T) {
	for _, kib := range []int{0, 16} {
		t.Run(fmt.Sprintf("%dKiB", kib), func(t *testing.T) {
			budget := 32 * 1024
			store := NewStore(t.TempDir(), "default")
			if kib != 0 {
				budget = kib * 1024
				store = NewStore(store.Root, store.Default, WithHandoffKiB(kib))
			}
			w, err := store.Ensure("")
			if err != nil {
				t.Fatal(err)
			}
			if w.handoffBudget() != budget {
				t.Fatalf("Ensure budget = %d, want %d", w.handoffBudget(), budget)
			}
			w, err = store.Resolve("")
			if err != nil || w.handoffBudget() != budget {
				t.Fatalf("Resolve budget: %v, %v", w, err)
			}
			data := bytes.Repeat([]byte("c\n"), budget)
			for path, content := range map[string][]byte{
				w.ContextMD(): data,
				w.AgentsMD():  bytes.Repeat([]byte("i\n"), maxSectionBytes),
				w.IndexMD():   bytes.Repeat([]byte("m\n"), maxSectionBytes),
			} {
				if err := os.WriteFile(path, content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			prompt, err := w.ComposeSystemPrompt()
			if err != nil {
				t.Fatal(err)
			}
			handoff := strings.Split(prompt, "## Current handoff (context.md)\n\n")[1]
			want := strings.TrimSpace(string(data[:budget])) + "\n[truncated: older handoffs are further down in context.md]\n"
			if handoff != want {
				t.Fatalf("handoff content differs from %d-byte prefix", budget)
			}
			for _, line := range []string{"i\n", "m\n"} {
				if !strings.Contains(prompt, strings.TrimSpace(strings.Repeat(line, maxSectionBytes/2))) || strings.Contains(prompt, strings.Repeat(line, maxSectionBytes/2+1)) {
					t.Fatal("instructions or index cap changed")
				}
			}
			if err := w.RotateContext(); err != nil {
				t.Fatal(err)
			}
			live, err := os.ReadFile(w.ContextMD())
			if err != nil || !bytes.Equal(live, data) {
				t.Fatalf("rotated at exactly twice the budget: %v", err)
			}
			data = append(data, 'c')
			if err := os.WriteFile(w.ContextMD(), data, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := w.RotateContext(); err != nil {
				t.Fatal(err)
			}
			live, err = os.ReadFile(w.ContextMD())
			if err != nil || !bytes.Equal(live, data[:budget]) {
				t.Fatalf("wrong rotation boundary: %v", err)
			}
			archive, err := os.ReadFile(filepath.Join(w.Root, "context-archive", time.Now().Format("2006-01")+".md"))
			if err != nil || !bytes.Equal(archive, data[budget:]) {
				t.Fatalf("wrong archive: %v", err)
			}
		})
	}
}

func TestHandoffOptionRange(t *testing.T) {
	for _, kib := range []int{0, 3, 4, 64, 65} {
		s := NewStore("unused", "default", WithHandoffKiB(kib))
		w := &Workspace{handoffBytes: s.handoffBytes}
		want := maxSectionBytes
		if kib >= 4 && kib <= 64 {
			want = kib * 1024
		}
		if w.handoffBudget() != want {
			t.Fatalf("WithHandoffKiB(%d): %d, want %d", kib, w.handoffBudget(), want)
		}
	}
}

// The handoff note names where the text that is not injected really is:
// context.md before the first rotation, context-archive/ after it.
func TestHandoffNoteBeforeAndAfterRotation(t *testing.T) {
	w, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	budget := w.handoffBudget()
	note := func() string {
		t.Helper()
		got, err := readSection(w.ContextMD(), budget)
		if err != nil {
			t.Fatal(err)
		}
		i := strings.LastIndex(got, "\n[")
		if i < 0 {
			return ""
		}
		return got[i+1:]
	}
	small := []byte("newest handoff\n")
	if err := os.WriteFile(w.ContextMD(), small, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := note(); got != "" {
		t.Fatalf("small file, no archive: note %q", got)
	}
	big := bytes.Repeat([]byte("handoff line\n"), 3*budget/13)
	if err := os.WriteFile(w.ContextMD(), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := note(); got != "[truncated: older handoffs are further down in context.md]" {
		t.Fatalf("before the first rotation: %q", got)
	}
	if strings.Contains(note(), "context-archive") {
		t.Fatal("points to context-archive/ before it exists")
	}
	if err := w.RotateContext(); err != nil {
		t.Fatal(err)
	}
	if got := note(); got != "[older handoffs are in context-archive/]" {
		t.Fatalf("after rotation, within budget: %q", got)
	}
	if err := os.WriteFile(w.ContextMD(), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := note(); got != "[truncated: older handoffs are further down in context.md, the oldest in context-archive/]" {
		t.Fatalf("after rotation, over budget again: %q", got)
	}
}
