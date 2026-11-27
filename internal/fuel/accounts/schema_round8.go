package accounts

import (
	"context"
	"database/sql"
)

func migrateRound8(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(tokens)")
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, required, pk int
		var name, kind string
		var value sql.NullString
		if err = rows.Scan(&cid, &name, &kind, &required, &value, &pk); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, kind string }{
		{"expires_at", "TEXT"}, {"lifetime_ns", "INTEGER"}, {"renewed_at", "TEXT"},
	} {
		if !columns[column.name] {
			if _, err = tx.ExecContext(ctx, "ALTER TABLE tokens ADD COLUMN "+column.name+" "+column.kind); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS telegram_commands (
 update_id INTEGER PRIMARY KEY,
 telegram_user_id INTEGER NOT NULL,
 name TEXT NOT NULL,
 result TEXT NOT NULL CHECK(result IN ('linked', 'unlinked', 'invalid', 'stale')),
 created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_link_versions (
 telegram_user_id INTEGER PRIMARY KEY,
 linked_at TEXT NOT NULL
);
INSERT INTO telegram_link_versions(telegram_user_id, linked_at)
 SELECT telegram_user_id, linked_at FROM telegram_links WHERE true
 ON CONFLICT(telegram_user_id) DO NOTHING;
CREATE TABLE IF NOT EXISTS admissions (
 account_id TEXT NOT NULL REFERENCES accounts(id),
 client_id TEXT NOT NULL,
 request_hash TEXT NOT NULL,
 day TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(account_id, client_id)
);`+confirmationAdmissionsSchema)
	return err
}

const confirmationAdmissionsSchema = `CREATE TABLE IF NOT EXISTS confirmation_admissions (
 account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
 parent_client_id TEXT NOT NULL,
 client_id TEXT NOT NULL,
 PRIMARY KEY(account_id, parent_client_id),
 FOREIGN KEY(account_id, parent_client_id) REFERENCES admissions(account_id, client_id) ON DELETE CASCADE
);`

// The owner repairs claims left by older binaries before serving requests.
func migrateConfirmationAdmissions(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM confirmation_admissions
 WHERE NOT EXISTS (SELECT 1 FROM admissions a WHERE a.account_id = confirmation_admissions.account_id AND a.client_id = confirmation_admissions.parent_client_id)
 OR NOT EXISTS (SELECT 1 FROM accounts a WHERE a.id = confirmation_admissions.account_id AND a.status <> 'deleted')`); err != nil {
		return err
	}
	var cascade int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_list('confirmation_admissions') WHERE "table" = 'admissions' AND on_delete = 'CASCADE'`).Scan(&cascade); err != nil {
		return err
	}
	if cascade != 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE confirmation_admissions RENAME TO confirmation_admissions_old;`+confirmationAdmissionsSchema+`
 INSERT INTO confirmation_admissions SELECT * FROM confirmation_admissions_old;
 DROP TABLE confirmation_admissions_old;`)
	return err
}
