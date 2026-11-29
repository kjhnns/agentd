package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Variant B photos never outlive their turn: after a success and after a
// failure the account's work directory is gone (r203 MEDIUM).
func TestAccountPhotosRemovedAfterTurn(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.AccountRoot = filepath.Join(t.TempDir(), "accounts")
	work := filepath.Join(a.AccountRoot, "ac_1", "ws", "work")
	for _, mode := range []string{"tree", "crash"} {
		turn := Turn{Prompt: "MODE=" + mode, Schema: json.RawMessage(testSchema), Account: "ac_1",
			Files: map[string][]byte{"today.json": []byte(`{}`)}, Images: [][]byte{jpeg}}
		_, _ = a.Run(context.Background(), turn)
		if _, err := os.Stat(work); !os.IsNotExist(err) {
			t.Fatalf("%s: account work dir survived: %v", mode, err)
		}
	}
	// Cancel mid-turn.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _ = a.Run(ctx, Turn{Prompt: "MODE=hang", Schema: json.RawMessage(testSchema), Account: "ac_1", Images: [][]byte{jpeg}})
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("cancel: account work dir survived: %v", err)
	}
}

