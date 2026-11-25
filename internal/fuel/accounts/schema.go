package accounts

import (
	"context"
	"fmt"
)

var migrations = []string{`
CREATE TABLE accounts (
    id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 23 AND substr(id, 1, 3) = 'ac_' AND substr(id, 4) NOT GLOB '*[^0-9a-f]*'),
    created_at TEXT NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('active', 'disabled', 'deleted')),
    apple_sub TEXT UNIQUE CHECK(apple_sub <> ''),
    email TEXT
);
CREATE TABLE tokens (
    id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    name TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('app', 'api', 'web')),
    scope TEXT NOT NULL CHECK(scope IN ('full', 'read')),
    hash BLOB NOT NULL UNIQUE CHECK(length(hash) = 32),
    created_at TEXT NOT NULL,
    last_used_at TEXT,
    revoked_at TEXT
);
CREATE INDEX tokens_account ON tokens(account_id);
CREATE TABLE link_codes (
    code_hash BLOB PRIMARY KEY NOT NULL CHECK(length(code_hash) = 32),
    account_id TEXT NOT NULL REFERENCES accounts(id),
    purpose TEXT NOT NULL CHECK(purpose IN ('web', 'telegram')),
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at TEXT
);
CREATE INDEX link_codes_account ON link_codes(account_id);
CREATE TABLE telegram_links (
    telegram_user_id INTEGER PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    linked_at TEXT NOT NULL
);
CREATE INDEX telegram_links_account ON telegram_links(account_id);
CREATE TABLE apple_revocations (
    id INTEGER PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    created_at TEXT NOT NULL,
    done_at TEXT,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX apple_revocations_pending ON apple_revocations(done_at);
CREATE TABLE usage (
    account_id TEXT NOT NULL REFERENCES accounts(id),
    day TEXT NOT NULL,
    turns INTEGER NOT NULL CHECK(turns >= 0),
    photo_turns INTEGER NOT NULL CHECK(photo_turns >= 0 AND photo_turns <= turns),
    PRIMARY KEY(account_id, day)
);
`, `
ALTER TABLE accounts ADD COLUMN deleted_at TEXT;
ALTER TABLE accounts ADD COLUMN apple_sub_hash TEXT;
UPDATE accounts SET email = '';
CREATE TABLE apple_revocations_minimal (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    created_at TEXT NOT NULL,
    done_at TEXT,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    last_error TEXT NOT NULL DEFAULT ''
);
INSERT INTO apple_revocations_minimal SELECT * FROM apple_revocations;
DROP TABLE apple_revocations;
ALTER TABLE apple_revocations_minimal RENAME TO apple_revocations;
CREATE INDEX apple_revocations_pending ON apple_revocations(done_at);
`}

const schemaVersion = 3

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > schemaVersion {
		return fmt.Errorf("accounts: unsupported schema version %d", version)
	}
	for i := version; i < len(migrations); i++ {
		if _, err = tx.ExecContext(ctx, migrations[i]); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, round3Schema); err != nil {
		return err
	}
	if err = migrateRound8(ctx, tx); err != nil {
		return err
	}
	if err = migrateTelegramGoals(ctx, tx); err != nil {
		return err
	}
	if err = migrateMinimisation(ctx, tx, version < 2); err != nil {
		return err
	}
	if err = migrateErasure(ctx, tx, version < 3); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if version < 3 {
		// Leave version 2 until both the rebuild and WAL scrub succeed.
		if _, err = s.db.ExecContext(ctx, "VACUUM"); err != nil {
			return err
		}
		if err = truncateWAL(ctx, s.db); err != nil {
			return err
		}
		if _, err = s.db.ExecContext(ctx, "PRAGMA user_version = 3"); err != nil {
			return err
		}
		return truncateWAL(ctx, s.db)
	}
	return nil
}

// Lifecycle metadata is created only by explicit coordinator initialization.
const lifecycleSchema = `
CREATE TABLE IF NOT EXISTS account_lifecycle (
    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id),
    generation INTEGER NOT NULL DEFAULT 1 CHECK(generation > 0),
    cleanup_pending INTEGER NOT NULL DEFAULT 0 CHECK(cleanup_pending IN (0, 1))
);
CREATE TABLE IF NOT EXISTS lifecycle_owner (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    epoch INTEGER NOT NULL CHECK(epoch > 0)
);
INSERT INTO account_lifecycle(account_id, generation, cleanup_pending)
    SELECT id, 1, 1 FROM accounts WHERE status = 'deleted'
    ON CONFLICT(account_id) DO NOTHING;
INSERT INTO lifecycle_owner(id, epoch) VALUES (1, 1)
    ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1;
`

// These tables are additive and leave the existing schema version unchanged.
const round3Schema = `
CREATE TABLE IF NOT EXISTS invites (
 code_hash BLOB PRIMARY KEY NOT NULL CHECK(length(code_hash) = 32),
 created_at TEXT NOT NULL,
 used_by_sub TEXT,
 used_at TEXT,
 CHECK((used_by_sub IS NULL) = (used_at IS NULL))
);
CREATE TABLE IF NOT EXISTS admin_requests (
 id INTEGER PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind IN ('disable', 'enable', 'delete', 'bind_apple')),
 account_id TEXT NOT NULL,
 argument TEXT NOT NULL,
 created_at TEXT NOT NULL,
 done_at TEXT,
 error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS admin_requests_pending ON admin_requests(done_at, id);
CREATE TABLE IF NOT EXISTS telegram_modes (
 telegram_user_id INTEGER PRIMARY KEY REFERENCES telegram_links(telegram_user_id) ON DELETE CASCADE,
 account_id TEXT NOT NULL REFERENCES accounts(id),
 link_version TEXT NOT NULL
);
`
