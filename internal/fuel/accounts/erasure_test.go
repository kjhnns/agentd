package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func scanRawPrivateValues(t *testing.T, path string, forbidden ...[]byte) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(path + suffix)
		if suffix == "-wal" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for i, secret := range forbidden {
			if bytes.Contains(raw, secret) {
				t.Errorf("private value %d remains in raw file %s", i, path+suffix)
			}
		}
	}
}

func TestErasureImportedAndUpgraded(t *testing.T) {
	for _, mode := range []string{"import", "schema2", "schema2 completed deletion"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			const id = "ac_12345678901234567890"
			const source = "/private/old-owner/import-source-273641"
			const sub = "private-apple-subject-273641"
			const telegramID int64 = 0x123456789abc
			if err := s.ImportLegacyAccount(ctx, id, source); err != nil {
				t.Fatal(err)
			}
			if err := l.BindAppleSub(ctx, id, sub); err != nil {
				t.Fatal(err)
			}
			_, token := testToken(t, s, id)
			code := testCode(t, s, id, PurposeTelegram)
			if _, err := l.ExecuteTelegramCommand(ctx, 1, telegramID, "start", code, "", ""); err != nil {
				t.Fatal(err)
			}
			other := testAccount(t, s)
			execSQL(t, s, "INSERT INTO admissions VALUES (?, 'private-client', 'private-request', '2026-11-25', ?)", id, stamp(testNow))
			if mode != "import" {
				// Recreate the path-bearing import and old admission schema.
				execSQL(t, s, "DROP TABLE fuel_admin_imports; CREATE TABLE fuel_admin_imports(source TEXT PRIMARY KEY, account_id TEXT NOT NULL UNIQUE)")
				execSQL(t, s, "INSERT INTO fuel_admin_imports VALUES (?, ?)", source, id)
				execSQL(t, s, `CREATE TABLE fuel_admissions(account_id TEXT, client_id TEXT, request_hash TEXT, day TEXT, created_at TEXT, PRIMARY KEY(account_id, client_id))`)
				execSQL(t, s, "INSERT INTO fuel_admissions VALUES (?, 'old-client-private', 'old-hash-private', '2026-11-25', ?)", id, stamp(testNow))
				execSQL(t, s, "INSERT INTO fuel_admissions VALUES (?, 'other-client', 'other-hash', '2026-11-25', ?)", other.ID, stamp(testNow))
				execSQL(t, s, "PRAGMA user_version = 2")
				if mode == "schema2 completed deletion" {
					if _, err := l.Delete(ctx, id); err != nil {
						t.Fatal(err)
					}
					execSQL(t, s, "UPDATE account_lifecycle SET cleanup_pending = 0 WHERE account_id = ?", id)
				}
			}
			if err := truncateWAL(ctx, s.db); err != nil {
				t.Fatal(err)
			}
			// Prove the raw scan can see identities in the main file.
			raw, err := os.ReadFile(s.path)
			if err != nil {
				t.Fatal(err)
			}
			// SQLite uses a six-byte integer value and a varint row ID here.
			needles := [][]byte{[]byte(sub), secretHash(token),
				{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc},
				{0x84, 0xc6, 0xc5, 0xb3, 0xe2, 0xb5, 0x3c}}
			if mode != "import" {
				needles = append(needles, []byte(source))
			}
			for i, needle := range needles {
				if !bytes.Contains(raw, needle) {
					t.Fatalf("raw main-file control missing identity %d", i)
				}
			}
			// Put older copies of sensitive pages in WAL as well.
			execSQL(t, s, "UPDATE tokens SET name = 'changed device' WHERE account_id = ?", id)
			execSQL(t, s, "UPDATE accounts SET email = 'historical-email' WHERE id = ?", id)
			raw, err = os.ReadFile(s.path + "-wal")
			if err != nil || !bytes.Contains(raw, []byte(sub)) || !bytes.Contains(raw, secretHash(token)) {
				t.Fatal("raw WAL control missing identities", err)
			}
			if mode != "import" {
				l.owner.Close()
				s.Close()
				s, err = Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				l = testLifecycle(t, s, time.Second)
				if mode == "schema2 completed deletion" {
					pending, err := l.PendingCleanups(ctx)
					if err != nil || len(pending) != 1 {
						t.Fatal("upgrade did not requeue old deletion", pending, err)
					}
				}
			}
			if mode != "schema2 completed deletion" {
				if _, err := l.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.Cleanup(ctx, id, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			forbidden := []string{sub, source, string(secretHash(token)), hex.EncodeToString(secretHash(token)), fmt.Sprint(telegramID), "private-client", "private-request", "old-client-private", "old-hash-private", "historical-email"}
			scanPrivateValues(t, s, forbidden...)
			for _, value := range forbidden {
				needles = append(needles, []byte(value))
			}
			scanRawPrivateValues(t, s.path, needles...)
			if countSQL(t, s, "SELECT count(*) FROM fuel_admin_imports WHERE source_hash = ? AND account_id = ?", subjectHash(source), id) != 1 {
				t.Fatal("lost import fence")
			}
			if err := s.ImportLegacyAccount(ctx, id, source); err != ErrInactive {
				t.Fatal("import resurrected deleted account", err)
			}
			if mode != "import" && countSQL(t, s, "SELECT count(*) FROM fuel_admissions WHERE account_id = ?", other.ID) != 1 {
				t.Fatal("lost other account's admission")
			}
			l.owner.Close()
			s.Close()
			reopened, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			scanPrivateValues(t, reopened, forbidden...)
			scanRawPrivateValues(t, reopened.path, needles...)
		})
	}
}

func TestErasureCheckpointRetry(t *testing.T) {
	for _, recovery := range []string{"retry", "reopen"} {
		t.Run(recovery, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a, err := s.SignInApple(ctx, "checkpoint-held-private-subject", "")
			if err != nil {
				t.Fatal(err)
			}
			execSQL(t, s, "PRAGMA busy_timeout = 1")
			reader, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Rollback()
			var count int
			if err := reader.QueryRow("SELECT count(*) FROM accounts").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Delete(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
			remove := func(context.Context) error { return nil }
			if err := l.Cleanup(ctx, a.ID, remove); err == nil {
				t.Fatal("reported completion with a pinned WAL")
			}
			if state, err := l.State(ctx, a.ID); err != nil || !state.CleanupPending {
				t.Fatal("lost retry obligation", state, err)
			}
			reader.Rollback()
			if recovery == "reopen" {
				l.owner.Close()
				s.Close()
				s, err = Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				l = testLifecycle(t, s, time.Second)
			}
			if err := l.Cleanup(ctx, a.ID, remove); err != nil {
				t.Fatal(err)
			}
			scanRawPrivateValues(t, s.path, []byte(a.AppleSub))
		})
	}
}

func TestErasureHistoricalPagesMigration(t *testing.T) {
	for _, point := range []string{"before vacuum", "after vacuum before marker", "after marker"} {
		t.Run(point, func(t *testing.T) {
			s := testStore(t)
			const secret = "old-deleted-private-subject-361792"
			execSQL(t, s, "PRAGMA secure_delete = OFF")
			execSQL(t, s, "CREATE TABLE historical_private(value TEXT)")
			for i := 0; i < 100; i++ {
				execSQL(t, s, "INSERT INTO historical_private VALUES (?)", strings.Repeat(secret, 30))
			}
			execSQL(t, s, "DROP TABLE historical_private; PRAGMA user_version = 2")
			if err := truncateWAL(context.Background(), s.db); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(s.path)
			if err != nil || !bytes.Contains(raw, []byte(secret)) {
				t.Fatal("historical free-page control missing", err)
			}
			if point != "before vacuum" {
				execSQL(t, s, "PRAGMA secure_delete = ON; VACUUM")
				if point == "after marker" {
					if err := truncateWAL(context.Background(), s.db); err != nil {
						t.Fatal(err)
					}
					execSQL(t, s, "PRAGMA user_version = 3")
				}
			}
			// Keep the old handle open so closing it cannot scrub WAL for us.
			old := s
			defer old.Close()
			s, err = Open(old.path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if countSQL(t, s, "PRAGMA user_version") != 3 {
				t.Fatal("migration did not finish")
			}
			scanRawPrivateValues(t, s.path, []byte(secret))
			version := countSQL(t, s, "PRAGMA schema_version")
			next, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			if countSQL(t, next, "PRAGMA schema_version") != version {
				t.Fatal("completed migration rebuilt the database again")
			}
		})
	}
}

func TestErasureCost1000Accounts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("ac_%020x", i)
		if err := insertAccount(ctx, tx, Account{ID: id, CreatedAt: testNow, Status: StatusActive, AppleSub: fmt.Sprintf("subject-%d", i)}); err != nil {
			t.Fatal(err)
		}
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{"INSERT INTO tokens(id, account_id, name, kind, scope, hash, created_at) VALUES (?, ?, 'phone', 'app', 'full', ?, ?)", []any{fmt.Sprint(i), id, secretHash(fmt.Sprint(i)), stamp(testNow)}},
			{"INSERT INTO usage VALUES (?, '2026-11-25', 10, 2)", []any{id}},
			{"INSERT INTO admissions VALUES (?, 'client', 'request', '2026-11-25', ?)", []any{id, stamp(testNow)}},
			{"INSERT INTO telegram_links VALUES (?, ?, ?)", []any{1000000 + i, id, stamp(testNow)}},
		} {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"checkpoint", "vacuum"} {
		t.Run(operation, func(t *testing.T) {
			start := time.Now()
			var err error
			if operation == "checkpoint" {
				err = truncateWAL(ctx, s.db)
			} else {
				_, err = s.db.ExecContext(ctx, "VACUUM")
			}
			elapsed := time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(s.path)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("1000 accounts, one token/usage/admission/Telegram link each: %s=%s, database=%d bytes", operation, elapsed, info.Size())
		})
	}
}

func TestErasureMigrationCheckpointRetry(t *testing.T) {
	for _, retry := range []string{"same handle", "reopen"} {
		t.Run(retry, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			execSQL(t, s, "PRAGMA user_version = 2; PRAGMA busy_timeout = 1")
			reader, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Rollback()
			var count int
			if err := reader.QueryRow("SELECT count(*) FROM accounts").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if err := s.migrate(ctx); err == nil {
				t.Fatal("migration succeeded with pinned WAL")
			}
			if countSQL(t, s, "PRAGMA user_version") != 2 {
				t.Fatal("migration marked complete before physical scrub")
			}
			reader.Rollback()
			if retry == "same handle" {
				if err := s.migrate(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				s.Close()
				s, err = Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			if countSQL(t, s, "PRAGMA user_version") != 3 {
				t.Fatal("migration retry did not finish")
			}
		})
	}
}

func TestErasureCompletionMarkerRetry(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprint(reopen), func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a, err := s.SignInApple(ctx, "completion-marker-private-subject", "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.Delete(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
			execSQL(t, s, `CREATE TRIGGER fail_completion BEFORE UPDATE OF cleanup_pending ON account_lifecycle WHEN NEW.cleanup_pending = 0 BEGIN SELECT RAISE(ABORT, 'crash'); END`)
			remove := func(context.Context) error { return nil }
			if err := l.Cleanup(ctx, a.ID, remove); err == nil {
				t.Fatal("completion marker failure ignored")
			}
			if state, err := l.State(ctx, a.ID); err != nil || !state.CleanupPending {
				t.Fatal("lost cleanup obligation", state, err)
			}
			scanRawPrivateValues(t, s.path, []byte(a.AppleSub))
			execSQL(t, s, "DROP TRIGGER fail_completion")
			if reopen {
				l.owner.Close()
				s.Close()
				s, err = Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				l = testLifecycle(t, s, time.Second)
			}
			if err := l.Cleanup(ctx, a.ID, remove); err != nil {
				t.Fatal(err)
			}
			if state, err := l.State(ctx, a.ID); err != nil || state.CleanupPending {
				t.Fatal("cleanup retry did not finish", state, err)
			}
			scanRawPrivateValues(t, s.path, []byte(a.AppleSub))
		})
	}
}
