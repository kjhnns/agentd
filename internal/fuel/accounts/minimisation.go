package accounts

import (
	"context"
	"database/sql"
	"encoding/hex"
)

func subjectHash(sub string) string {
	return hex.EncodeToString(secretHash(sub))
}

func migrateMinimisation(ctx context.Context, tx *sql.Tx, upgrade bool) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS telegram_account_users (
 account_id TEXT NOT NULL REFERENCES accounts(id),
 telegram_user_id INTEGER NOT NULL,
 PRIMARY KEY(account_id, telegram_user_id)
);
INSERT INTO telegram_account_users(account_id, telegram_user_id)
 SELECT account_id, telegram_user_id FROM telegram_links WHERE true
 ON CONFLICT DO NOTHING;`)
	if err != nil || !upgrade {
		return err
	}
	// Purged request IDs must never identify a later request.
	if _, err = tx.ExecContext(ctx, `CREATE TABLE admin_requests_minimal (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 kind TEXT NOT NULL CHECK(kind IN ('disable', 'enable', 'delete', 'bind_apple')),
 account_id TEXT NOT NULL,
 argument TEXT NOT NULL,
 created_at TEXT NOT NULL,
 done_at TEXT,
 error TEXT NOT NULL DEFAULT ''
);
INSERT INTO admin_requests_minimal SELECT * FROM admin_requests;
DROP TABLE admin_requests;
ALTER TABLE admin_requests_minimal RENAME TO admin_requests;
CREATE INDEX admin_requests_pending ON admin_requests(done_at, id);`); err != nil {
		return err
	}
	// Old unlinked history has no recoverable account ownership.
	if _, err = tx.ExecContext(ctx, `DELETE FROM telegram_commands WHERE telegram_user_id NOT IN (SELECT telegram_user_id FROM telegram_links);
DELETE FROM telegram_link_versions WHERE telegram_user_id NOT IN (SELECT telegram_user_id FROM telegram_links);`); err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'account_lifecycle')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		// Recheck files before purging accounts deleted by an older binary.
		_, err = tx.ExecContext(ctx, `UPDATE account_lifecycle SET cleanup_pending = 1
 WHERE account_id IN (SELECT id FROM accounts WHERE status = 'deleted')`)
	}
	return err
}

// completeCleanup erases personal rows before clearing the obligation.
// Call it only after the account files have been removed.
func (s *Store) completeCleanup(ctx context.Context, accountID string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sub, hash string
	var pending bool
	if err = tx.QueryRowContext(ctx, `SELECT coalesce(a.apple_sub, ''), coalesce(a.apple_sub_hash, ''), c.cleanup_pending
 FROM accounts a JOIN account_lifecycle c ON c.account_id = a.id
 WHERE a.id = ? AND a.status = 'deleted'`, accountID).Scan(&sub, &hash, &pending); err != nil {
		return err
	}
	if !pending {
		if err = tx.Rollback(); err != nil {
			return err
		}
		return truncateWAL(ctx, conn)
	}
	if sub != "" {
		hash = subjectHash(sub)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM telegram_commands WHERE telegram_user_id IN (SELECT telegram_user_id FROM telegram_account_users WHERE account_id = ?)
 AND telegram_user_id NOT IN (SELECT telegram_user_id FROM telegram_links WHERE account_id <> ?)`, []any{accountID, accountID}},
		{`DELETE FROM telegram_link_versions WHERE telegram_user_id IN (SELECT telegram_user_id FROM telegram_account_users WHERE account_id = ?)
 AND telegram_user_id NOT IN (SELECT telegram_user_id FROM telegram_links WHERE account_id <> ?)`, []any{accountID, accountID}},
	} {
		if _, err = tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return err
		}
	}
	for _, table := range []string{"telegram_modes", "tokens", "link_codes", "telegram_links", "telegram_account_users", "usage", "confirmation_admissions", "admissions", "admin_requests"} {
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE account_id = ?", accountID); err != nil {
			return err
		}
	}
	var oldAdmissions bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'fuel_admissions')").Scan(&oldAdmissions); err != nil {
		return err
	}
	if oldAdmissions {
		if _, err = tx.ExecContext(ctx, "DELETE FROM fuel_admissions WHERE account_id = ?", accountID); err != nil {
			return err
		}
	}
	if sub != "" {
		if _, err = tx.ExecContext(ctx, "DELETE FROM admin_requests WHERE argument = ?", sub); err != nil {
			return err
		}
		// An empty subject keeps the redemption used without retaining identity.
		if _, err = tx.ExecContext(ctx, "UPDATE invites SET used_by_sub = '' WHERE used_by_sub = ?", sub); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM apple_revocations WHERE account_id = ? AND done_at IS NOT NULL", accountID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE apple_revocations SET attempts = 0, last_error = '' WHERE account_id = ?", accountID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE accounts SET apple_sub = NULL, email = '', created_at = '',
 deleted_at = coalesce(deleted_at, ?), apple_sub_hash = ? WHERE id = ?`, stamp(s.now()), hash, accountID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// A busy checkpoint leaves the durable obligation available for retry.
	if err = truncateWAL(ctx, conn); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "UPDATE account_lifecycle SET cleanup_pending = 0 WHERE account_id = ?", accountID); err != nil {
		return err
	}
	return truncateWAL(ctx, conn)
}
