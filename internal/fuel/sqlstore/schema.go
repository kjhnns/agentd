package sqlstore

import (
	"context"
	"fmt"
)

// Migrations are append-only. Each version, including user_version, commits in
// one transaction. JSON envelopes retain the complete existing journal/record
// shapes, including fields that are not yet queried by this standalone store.
var migrations = []string{`
CREATE TABLE food_rows (
    local_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE CHECK (id <> ''),
    source TEXT NOT NULL CHECK (source IN ('fueld', 'variables_import')),
    variables_value_id TEXT UNIQUE CHECK (variables_value_id <> ''),
    op_id TEXT CHECK (op_id <> ''),
    record_date TEXT NOT NULL,
    created_at TEXT NOT NULL,
    data BLOB NOT NULL CHECK (json_valid(data) AND json_type(data) = 'object'),
    CHECK (source <> 'variables_import' OR variables_value_id IS NOT NULL),
    CHECK (source <> 'fueld' OR op_id IS NOT NULL)
);
CREATE INDEX food_rows_date ON food_rows(record_date, local_seq);
CREATE INDEX food_rows_op ON food_rows(op_id);
CREATE UNIQUE INDEX food_rows_own_op ON food_rows(op_id) WHERE source = 'fueld';

CREATE TABLE operations (
    op_id TEXT PRIMARY KEY NOT NULL,
    entry_id TEXT NOT NULL,
    item_id TEXT NOT NULL,
    record_date TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
CREATE INDEX operations_entry ON operations(entry_id);
CREATE TABLE journal (
    local_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    at TEXT NOT NULL,
    entry_id TEXT,
    op_id TEXT,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
CREATE INDEX journal_entry ON journal(entry_id, local_seq);
CREATE TABLE idem (
    client_id TEXT PRIMARY KEY NOT NULL CHECK (client_id <> ''),
    hash TEXT NOT NULL,
    kind TEXT NOT NULL,
    at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
CREATE INDEX idem_expiry ON idem(expires_at);
CREATE TABLE feed (
    local_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    entry_id TEXT,
    at TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
CREATE INDEX feed_entry ON feed(entry_id, local_seq);
CREATE TABLE records (
    local_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    op_id TEXT NOT NULL UNIQUE,
    record_id TEXT NOT NULL,
    record_type TEXT NOT NULL,
    variable TEXT NOT NULL,
    kind TEXT NOT NULL,
    record_date TEXT NOT NULL,
    variables_value_id TEXT UNIQUE,
    state TEXT NOT NULL,
    at TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
CREATE INDEX records_date ON records(record_date, local_seq);
CREATE INDEX records_identity ON records(record_id);
CREATE TABLE export_outbox (
    row_id TEXT NOT NULL REFERENCES food_rows(id),
    target TEXT NOT NULL CHECK (target <> ''),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    done_at TEXT,
    PRIMARY KEY (row_id, target)
);
CREATE INDEX export_outbox_pending ON export_outbox(done_at);
CREATE TABLE import_cursor (
    source TEXT PRIMARY KEY NOT NULL,
    cursor TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
`, `
ALTER TABLE journal ADD COLUMN event_key TEXT;
CREATE UNIQUE INDEX journal_event_key ON journal(event_key);
CREATE TABLE store_metadata (key TEXT PRIMARY KEY NOT NULL, value TEXT NOT NULL);
`, `
CREATE TABLE legacy_import_lines (
    source TEXT NOT NULL,
    identity TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload)),
    PRIMARY KEY(source, identity)
);
CREATE TABLE coach_events (
    local_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    entry_id TEXT NOT NULL UNIQUE,
    at TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (json_valid(payload))
);
`, `
CREATE TABLE local_events(seq INTEGER PRIMARY KEY AUTOINCREMENT, stream TEXT NOT NULL, payload BLOB NOT NULL CHECK(json_valid(payload)));
CREATE INDEX local_events_stream ON local_events(stream,seq);
CREATE TABLE local_values(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,variable TEXT NOT NULL,record_date TEXT NOT NULL,created_at TEXT NOT NULL,op_id TEXT,remote_id TEXT UNIQUE,own INTEGER NOT NULL,food INTEGER NOT NULL,raw TEXT NOT NULL,deleted INTEGER NOT NULL DEFAULT 0);
CREATE TABLE local_aliases(remote_id TEXT PRIMARY KEY NOT NULL, local_id TEXT NOT NULL REFERENCES local_values(id));
CREATE INDEX local_values_date ON local_values(record_date,seq);
CREATE INDEX local_values_op ON local_values(variable,op_id);
CREATE TABLE export_objects(id TEXT PRIMARY KEY NOT NULL);
INSERT INTO export_objects SELECT id FROM food_rows;
ALTER TABLE export_outbox RENAME TO export_outbox_h1;
CREATE TABLE export_outbox(row_id TEXT NOT NULL REFERENCES export_objects(id),target TEXT NOT NULL CHECK(target<>''),attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0),last_error TEXT NOT NULL DEFAULT '',done_at TEXT,next_at TEXT,PRIMARY KEY(row_id,target));
INSERT INTO export_outbox(row_id,target,attempts,last_error,done_at) SELECT row_id,target,attempts,last_error,done_at FROM export_outbox_h1;
DROP TABLE export_outbox_h1;
CREATE INDEX export_outbox_pending ON export_outbox(done_at);
CREATE TRIGGER food_export_identity AFTER INSERT ON food_rows BEGIN INSERT INTO export_objects(id) VALUES(new.id) ON CONFLICT DO NOTHING; END;
`, `
-- Local writes must retain the BLOB type expected by legacy/shadow readers.
UPDATE food_rows SET data=cast(data AS BLOB) WHERE typeof(data)='text';
CREATE INDEX local_values_own_op ON local_values(op_id) WHERE own=1;
ALTER TABLE export_outbox ADD COLUMN state TEXT NOT NULL DEFAULT 'pending';
ALTER TABLE export_outbox ADD COLUMN uncertain_at TEXT;
ALTER TABLE export_outbox ADD COLUMN empty_read_at TEXT;
-- Old attempted writes may have committed without a visible reply. Start a
-- fresh settle window on upgrade rather than treating them as safe to repeat.
UPDATE export_outbox SET state='uncertain',uncertain_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE done_at IS NULL AND attempts>0 AND row_id IN (SELECT id FROM local_values);
`, `
CREATE TABLE spreads(id TEXT PRIMARY KEY NOT NULL, created_at TEXT NOT NULL, entry_id TEXT, body JSON NOT NULL CHECK(json_valid(body)));
CREATE TRIGGER journal_spread AFTER INSERT ON journal
WHEN json_type(new.payload,'$.spread')='object'
BEGIN
 INSERT INTO spreads(id,created_at,entry_id,body)
 VALUES(json_extract(new.payload,'$.spread.spread_id'),json_extract(new.payload,'$.spread.created_at'),json_extract(new.payload,'$.spread.entry_id'),json_extract(new.payload,'$.spread'))
 ON CONFLICT(id) DO NOTHING;
END;
INSERT INTO spreads(id,created_at,entry_id,body)
 SELECT json_extract(payload,'$.spread.spread_id'),json_extract(payload,'$.spread.created_at'),json_extract(payload,'$.spread.entry_id'),json_extract(payload,'$.spread')
 FROM journal WHERE json_type(payload,'$.spread')='object' ON CONFLICT(id) DO NOTHING;
`, `
CREATE TABLE buttons(key TEXT PRIMARY KEY NOT NULL, pin_rank INTEGER, hidden INTEGER NOT NULL DEFAULT 0, label TEXT, scale REAL, updated_at TEXT);
CREATE TABLE workout_buttons(id TEXT PRIMARY KEY NOT NULL, label TEXT, kcal REAL, minutes INTEGER, created_at TEXT, deleted_at TEXT);
CREATE TABLE workouts(id TEXT PRIMARY KEY NOT NULL, record_date TEXT, label TEXT, kcal REAL, minutes INTEGER, source TEXT, source_id TEXT, button_id TEXT, created_at TEXT, deleted_at TEXT);
CREATE UNIQUE INDEX workouts_source_id ON workouts(source, source_id) WHERE source_id IS NOT NULL;
CREATE INDEX workouts_date ON workouts(record_date) WHERE deleted_at IS NULL;
CREATE TABLE weights(id TEXT PRIMARY KEY NOT NULL, record_date TEXT, kg REAL, source TEXT, source_id TEXT, created_at TEXT, deleted_at TEXT);
CREATE UNIQUE INDEX weights_source_id ON weights(source, source_id) WHERE source_id IS NOT NULL;
CREATE INDEX weights_date ON weights(record_date, created_at) WHERE deleted_at IS NULL;
`, `
CREATE TABLE turns (
 id TEXT PRIMARY KEY NOT NULL CHECK(id<>''),
 client_id TEXT NOT NULL UNIQUE CHECK(client_id<>''),
 request_hash TEXT NOT NULL CHECK(request_hash<>''),
 state TEXT NOT NULL CHECK(state IN ('accepted','committed','failed')),
 backend TEXT NOT NULL CHECK(backend<>''),
 profile TEXT NOT NULL CHECK(profile<>''),
 accepted_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 metadata BLOB NOT NULL CHECK(json_valid(metadata)),
 failure BLOB CHECK(failure IS NULL OR json_valid(failure))
);
CREATE INDEX turns_state ON turns(state,accepted_at,id);
CREATE TABLE turn_receipts (
 turn_id TEXT PRIMARY KEY NOT NULL REFERENCES turns(id),
 outcome BLOB NOT NULL CHECK(json_valid(outcome)),
 committed_at TEXT NOT NULL,
 projected_at TEXT
);
CREATE TABLE plans (
 id TEXT PRIMARY KEY NOT NULL CHECK(id<>''),
 version TEXT NOT NULL CHECK(version<>''),
 label TEXT NOT NULL,
 items BLOB NOT NULL CHECK(json_valid(items) AND json_type(items)='array'),
 metadata BLOB NOT NULL CHECK(json_valid(metadata)),
 consumable INTEGER NOT NULL CHECK(consumable IN (0,1)),
 created_at TEXT NOT NULL,
 consumed_at TEXT,
 consumed_by TEXT REFERENCES turns(id)
);
CREATE TABLE metric_registry (
 id TEXT PRIMARY KEY NOT NULL CHECK(id<>''),
 unit TEXT NOT NULL CHECK(unit<>''),
 describe TEXT NOT NULL CHECK(describe<>''),
 first_seen TEXT NOT NULL
);
`}

func (s *Store) migrate(ctx context.Context, consumerSchema bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > len(migrations) {
		return fmt.Errorf("sqlstore: unsupported schema version %d", version)
	}
	target := 6
	if consumerSchema {
		target = len(migrations)
	}
	for i := version; i < target; i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("sqlstore: migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
