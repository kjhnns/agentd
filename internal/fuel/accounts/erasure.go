package accounts

import (
	"context"
	"database/sql"
	"errors"
)

type checkpointDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func truncateWAL(ctx context.Context, db checkpointDB) error {
	var busy, frames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || frames != 0 || checkpointed != 0 {
		return errors.New("accounts: erasure checkpoint busy")
	}
	return nil
}

func migrateErasure(ctx context.Context, tx *sql.Tx, upgrade bool) error {
	var oldSource bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('fuel_admin_imports') WHERE name = 'source')").Scan(&oldSource); err != nil {
		return err
	}
	if oldSource {
		rows, err := tx.QueryContext(ctx, "SELECT source, account_id FROM fuel_admin_imports")
		if err != nil {
			return err
		}
		var records [][2]string
		for rows.Next() {
			var source, id string
			if err := rows.Scan(&source, &id); err != nil {
				rows.Close()
				return err
			}
			records = append(records, [2]string{subjectHash(source), id})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DROP TABLE fuel_admin_imports; "+importSchema); err != nil {
			return err
		}
		for _, record := range records {
			if _, err = tx.ExecContext(ctx, "INSERT INTO fuel_admin_imports(source_hash, account_id) VALUES (?, ?)", record[0], record[1]); err != nil {
				return err
			}
		}
	} else if _, err := tx.ExecContext(ctx, importSchema); err != nil {
		return err
	}
	if upgrade {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'account_lifecycle')").Scan(&exists); err != nil {
			return err
		}
		if exists {
			_, err := tx.ExecContext(ctx, "UPDATE account_lifecycle SET cleanup_pending = 1 WHERE account_id IN (SELECT id FROM accounts WHERE status = 'deleted')")
			return err
		}
	}
	return nil
}

const importSchema = `CREATE TABLE IF NOT EXISTS fuel_admin_imports (
 source_hash TEXT PRIMARY KEY NOT NULL,
 account_id TEXT NOT NULL UNIQUE REFERENCES accounts(id)
);`

// ImportLegacyAccount publishes an import through the owner's secure writer.
// The source hash fences retries without retaining a filesystem path.
func (s *Store) ImportLegacyAccount(ctx context.Context, accountID, source string) error {
	if !accountIDPattern.MatchString(accountID) || source == "" {
		return ErrInvalid
	}
	l := s.lifecycle.Load()
	if l == nil {
		return ErrInvalid
	}
	release, err := l.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if err = l.owns(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var recordedID string
	hash := subjectHash(source)
	err = tx.QueryRowContext(ctx, "SELECT account_id FROM fuel_admin_imports WHERE source_hash = ?", hash).Scan(&recordedID)
	if errors.Is(err, sql.ErrNoRows) {
		if err = insertAccount(ctx, tx, Account{ID: accountID, CreatedAt: s.now(), Status: StatusActive}); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO fuel_admin_imports(source_hash, account_id) VALUES (?, ?)", hash, accountID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if recordedID != accountID {
		return errors.New("accounts: migration identity mismatch")
	}
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM accounts WHERE id = ?", accountID).Scan(&status); err != nil {
		return err
	}
	if status != StatusActive {
		return ErrInactive
	}
	return tx.Commit()
}
