package accounts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestImportRecordMigration(t *testing.T) {
	for _, state := range []string{"pending", "published", "deleted", "source scrubbed"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			source := t.TempDir()
			root := filepath.Dir(s.path)
			id := "ac_12345678901234567890"
			if state != "pending" {
				if err := s.ImportLegacyAccount(ctx, id, source); err != nil {
					t.Fatal(err)
				}
			}
			if state == "deleted" {
				if _, err := l.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
				if err := l.Cleanup(ctx, id, func(context.Context) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(map[string]any{"source": source, "account_id": id, "accounts_root": root, "entries": []string{"private-entry"}})
			sum := sha256.Sum256([]byte(source))
			paths := []string{filepath.Join(source, ".fuel-migration.json"), filepath.Join(root, fmt.Sprintf("import-%x.json", sum[:16]))}
			for _, path := range paths {
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if state == "source scrubbed" {
				if err := writeImportRecord(paths[0], ImportRecord{AccountID: id, SourceHash: fmt.Sprintf("%x", sum[:]), State: "complete"}); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				if err := s.MinimiseImportRecords(ctx, root); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range paths {
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if state == "pending" {
					if !bytes.Equal(got, raw) {
						t.Fatal("lost recovery record")
					}
					continue
				}
				for _, secret := range []string{source, root, "private-entry", "entries"} {
					if bytes.Contains(got, []byte(secret)) {
						t.Fatalf("retained %s: %s", secret, got)
					}
				}
				var record ImportRecord
				if err := json.Unmarshal(got, &record); err != nil || record.State != "complete" || record.SourceHash != fmt.Sprintf("%x", sum[:]) {
					t.Fatal(string(got), err)
				}
			}
		})
	}
}
