package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// ImportRecord retains recovery paths only while an import is unfinished.
type ImportRecord struct {
	Source     string `json:"source,omitempty"`
	AccountID  string `json:"account_id"`
	SourceHash string `json:"source_hash,omitempty"`
	State      string `json:"state,omitempty"`
}

// CompleteImportRecords scrubs the source fence before discarding its address.
func CompleteImportRecords(root, source, accountID string) error {
	sum := sha256.Sum256([]byte(source))
	record := ImportRecord{AccountID: accountID, SourceHash: hex.EncodeToString(sum[:]), State: "complete"}
	fence := filepath.Join(source, ".fuel-migration.json")
	if _, err := os.Stat(fence); err == nil {
		if err = writeImportRecord(fence, record); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeImportRecord(filepath.Join(root, "import-"+hex.EncodeToString(sum[:16])+".json"), record)
}

func writeImportRecord(path string, record ImportRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".import-record-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// MinimiseImportRecords upgrades published imports under the root owner lock.
// An unpublished import keeps its paths so the CLI can resume the move.
func (s *Store) MinimiseImportRecords(ctx context.Context, root string) error {
	paths, err := filepath.Glob(filepath.Join(root, "import-*.json"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var record ImportRecord
		if err = json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record.Source == "" {
			continue
		}
		sum := sha256.Sum256([]byte(record.Source))
		var published bool
		if err = s.read.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM fuel_admin_imports WHERE source_hash = ? AND account_id = ?)", hex.EncodeToString(sum[:]), record.AccountID).Scan(&published); err != nil {
			return err
		}
		if published {
			if err = CompleteImportRecords(root, record.Source, record.AccountID); err != nil {
				return err
			}
		}
	}
	return nil
}
