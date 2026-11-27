package accounts

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scanPrivateValues checks all columns, including blobs and numeric identities.
func scanPrivateValues(t *testing.T, s *Store, forbidden ...string) {
	t.Helper()
	rows, err := s.read.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, table := range tables {
		switch table {
		case "telegram_modes", "accounts", "tokens", "link_codes", "telegram_links", "apple_revocations",
			"usage", "sqlite_sequence", "invites", "admin_requests", "telegram_commands",
			"telegram_link_versions", "admissions", "confirmation_admissions", "telegram_account_users",
			"account_lifecycle", "lifecycle_owner", "fuel_admin_imports", "fuel_admissions":
		default:
			t.Fatalf("unreviewed table in deletion scan: %s", table)
		}
		rows, err := s.read.Query(`SELECT * FROM "` + strings.ReplaceAll(table, `"`, `""`) + `"`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, pointers := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			for i, value := range values {
				text := fmt.Sprint(value)
				if blob, ok := value.([]byte); ok {
					text = string(blob) + " " + hex.EncodeToString(blob)
				}
				for _, secret := range forbidden {
					if strings.Contains(text, secret) {
						t.Errorf("private value remains in %s.%s", table, columns[i])
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
}

func TestMinimisationCleanup(t *testing.T) {
	for _, point := range []string{"complete", "marked", "closed", "removed", "commit failure", "legacy cleanup", "unlinked"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			const sub, email = "private-apple-subject-273641", "private-273641@example.test"
			const telegramID int64 = 876543219
			codes, err := s.CreateInvites(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.SignInAppleWithInvite(ctx, sub, email, codes[0])
			if err != nil {
				t.Fatal(err)
			}
			other := testAccount(t, s)
			_, otherToken := testToken(t, s, other.ID)
			_, token := testToken(t, s, a.ID)
			// Seed historical values as an older binary could have stored them.
			execSQL(t, s, "UPDATE accounts SET email = ? WHERE id = ?", email, a.ID)
			link := testCode(t, s, a.ID, PurposeTelegram)
			if result, err := l.ExecuteTelegramCommand(ctx, 12, telegramID, "start", link, "", ""); err != nil || result != "linked" {
				t.Fatal(result, err)
			}
			id, version, err := s.LinkVersion(ctx, telegramID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.ExecuteTelegramCommand(ctx, 14, telegramID, "goals", "", id, version); err != nil {
				t.Fatal(err)
			}
			if point == "unlinked" {
				id, version, err := s.LinkVersion(ctx, telegramID)
				if err != nil {
					t.Fatal(err)
				}
				if result, err := l.ExecuteTelegramCommand(ctx, 13, telegramID, "unlink", "", id, version); err != nil || result != "unlinked" {
					t.Fatal(result, err)
				}
			}
			testCode(t, s, a.ID, PurposeWeb)
			execSQL(t, s, "INSERT INTO usage VALUES (?, '2026-11-25', 2, 1)", a.ID)
			execSQL(t, s, "INSERT INTO admissions VALUES (?, ?, ?, '2026-11-25', ?)", a.ID, sub, email, stamp(testNow))
			execSQL(t, s, "INSERT INTO confirmation_admissions VALUES (?, ?, ?)", a.ID, sub, email)
			execSQL(t, s, "INSERT INTO admin_requests(kind, account_id, argument, created_at, done_at) VALUES ('bind_apple', ?, ?, ?, ?)", a.ID, sub, stamp(testNow), stamp(testNow))
			dir, err := AccountDir(filepath.Dir(s.path), a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "food"), []byte(sub), 0600); err != nil {
				t.Fatal(err)
			}
			cleanup, err := l.Delete(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			execSQL(t, s, "UPDATE apple_revocations SET last_error = ? WHERE account_id = ?", sub, a.ID)
			if _, err := s.SignInApple(ctx, sub, email); err != ErrInactive {
				t.Fatalf("pending deletion allowed signup: %v", err)
			}
			remove := func(context.Context) error { return os.RemoveAll(dir) }
			closeService := func(context.Context) error { return nil }
			if point != "marked" && point != "legacy cleanup" {
				if err := cleanup.Drain(ctx); err != nil {
					t.Fatal(err)
				}
				if err := cleanup.Close(ctx, closeService); err != nil {
					t.Fatal(err)
				}
				if point != "closed" {
					if err := cleanup.Remove(ctx, remove); err != nil {
						t.Fatal(err)
					}
				}
			}
			if point == "commit failure" {
				execSQL(t, s, `CREATE TRIGGER fail_cleanup BEFORE UPDATE OF apple_sub ON accounts BEGIN SELECT RAISE(ABORT, 'crash'); END`)
				if err := cleanup.Done(ctx); err == nil {
					t.Fatal("purge committed despite injected failure")
				}
				if countSQL(t, s, "SELECT count(*) FROM tokens WHERE account_id = ?", a.ID) != 1 {
					t.Fatal("failed completion partially erased tokens")
				}
				execSQL(t, s, "DROP TRIGGER fail_cleanup")
			}
			if point == "complete" || point == "unlinked" {
				if err := cleanup.Done(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				var kept string
				if err := s.read.QueryRow("SELECT apple_sub FROM accounts WHERE id = ?", a.ID).Scan(&kept); err != nil || kept != sub {
					t.Fatal("identity erased before completion", err)
				}
				if state, err := l.State(ctx, a.ID); err != nil || !state.CleanupPending {
					t.Fatal("lost cleanup obligation", state, err)
				}
				if err := l.owner.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				s = reopened
				l = testLifecycle(t, s, time.Second)
				pending, err := l.PendingCleanups(ctx)
				if err != nil || len(pending) != 1 {
					t.Fatal(pending, err)
				}
				cleanup = pending[0]
				if point == "legacy cleanup" {
					err = l.Cleanup(ctx, a.ID, remove)
				} else if err = cleanup.Drain(ctx); err == nil {
					if err = cleanup.Close(ctx, closeService); err == nil {
						if err = cleanup.Remove(ctx, remove); err == nil {
							err = cleanup.Done(ctx)
						}
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("account files remain", err)
			}
			scanPrivateValues(t, s, sub, email, string(secretHash(token)), hex.EncodeToString(secretHash(token)), fmt.Sprint(telegramID))
			var created, storedEmail, hash, deleted string
			var storedSub sql.NullString
			if err := s.read.QueryRow("SELECT created_at, email, apple_sub, apple_sub_hash, deleted_at FROM accounts WHERE id = ?", a.ID).Scan(&created, &storedEmail, &storedSub, &hash, &deleted); err != nil {
				t.Fatal(err)
			}
			if created != "" || storedEmail != "" || storedSub.Valid || hash != subjectHash(sub) || deleted != stamp(testNow) {
				t.Fatal("unexpected tombstone contents")
			}
			if state, err := l.State(ctx, a.ID); err != nil || state.CleanupPending || state.Status != StatusDeleted || state.Generation != 2 {
				t.Fatal(state, err)
			}
			if _, err := s.GetAccount(ctx, a.ID); err != ErrNotFound {
				t.Fatal("tombstone returned as an account", err)
			}
			if list, err := s.ListAccounts(ctx); err != nil || len(list) != 1 || list[0].ID != other.ID {
				t.Fatal(list, err)
			}
			if _, _, _, err := s.Resolve(ctx, otherToken); err != nil {
				t.Fatal("other account changed", err)
			}
			if _, err := s.Submit(ctx, AdminBindApple, a.ID, sub); err != ErrInactive {
				t.Fatal("admin request recreated personal data", err)
			}
			if _, err := s.SignInAppleWithInvite(ctx, sub, email, codes[0]); err != ErrInvite {
				t.Fatal("used invite was reusable", err)
			}
			fresh, err := s.SignInApple(ctx, sub, email)
			if err != nil || fresh.ID == a.ID || fresh.Email != "" {
				t.Fatal(fresh, err)
			}
			if countSQL(t, s, "SELECT count(*) FROM usage WHERE account_id = ?", fresh.ID) != 0 {
				t.Fatal("new signup inherited usage")
			}
		})
	}
}

func TestMinimisationEmailMigration(t *testing.T) {
	for _, status := range []string{StatusActive, StatusDisabled, StatusDeleted} {
		t.Run(status, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			execSQL(t, s, "UPDATE accounts SET email = 'old-private@example.test', status = ? WHERE id = ?", status, a.ID)
			execSQL(t, s, "INSERT INTO account_lifecycle(account_id, generation, cleanup_pending) VALUES (?, 9, 0)", a.ID)
			execSQL(t, s, "INSERT INTO telegram_commands VALUES (17, 987654321, 'unlink', 'unlinked', ?)", stamp(testNow))
			execSQL(t, s, "INSERT INTO telegram_link_versions VALUES (987654321, ?)", stamp(testNow))
			execSQL(t, s, "INSERT INTO apple_revocations(id, account_id, created_at) VALUES (42, ?, ?)", a.ID, stamp(testNow))
			execSQL(t, s, "INSERT INTO admin_requests(id, kind, account_id, argument, created_at) VALUES (43, 'delete', ?, '', ?)", a.ID, stamp(testNow))
			execSQL(t, s, "ALTER TABLE accounts DROP COLUMN deleted_at")
			execSQL(t, s, "ALTER TABLE accounts DROP COLUMN apple_sub_hash")
			execSQL(t, s, "PRAGMA user_version = 1")
			if err := l.owner.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer upgraded.Close()
			scanPrivateValues(t, upgraded, "old-private@example.test", "987654321")
			if countSQL(t, upgraded, "SELECT count(*) FROM apple_revocations WHERE id = 42") != 1 || countSQL(t, upgraded, "SELECT count(*) FROM admin_requests WHERE id = 43") != 1 {
				t.Fatal("migration lost pending work")
			}
			if got := countSQL(t, upgraded, "SELECT count(*) FROM accounts WHERE email = ''"); got != 1 {
				t.Fatal("email not blanked", got)
			}
			if status == StatusDeleted {
				pending, err := testLifecycle(t, upgraded, time.Second).PendingCleanups(context.Background())
				if err != nil || len(pending) != 1 {
					t.Fatal("old deletion not queued for cleanup", pending, err)
				}
			}
		})
	}
}

func TestMinimisationEmailIgnored(t *testing.T) {
	for _, kind := range []string{"create", "apple", "invite"} {
		t.Run(kind, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			const email = "never-stored@example.test"
			var a Account
			var err error
			switch kind {
			case "create":
				a, err = s.CreateAccount(ctx, email)
			case "apple":
				a, err = s.SignInApple(ctx, "identity", email)
			case "invite":
				codes, e := s.CreateInvites(ctx, 1)
				if e != nil {
					t.Fatal(e)
				}
				a, err = s.SignInAppleWithInvite(ctx, "identity", email, codes[0])
			}
			if err != nil || a.Email != "" {
				t.Fatal(a, err)
			}
			encoded, err := json.Marshal(a)
			if err != nil || bytes.Contains(bytes.ToLower(encoded), []byte("email")) {
				t.Fatal("email field exposed", string(encoded), err)
			}
			scanPrivateValues(t, s, email)
		})
	}
}

func TestMinimisationAppleRetry(t *testing.T) {
	identityKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secretKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tokenSub := range []string{"original-subject", "different-subject", ""} {
		t.Run(tokenSub, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			l := testLifecycle(t, s, time.Second)
			a, err := s.SignInApple(ctx, "original-subject", "")
			if err != nil {
				t.Fatal(err)
			}
			cleanup, err := l.Delete(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Cleanup(ctx, a.ID, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			identity := signIdentity(t, identityKey, map[string]any{"alg": "RS256", "kid": "known"}, map[string]any{
				"iss": appleIssuer, "aud": "fuel.app", "sub": tokenSub, "iat": testNow.Unix(), "exp": testNow.Add(time.Hour).Unix(),
			})
			revokes := 0
			client := &AppleClient{
				TeamID: "team", KeyID: "key", ClientID: "fuel.app", PrivateKey: secretKey,
				Now:  func() time.Time { return testNow },
				Keys: keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &identityKey.PublicKey, nil }),
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/auth/token" {
						return response(200, fmt.Sprintf(`{"refresh_token":"private-refresh", "id_token":%q}`, identity)), nil
					}
					revokes++
					return response(200, ""), nil
				}),
			}
			err = s.RetryAppleRevocation(ctx, cleanup.AppleRevocationID, "fresh-code", client)
			want := 0
			if tokenSub == "original-subject" {
				want = 1
				if err != nil {
					t.Fatal(err)
				}
			} else if err != ErrAppleIdentity {
				t.Fatal("mismatch accepted", err)
			}
			if revokes != want || countSQL(t, s, "SELECT count(*) FROM apple_revocations") != 1-want {
				t.Fatal("incorrect revocation obligation", revokes)
			}
			var hash string
			if err := s.read.QueryRow("SELECT apple_sub_hash FROM accounts WHERE id = ?", a.ID).Scan(&hash); err != nil || hash != subjectHash("original-subject") {
				t.Fatal("hash changed after revocation", hash, err)
			}
			scanPrivateValues(t, s, "original-subject", "private-refresh", "fresh-code")
		})
	}
}

func TestMinimisationRevokerAdapter(t *testing.T) {
	for _, tc := range []struct {
		sub, expected string
		client        bool
		ok            bool
	}{
		{"subject", "subject", true, true},
		{"subject", "other", true, false},
		{"", "", true, false},
		{"subject", "subject", false, false},
	} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			calls := 0
			var client AppleRevoker
			if tc.client {
				client = revokerFunc(func(context.Context, string) error { calls++; return nil })
			}
			adapter := WithRevocationSubject(client, tc.sub).(HashedSubjectAppleRevoker)
			err := adapter.RevokeForSubjectHash(context.Background(), "fresh", subjectHash(tc.expected))
			if (err == nil) != tc.ok || (calls == 1) != tc.ok {
				t.Fatal(err, calls)
			}
		})
	}
}

func TestMinimisationTelegramOwnership(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprint(moved), func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a, b := testAccount(t, s), testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := l.ExecuteTelegramCommand(ctx, 1, 123456789, "start", code, "", ""); err != nil {
				t.Fatal(err)
			}
			if moved {
				code = testCode(t, s, b.ID, PurposeTelegram)
				if _, err := l.ExecuteTelegramCommand(ctx, 2, 123456789, "start", code, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := l.Delete(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
			if err := l.Cleanup(ctx, a.ID, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if moved {
				if id, _, err := s.LinkVersion(ctx, 123456789); err != nil || id != b.ID {
					t.Fatal("other account link changed", id, err)
				}
				if countSQL(t, s, "SELECT count(*) FROM telegram_commands WHERE update_id = 2") != 1 {
					t.Fatal("other account receipt erased")
				}
			} else {
				scanPrivateValues(t, s, "123456789")
			}
		})
	}
}

func TestMinimisationQueueIDs(t *testing.T) {
	for _, table := range []string{"apple_revocations", "admin_requests"} {
		t.Run(table, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			insert := "INSERT INTO apple_revocations(account_id, created_at) VALUES (?, ?)"
			if table == "admin_requests" {
				insert = "INSERT INTO admin_requests(account_id, created_at, kind, argument) VALUES (?, ?, 'delete', '')"
			}
			res, err := s.db.Exec(insert, a.ID, stamp(testNow))
			if err != nil {
				t.Fatal(err)
			}
			oldID, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			execSQL(t, s, "DELETE FROM "+table)
			res, err = s.db.Exec(insert, a.ID, stamp(testNow))
			if err != nil {
				t.Fatal(err)
			}
			newID, err := res.LastInsertId()
			if err != nil || newID <= oldID {
				t.Fatal("purged queue ID reused", oldID, newID, err)
			}
		})
	}
}
