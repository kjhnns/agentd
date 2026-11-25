package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "private", "accounts.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return testNow }
	t.Cleanup(func() { s.Close() })
	return s
}

func testAccount(t *testing.T, s *Store) Account {
	t.Helper()
	a, err := s.CreateAccount(context.Background(), "owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func testToken(t *testing.T, s *Store, accountID string) (Token, string) {
	t.Helper()
	token, plain, err := s.CreateToken(context.Background(), accountID, "phone", KindApp, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	return token, plain
}

func testCode(t *testing.T, s *Store, accountID, purpose string) string {
	t.Helper()
	code, err := s.CreateLinkCode(context.Background(), accountID, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func execSQL(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func countSQL(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOpen(t *testing.T) {
	for _, path := range []string{"", ":memory:"} {
		t.Run("invalid_"+path, func(t *testing.T) {
			if _, err := Open(path); err != ErrInvalid {
				t.Fatalf("Open: %v", err)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "with ? and #", "accounts.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := testAccount(t, s)
	for _, tc := range []struct {
		pragma string
		want   string
	}{{"journal_mode", "wal"}, {"foreign_keys", "1"}, {"user_version", "3"}, {"secure_delete", "1"}} {
		t.Run(tc.pragma, func(t *testing.T) {
			var got string
			if err := s.db.QueryRow("PRAGMA " + tc.pragma).Scan(&got); err != nil || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
	for _, tc := range []struct {
		path string
		mode os.FileMode
	}{{path, 0600}, {filepath.Dir(path), 0700}} {
		info, err := os.Stat(tc.path)
		if err != nil || info.Mode().Perm() != tc.mode {
			t.Fatalf("permissions: %v, %v", info, err)
		}
	}
	// A replacement connection must keep its pragmas.
	s.db.SetMaxIdleConns(0)
	for _, pragma := range []string{"foreign_keys", "secure_delete"} {
		if got := countSQL(t, s, "PRAGMA "+pragma); got != 1 {
			t.Fatalf("replacement %s = %d", pragma, got)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetAccount(context.Background(), a.ID)
	if err != nil || got != a {
		t.Fatalf("reopen = %+v, %v", got, err)
	}
	execSQL(t, s, "PRAGMA user_version = 100")
	if _, err := Open(path); err == nil {
		t.Fatal("accepted newer schema")
	}
}

func TestSchemaConstraints(t *testing.T) {
	s := testStore(t)
	a := testAccount(t, s)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"account id", "INSERT INTO accounts(id, created_at, status) VALUES ('../bad', '', 'active')", nil},
		{"account status", "UPDATE accounts SET status = 'unknown' WHERE id = ?", []any{a.ID}},
		{"empty subject", "UPDATE accounts SET apple_sub = '' WHERE id = ?", []any{a.ID}},
		{"token kind", "INSERT INTO tokens VALUES ('t', ?, '', 'bad', 'full', zeroblob(32), '', NULL, NULL)", []any{a.ID}},
		{"token scope", "INSERT INTO tokens VALUES ('t', ?, '', 'app', 'bad', zeroblob(32), '', NULL, NULL)", []any{a.ID}},
		{"token hash", "INSERT INTO tokens VALUES ('t', ?, '', 'app', 'full', 'plain', '', NULL, NULL)", []any{a.ID}},
		{"token foreign key", "INSERT INTO tokens VALUES ('t', 'missing', '', 'app', 'full', zeroblob(32), '', NULL, NULL)", nil},
		{"code purpose", "INSERT INTO link_codes VALUES (zeroblob(32), ?, 'bad', '', '', NULL)", []any{a.ID}},
		{"code foreign key", "INSERT INTO link_codes VALUES (zeroblob(32), 'missing', 'web', '', '', NULL)", nil},
		{"telegram foreign key", "INSERT INTO telegram_links VALUES (1, 'missing', '')", nil},
		{"revocation foreign key", "INSERT INTO apple_revocations(account_id, created_at) VALUES ('missing', '')", nil},
		{"usage foreign key", "INSERT INTO usage VALUES ('missing', '', 1, 0)", nil},
		{"usage negative", "INSERT INTO usage VALUES (?, '', -1, 0)", []any{a.ID}},
		{"usage photo excess", "INSERT INTO usage VALUES (?, '', 0, 1)", []any{a.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.db.Exec(tc.query, tc.args...); err == nil {
				t.Fatal("constraint did not reject row")
			}
		})
	}
}

func TestAccountDir(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"ac_0123456789abcdef0123", true}, {"ac_00000000000000000000", true},
		{"", false}, {"ac_0123456789ABCDEF0123", false}, {"ac_0123456789abcdef012", false},
		{"ac_0123456789abcdef01234", false}, {"ac_0123456789abcdef012g", false},
		{"../ac_0123456789abcdef0123", false}, {"ac_0123456789abcdef0123/..", false},
		{"ac_0123456789abcdef0123\n", false}, {"/etc/passwd", false},
	} {
		t.Run(fmt.Sprintf("%q", tc.id), func(t *testing.T) {
			got, err := AccountDir("root", tc.id)
			if (err == nil) != tc.ok || (tc.ok && got != filepath.Join("root", "accounts", tc.id)) || (!tc.ok && got != "") {
				t.Fatalf("AccountDir = %q, %v", got, err)
			}
		})
	}
}

func TestAccountsAndAppleBinding(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	testLifecycle(t, s, time.Second)
	owner := testAccount(t, s)
	a, err := s.SignInApple(ctx, "sub-one", owner.Email)
	if err != nil || a.ID == owner.ID || a.AppleSub != "sub-one" || a.Status != StatusActive || !accountIDPattern.MatchString(a.ID) || !a.CreatedAt.Equal(testNow) {
		t.Fatalf("new sign-in = %+v, %v", a, err)
	}
	repeat, err := s.SignInApple(ctx, "sub-one", "different@example.test")
	if err != nil || repeat != a {
		t.Fatalf("repeat sign-in = %+v, %v", repeat, err)
	}
	for _, tc := range []struct {
		name, id, sub string
		want          error
	}{
		{"empty", owner.ID, "", ErrInvalid}, {"missing account", "missing", "owner", ErrNotFound},
		{"sub bound", owner.ID, "sub-one", ErrConflict}, {"bind owner", owner.ID, "owner", nil},
		{"same binding", owner.ID, "owner", ErrConflict}, {"account bound", owner.ID, "other", ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := testControls(t, s).BindAppleSub(ctx, tc.id, tc.sub); err != tc.want {
				t.Fatalf("BindAppleSub = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := s.SignInApple(ctx, "", ""); err != ErrInvalid {
		t.Fatalf("empty sub: %v", err)
	}
	for _, status := range []string{StatusDisabled, StatusDeleted} {
		t.Run(status, func(t *testing.T) {
			var err error
			if status == StatusDisabled {
				err = testControls(t, s).Disable(ctx, a.ID)
			} else {
				err = testControls(t, s).Delete(ctx, a.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.SignInApple(ctx, a.AppleSub, a.Email); err != ErrInactive {
				t.Fatalf("inactive sign-in: %v", err)
			}
		})
	}
	all, err := s.ListAccounts(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("accounts = %+v, %v", all, err)
	}
	unbound := testAccount(t, s)
	if err := testControls(t, s).Delete(ctx, unbound.ID); err != nil {
		t.Fatal(err)
	}
	if err := testControls(t, s).BindAppleSub(ctx, unbound.ID, "deleted"); err != ErrInactive {
		t.Fatalf("bound deleted account: %v", err)
	}
}

func TestTokenKindsScopesAndHashes(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := testAccount(t, s)
	seen := map[string]bool{}
	for _, kind := range []string{KindApp, KindAPI, KindWeb, "bad", ""} {
		for _, scope := range []string{ScopeRead, ScopeFull, "bad", ""} {
			t.Run(kind+"/"+scope, func(t *testing.T) {
				token, plain, err := s.CreateToken(ctx, a.ID, "named", kind, scope)
				valid := validTokenOptions(kind, scope)
				if !valid {
					if err != ErrInvalid || plain != "" || token.ID != "" {
						t.Fatalf("invalid create = %+v, %q, %v", token, plain, err)
					}
					return
				}
				if err != nil || !regexp.MustCompile(`^fuel_[0-9a-f]{40}$`).MatchString(plain) || seen[plain] {
					t.Fatalf("create = %+v, %q, %v", token, plain, err)
				}
				seen[plain] = true
				var hash []byte
				if err := s.db.QueryRow("SELECT hash FROM tokens WHERE id = ?", token.ID).Scan(&hash); err != nil {
					t.Fatal(err)
				}
				want := sha256.Sum256([]byte(plain))
				if string(hash) != string(want[:]) || token.LastUsedAt != nil || token.RevokedAt != nil || token.Name != "named" {
					t.Fatalf("metadata or hash = %+v %x", token, hash)
				}
				got, gotScope, gotID, err := s.Resolve(ctx, plain)
				if err != nil || got != a || gotScope != scope || gotID != token.ID {
					t.Fatalf("resolve = %+v, %q, %q, %v", got, gotScope, gotID, err)
				}
			})
		}
	}
	if got := countSQL(t, s, "SELECT count(*) FROM tokens"); got != 6 {
		t.Fatalf("token count = %d", got)
	}
}

func TestResolveFailures(t *testing.T) {
	for _, name := range []string{"empty", "unknown", "revoked", "disabled", "deleted", "cancelled", "closed"} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			a := testAccount(t, s)
			token, plain := testToken(t, s, a.ID)
			var err error
			switch name {
			case "empty":
				plain = ""
			case "unknown":
				plain += "x"
			case "revoked":
				err = s.RevokeToken(ctx, a.ID, token.ID)
			case "disabled":
				err = testControls(t, s).Disable(ctx, a.ID)
			case "deleted":
				err = testControls(t, s).Delete(ctx, a.ID)
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "closed":
				err = s.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			got, scope, id, err := s.Resolve(ctx, plain)
			if err != ErrUnauthorized || got != (Account{}) || scope != "" || id != "" {
				t.Fatalf("resolve = %+v, %q, %q, %v", got, scope, id, err)
			}
		})
	}
}

func TestTokenLastUsedAndRevocation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := testAccount(t, s)
	token, plain := testToken(t, s, a.ID)
	for _, tc := range []struct {
		elapsed, want time.Duration
	}{
		{0, 0}, {30 * time.Second, 0}, {time.Minute - time.Nanosecond, 0},
		{time.Minute, 0}, {time.Minute + time.Nanosecond, time.Minute + time.Nanosecond},
		{90 * time.Second, time.Minute + time.Nanosecond}, {-time.Minute, time.Minute + time.Nanosecond},
		{2 * time.Minute, time.Minute + time.Nanosecond},
	} {
		t.Run(tc.elapsed.String(), func(t *testing.T) {
			s.now = func() time.Time { return testNow.Add(tc.elapsed) }
			if _, _, _, err := s.Resolve(ctx, plain); err != nil {
				t.Fatal(err)
			}
			rows, err := s.ListTokens(ctx, a.ID)
			if err != nil || len(rows) != 1 || rows[0].LastUsedAt == nil || !rows[0].LastUsedAt.Equal(testNow.Add(tc.want)) {
				t.Fatalf("tokens = %+v, %v", rows, err)
			}
		})
	}
	other := testAccount(t, s)
	if err := s.RevokeToken(ctx, other.ID, token.ID); err != ErrNotFound {
		t.Fatalf("foreign revoke = %v", err)
	}
	if err := s.RevokeToken(ctx, a.ID, token.ID); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return testNow.Add(time.Hour) }
	if err := s.RevokeToken(ctx, a.ID, token.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListTokens(ctx, a.ID)
	if err != nil || rows[0].RevokedAt == nil || !rows[0].RevokedAt.Equal(testNow.Add(2*time.Minute)) {
		t.Fatalf("revocation changed: %+v, %v", rows, err)
	}
}

func TestAccountStates(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := testAccount(t, s)
	_, plain := testToken(t, s, a.ID)
	for _, tc := range []struct {
		name, status string
		change       func(context.Context, string) error
		want         error
		resolve      error
	}{
		{"disable", StatusDisabled, testControls(t, s).Disable, nil, ErrUnauthorized},
		{"disable again", StatusDisabled, testControls(t, s).Disable, nil, ErrUnauthorized},
		{"enable", StatusActive, testControls(t, s).Enable, nil, nil},
		{"enable again", StatusActive, testControls(t, s).Enable, nil, nil},
		{"delete", StatusDeleted, testControls(t, s).Delete, nil, ErrUnauthorized},
		{"delete again", StatusDeleted, testControls(t, s).Delete, nil, ErrUnauthorized},
		{"cannot enable deleted", StatusDeleted, testControls(t, s).Enable, ErrInactive, ErrUnauthorized},
		{"cannot disable deleted", StatusDeleted, testControls(t, s).Disable, ErrInactive, ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.change(ctx, a.ID); err != tc.want {
				t.Fatalf("change = %v", err)
			}
			if _, _, _, err := s.Resolve(ctx, plain); err != tc.resolve {
				t.Fatalf("resolve = %v", err)
			}
			got, err := s.GetAccount(ctx, a.ID)
			if err != nil || got.Status != tc.status {
				t.Fatalf("account = %+v, %v", got, err)
			}
			if tc.status != StatusActive {
				if _, _, err := s.CreateToken(ctx, a.ID, "", KindApp, ScopeFull); err != ErrInactive {
					t.Fatalf("create token = %v", err)
				}
				if _, err := s.CreateLinkCode(ctx, a.ID, PurposeWeb); err != ErrInactive {
					t.Fatalf("create code = %v", err)
				}
				if err := s.AddUsage(ctx, a.ID, "2026-11-25", false); err != ErrInactive {
					t.Fatalf("add usage = %v", err)
				}
			}
		})
	}
}

func TestLinkCodeRules(t *testing.T) {
	for _, tc := range []struct {
		name, purpose string
		age           time.Duration
		used          bool
		state         string
		want          error
	}{
		{"web", PurposeWeb, 0, false, "", nil},
		{"before expiry", PurposeWeb, 10*time.Minute - time.Nanosecond, false, "", nil},
		{"at expiry", PurposeWeb, 10 * time.Minute, false, "", ErrCode},
		{"expired", PurposeWeb, 11 * time.Minute, false, "", ErrCode},
		{"used", PurposeWeb, 0, true, "", ErrCode},
		{"wrong purpose", PurposeTelegram, 0, false, "", ErrCode},
		{"invalid purpose", "bad", 0, false, "", ErrCode},
		{"disabled", PurposeWeb, 0, false, StatusDisabled, ErrCode},
		{"deleted", PurposeWeb, 0, false, StatusDeleted, ErrCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			a := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeWeb)
			if !regexp.MustCompile(`^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{8}$`).MatchString(code) {
				t.Fatalf("bad code %q", code)
			}
			var hash []byte
			var created, expires string
			if err := s.db.QueryRow("SELECT code_hash, created_at, expires_at FROM link_codes").Scan(&hash, &created, &expires); err != nil {
				t.Fatal(err)
			}
			if string(hash) != string(secretHash(code)) || created != stamp(testNow) || expires != stamp(testNow.Add(10*time.Minute)) {
				t.Fatalf("code storage = %x, %q, %q", hash, created, expires)
			}
			if tc.used {
				if _, err := s.RedeemLinkCode(ctx, code, PurposeWeb); err != nil {
					t.Fatal(err)
				}
			}
			if tc.state != "" {
				execSQL(t, s, "UPDATE accounts SET status = ? WHERE id = ?", tc.state, a.ID)
			}
			s.now = func() time.Time { return testNow.Add(tc.age) }
			got, err := s.RedeemLinkCode(ctx, code, tc.purpose)
			if err != tc.want || (err == nil && got != a) {
				t.Fatalf("redeem = %+v, %v", got, err)
			}
			if tc.name == "wrong purpose" || tc.name == "invalid purpose" {
				if _, err := s.RedeemLinkCode(ctx, code, PurposeWeb); err != nil {
					t.Fatalf("wrong purpose consumed code: %v", err)
				}
			}
		})
	}
}

func TestLinkedRedemptions(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a, b := testAccount(t, s), testAccount(t, s)
	for _, tc := range []struct {
		name string
		a    Account
	}{{"first", a}, {"replace", b}} {
		t.Run(tc.name, func(t *testing.T) {
			code := testCode(t, s, tc.a.ID, PurposeTelegram)
			got, err := s.RedeemTelegramCode(ctx, code, 123)
			if err != nil || got != tc.a {
				t.Fatalf("redeem = %+v, %v", got, err)
			}
			got, err = s.ResolveTelegram(ctx, 123)
			if err != nil || got != tc.a {
				t.Fatalf("resolve = %+v, %v", got, err)
			}
			if _, err := s.RedeemTelegramCode(ctx, code, 456); err != ErrCode {
				t.Fatalf("reuse = %v", err)
			}
		})
	}
	if err := s.UnlinkTelegram(ctx, a.ID, 123); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ResolveTelegram(ctx, 123); err != nil || got.ID != b.ID {
		t.Fatalf("foreign unlink changed link: %+v, %v", got, err)
	}
	if err := testControls(t, s).Disable(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveTelegram(ctx, 123); err != ErrUnauthorized {
		t.Fatalf("disabled Telegram: %v", err)
	}
	if err := testControls(t, s).Enable(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.UnlinkTelegram(ctx, b.ID, 123); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveTelegram(ctx, 123); err != ErrUnauthorized {
		t.Fatalf("unlinked Telegram: %v", err)
	}
	for _, scope := range []string{ScopeRead, ScopeFull} {
		t.Run("web_"+scope, func(t *testing.T) {
			code := testCode(t, s, a.ID, PurposeWeb)
			token, plain, err := s.RedeemWebCode(ctx, code, "browser", scope)
			if err != nil || token.Kind != KindWeb || token.Scope != scope || token.AccountID != a.ID {
				t.Fatalf("web token = %+v, %v", token, err)
			}
			if _, _, _, err := s.Resolve(ctx, plain); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.RedeemWebCode(ctx, code, "browser", scope); err != ErrCode {
				t.Fatalf("web reuse: %v", err)
			}
		})
	}
}

func TestRedemptionRollback(t *testing.T) {
	for _, name := range []string{"web scope", "web insert", "telegram insert", "telegram user"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			a := testAccount(t, s)
			purpose := PurposeWeb
			if strings.HasPrefix(name, "telegram") {
				purpose = PurposeTelegram
			}
			code := testCode(t, s, a.ID, purpose)
			var err error
			switch name {
			case "web scope":
				_, _, err = s.RedeemWebCode(ctx, code, "", "invalid")
			case "web insert":
				execSQL(t, s, "CREATE TRIGGER fail BEFORE INSERT ON tokens BEGIN SELECT RAISE(ABORT, 'injected'); END")
				_, _, err = s.RedeemWebCode(ctx, code, "", ScopeFull)
			case "telegram insert":
				execSQL(t, s, "CREATE TRIGGER fail BEFORE INSERT ON telegram_links BEGIN SELECT RAISE(ABORT, 'injected'); END")
				_, err = s.RedeemTelegramCode(ctx, code, 123)
			case "telegram user":
				_, err = s.RedeemTelegramCode(ctx, code, 0)
			}
			if err == nil {
				t.Fatal("expected failure")
			}
			if _, err := s.RedeemLinkCode(ctx, code, purpose); err != nil {
				t.Fatalf("failed transaction consumed code: %v", err)
			}
		})
	}
}

func TestConcurrentOperationsAcrossStores(t *testing.T) {
	for _, operation := range []string{"code", "telegram", "web", "sign-in", "bind", "quota", "usage"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accounts.sqlite")
			first, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			second, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			a, b := testAccount(t, first), testAccount(t, first)
			if operation == "bind" {
				testLifecycle(t, first, time.Second)
			}
			purpose := PurposeWeb
			if operation == "telegram" {
				purpose = PurposeTelegram
			}
			code := testCode(t, first, a.ID, purpose)
			ctx := context.Background()
			start := make(chan struct{})
			results := make(chan error, 2)
			var wg sync.WaitGroup
			for i, s := range []*Store{first, second} {
				wg.Add(1)
				go func(i int, s *Store) {
					defer wg.Done()
					<-start
					var err error
					switch operation {
					case "code":
						_, err = s.RedeemLinkCode(ctx, code, purpose)
					case "telegram":
						_, err = s.RedeemTelegramCode(ctx, code, int64(123+i))
					case "web":
						_, _, err = s.RedeemWebCode(ctx, code, "browser", ScopeRead)
					case "sign-in":
						_, err = s.SignInApple(ctx, "same", "")
					case "bind":
						id := a.ID
						if i == 1 {
							id = b.ID
						}
						err = testControls(t, first).BindAppleSub(ctx, id, "same")
					case "quota":
						err = s.AddUsageWithinQuota(ctx, a.ID, "2026-11-25", true, Limits{Turns: 1})
					case "usage":
						err = s.AddUsage(ctx, a.ID, "2026-11-25", true)
					}
					results <- err
				}(i, s)
			}
			close(start)
			wg.Wait()
			close(results)
			successes := 0
			for err := range results {
				if err == nil {
					successes++
				} else if err != ErrCode && err != ErrConflict && err != ErrQuota {
					t.Fatal(err)
				}
			}
			want := 1
			if operation == "sign-in" || operation == "usage" {
				want = 2
			}
			if successes != want {
				t.Fatalf("successes = %d, want %d", successes, want)
			}
			switch operation {
			case "sign-in", "bind":
				if n := countSQL(t, first, "SELECT count(*) FROM accounts WHERE apple_sub = 'same'"); n != 1 {
					t.Fatalf("bound accounts = %d", n)
				}
			case "usage", "quota":
				u, err := first.GetUsage(ctx, a.ID, "2026-11-25")
				if err != nil || u.Turns != want || u.PhotoTurns != want {
					t.Fatalf("usage = %+v, %v", u, err)
				}
			}
		})
	}
}

func TestUsageQuota(t *testing.T) {
	for _, tc := range []struct {
		name   string
		turns  int
		photos int
		limits Limits
		want   error
	}{
		{"empty", 0, 0, Limits{2, 1}, nil}, {"below", 1, 0, Limits{2, 1}, nil},
		{"at turns", 2, 0, Limits{2, 1}, ErrQuota}, {"over turns", 3, 0, Limits{2, 1}, ErrQuota},
		{"at photos", 1, 1, Limits{2, 1}, ErrQuota}, {"over photos", 3, 2, Limits{10, 1}, ErrQuota},
		{"unlimited", 3, 3, Limits{}, nil}, {"text ignores photos", 3, 3, Limits{10, 0}, nil},
		{"negative turns", 0, 0, Limits{-1, 0}, ErrInvalid}, {"negative photos", 0, 0, Limits{0, -1}, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			a := testAccount(t, s)
			for i := 0; i < tc.turns; i++ {
				if err := s.AddUsage(ctx, a.ID, "2026-11-25", i < tc.photos); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CheckQuota(ctx, a.ID, "2026-11-25", tc.limits); err != tc.want {
				t.Fatalf("quota = %v", err)
			}
			u, err := s.GetUsage(ctx, a.ID, "2026-11-25")
			if err != nil || u != (Usage{tc.turns, tc.photos}) {
				t.Fatalf("usage = %+v, %v", u, err)
			}
			for _, idDay := range [][2]string{{a.ID, "2026-11-26"}, {testAccount(t, s).ID, "2026-11-25"}} {
				other, err := s.GetUsage(ctx, idDay[0], idDay[1])
				if err != nil || other != (Usage{}) {
					t.Fatalf("usage leaked = %+v, %v", other, err)
				}
			}
		})
	}
	for _, day := range []string{"", "2026-02-29", "2026-1-1", "2026-11-25T12:00:00Z"} {
		t.Run("invalid day_"+day, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			if err := s.AddUsage(context.Background(), a.ID, day, true); err != ErrInvalid {
				t.Fatalf("invalid day = %v", err)
			}
			if err := s.CheckQuota(context.Background(), a.ID, day, Limits{}); err != ErrInvalid {
				t.Fatalf("invalid day quota = %v", err)
			}
		})
	}
}

func TestAddUsageWithinQuota(t *testing.T) {
	for _, tc := range []struct {
		name   string
		photo  bool
		limits Limits
		want   error
	}{
		{"text after photos", false, Limits{3, 1}, nil},
		{"photo at limit", true, Limits{3, 1}, ErrQuota},
		{"total at limit", false, Limits{1, 0}, ErrQuota},
		{"photo unlimited", true, Limits{}, nil},
		{"invalid even for text", false, Limits{0, -1}, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			if err := s.AddUsage(ctx, a.ID, "2026-11-25", true); err != nil {
				t.Fatal(err)
			}
			if err := s.AddUsageWithinQuota(ctx, a.ID, "2026-11-25", tc.photo, tc.limits); err != tc.want {
				t.Fatalf("add = %v", err)
			}
			want := Usage{1, 1}
			if tc.want == nil {
				want.Turns++
				if tc.photo {
					want.PhotoTurns++
				}
			}
			got, err := s.GetUsage(ctx, a.ID, "2026-11-25")
			if err != nil || got != want {
				t.Fatalf("usage = %+v, %v", got, err)
			}
		})
	}
}

type revokerFunc func(context.Context, string) error

func (f revokerFunc) Revoke(ctx context.Context, code string) error { return f(ctx, code) }

func (f revokerFunc) RevokeForSubject(ctx context.Context, code, sub string) error {
	if sub == "" {
		return ErrInvalid
	}
	return f(ctx, code)
}

func TestDeleteAndRevocations(t *testing.T) {
	for _, name := range []string{"unbound", "success", "failure", "missing code", "missing client", "cancel during revoke"} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a := testAccount(t, s)
			other := testAccount(t, s)
			if name != "unbound" {
				if err := testControls(t, s).BindAppleSub(ctx, a.ID, "sub"); err != nil {
					t.Fatal(err)
				}
			}
			_, plain := testToken(t, s, a.ID)
			testToken(t, s, a.ID)
			_, otherPlain := testToken(t, s, other.ID)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := s.RedeemTelegramCode(ctx, code, 123); err != nil {
				t.Fatal(err)
			}
			testCode(t, s, a.ID, PurposeWeb)
			calls := 0
			var client AppleRevoker = revokerFunc(func(_ context.Context, code string) error {
				calls++
				if code != "fresh" {
					t.Errorf("code = %q", code)
				}
				got, err := s.GetAccount(context.Background(), a.ID)
				if err != nil || got.Status != StatusDeleted {
					t.Errorf("Apple called before deletion: %+v, %v", got, err)
				}
				if name == "cancel during revoke" {
					cancel()
					return context.Canceled
				}
				if name == "failure" {
					return errors.New("sensitive refresh token")
				}
				return nil
			})
			freshCode := "fresh"
			if name == "missing code" {
				freshCode = ""
			}
			if name == "missing client" {
				client = nil
			}
			if err := testControls(t, s).DeleteWithApple(ctx, a.ID, freshCode, client); err != nil {
				t.Fatalf("delete blocked: %v", err)
			}
			ctx = context.Background()
			if _, _, _, err := s.Resolve(ctx, plain); err != ErrUnauthorized {
				t.Fatalf("deleted token: %v", err)
			}
			if _, _, _, err := s.Resolve(ctx, otherPlain); err != nil {
				t.Fatalf("other account changed: %v", err)
			}
			for _, query := range []string{
				"SELECT count(*) FROM tokens WHERE account_id = ? AND revoked_at IS NULL",
				"SELECT count(*) FROM telegram_links WHERE account_id = ?",
				"SELECT count(*) FROM link_codes WHERE account_id = ? AND used_at IS NULL",
			} {
				if n := countSQL(t, s, query, a.ID); n != 0 {
					t.Fatalf("left %d rows: %s", n, query)
				}
			}
			if n := countSQL(t, s, "SELECT count(*) FROM link_codes WHERE account_id = ? AND used_at IS NOT NULL", a.ID); n != 1 {
				t.Fatalf("used code removed: %d", n)
			}
			pending, err := s.PendingAppleRevocations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wantPending := name != "unbound" && name != "success"
			if (len(pending) == 1) != wantPending {
				t.Fatalf("pending = %+v", pending)
			}
			if wantPending {
				r := pending[0]
				if r.AccountID != a.ID || r.Attempts != 1 || r.LastError == "" || strings.Contains(r.LastError, "sensitive") {
					t.Fatalf("queue = %+v", r)
				}
				retry := revokerFunc(func(context.Context, string) error { return nil })
				if err := s.RetryAppleRevocation(ctx, r.ID, "new fresh code", retry); err != nil {
					t.Fatal(err)
				}
				var done string
				var attempts int
				if err := s.db.QueryRow("SELECT done_at, attempts FROM apple_revocations WHERE id = ?", r.ID).Scan(&done, &attempts); err != nil || done != stamp(testNow) || attempts != 2 {
					t.Fatalf("retry result = %q, %d, %v", done, attempts, err)
				}
			}
			if err := testControls(t, s).DeleteWithApple(ctx, a.ID, "fresh", client); err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if name == "unbound" || name == "missing code" || name == "missing client" {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("repeated revocation: %d calls", calls)
			}
		})
	}
}

func TestDeleteRollback(t *testing.T) {
	for _, table := range []string{"tokens", "telegram_links", "link_codes"} {
		t.Run(table, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			a := testAccount(t, s)
			if err := testControls(t, s).BindAppleSub(ctx, a.ID, "sub"); err != nil {
				t.Fatal(err)
			}
			_, plain := testToken(t, s, a.ID)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := s.RedeemTelegramCode(ctx, code, 123); err != nil {
				t.Fatal(err)
			}
			openCode := testCode(t, s, a.ID, PurposeWeb)
			action := "DELETE"
			if table == "tokens" {
				action = "UPDATE"
			}
			execSQL(t, s, "CREATE TRIGGER fail BEFORE "+action+" ON "+table+" BEGIN SELECT RAISE(ABORT, 'injected'); END")
			if err := testControls(t, s).Delete(ctx, a.ID); err == nil {
				t.Fatal("delete should fail")
			}
			execSQL(t, s, "DROP TRIGGER fail")
			if _, _, _, err := s.Resolve(ctx, plain); err != nil {
				t.Fatalf("token changed: %v", err)
			}
			if _, err := s.ResolveTelegram(ctx, 123); err != nil {
				t.Fatalf("link changed: %v", err)
			}
			if _, err := s.RedeemLinkCode(ctx, openCode, PurposeWeb); err != nil {
				t.Fatalf("code changed: %v", err)
			}
			if n := countSQL(t, s, "SELECT count(*) FROM apple_revocations"); n != 0 {
				t.Fatalf("queue escaped transaction: %d", n)
			}
		})
	}
}

func TestInvalidAndMissingOperations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func() error
		want error
	}{
		{"missing account", func() error { _, err := s.GetAccount(ctx, "missing"); return err }, ErrNotFound},
		{"missing token owner", func() error { _, _, err := s.CreateToken(ctx, "missing", "", KindAPI, ScopeRead); return err }, ErrInactive},
		{"missing code owner", func() error { _, err := s.CreateLinkCode(ctx, "missing", PurposeWeb); return err }, ErrInactive},
		{"invalid purpose", func() error { _, err := s.CreateLinkCode(ctx, "missing", "invalid"); return err }, ErrInvalid},
		{"unknown code", func() error { _, err := s.RedeemLinkCode(ctx, "UNKNOWN1", PurposeWeb); return err }, ErrCode},
		{"missing disable", func() error { return testControls(t, s).Disable(ctx, "missing") }, ErrInactive},
		{"missing enable", func() error { return testControls(t, s).Enable(ctx, "missing") }, ErrInactive},
		{"missing delete", func() error { return testControls(t, s).Delete(ctx, "missing") }, ErrNotFound},
		{"missing usage", func() error { return s.AddUsage(ctx, "missing", "2026-11-25", false) }, ErrInactive},
		{"missing quota", func() error { return s.CheckQuota(ctx, "missing", "2026-11-25", Limits{}) }, ErrInactive},
		{"missing retry", func() error { return s.RetryAppleRevocation(ctx, 123, "", nil) }, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestSecretsNotStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := testAccount(t, s)
	_, token := testToken(t, s, a.ID)
	code := testCode(t, s, a.ID, PurposeWeb)
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, code} {
			if strings.Contains(string(data), secret) {
				t.Fatalf("secret stored in %s", suffix)
			}
		}
	}
}

func TestSecretHashesUnique(t *testing.T) {
	for _, name := range []string{"token", "code"} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			var err error
			if name == "token" {
				token, _ := testToken(t, s, a.ID)
				_, err = s.db.Exec(`INSERT INTO tokens(id, account_id, name, kind, scope, hash, created_at)
        SELECT 'duplicate', account_id, name, kind, scope, hash, created_at FROM tokens WHERE id = ?`, token.ID)
			} else {
				testCode(t, s, a.ID, PurposeWeb)
				_, err = s.db.Exec(`INSERT INTO link_codes SELECT * FROM link_codes`)
			}
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("duplicate hash = %v", err)
			}
		})
	}
}

func TestResolveStorageFailures(t *testing.T) {
	for _, failure := range []string{"timestamp write", "invalid timestamp"} {
		t.Run(failure, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			_, plain := testToken(t, s, a.ID)
			if failure == "timestamp write" {
				execSQL(t, s, "CREATE TRIGGER fail BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT, 'private detail'); END")
			} else {
				execSQL(t, s, "UPDATE accounts SET created_at = 'bad' WHERE id = ?", a.ID)
			}
			got, scope, id, err := s.Resolve(context.Background(), plain)
			if failure == "timestamp write" {
				if err != nil || got.ID != a.ID || scope != ScopeFull || id == "" {
					t.Fatalf("timestamp write failed resolution: %+v, %q, %q, %v", got, scope, id, err)
				}
			} else if got != (Account{}) || scope != "" || id != "" || err != ErrUnauthorized {
				t.Fatalf("Resolve leaked detail: %+v, %q, %q, %v", got, scope, id, err)
			}
			if n := countSQL(t, s, "SELECT count(*) FROM tokens WHERE last_used_at IS NOT NULL"); n != 0 {
				t.Fatal("failed Resolve updated timestamp")
			}
		})
	}
}

func TestPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "accounts.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.now = func() time.Time { return testNow }
	a := testAccount(t, s)
	if err := testControls(t, s).BindAppleSub(ctx, a.ID, "owner-sub"); err != nil {
		t.Fatal(err)
	}
	_, plain := testToken(t, s, a.ID)
	revoked, revokedPlain := testToken(t, s, a.ID)
	if err := s.RevokeToken(ctx, a.ID, revoked.ID); err != nil {
		t.Fatal(err)
	}
	usedCode := testCode(t, s, a.ID, PurposeTelegram)
	if _, err := s.RedeemTelegramCode(ctx, usedCode, 123); err != nil {
		t.Fatal(err)
	}
	openCode := testCode(t, s, a.ID, PurposeWeb)
	if err := s.AddUsage(ctx, a.ID, "2026-11-25", true); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.SignInApple(ctx, "deleted-sub", "")
	if err != nil {
		t.Fatal(err)
	}
	_, deletedPlain := testToken(t, s, deleted.ID)
	if err := testControls(t, s).DeleteWithApple(ctx, deleted.ID, "secret-code", revokerFunc(func(context.Context, string) error {
		return errors.New("secret-refresh")
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return testNow.Add(time.Minute) }
	for _, tc := range []struct {
		name  string
		check func(*testing.T)
	}{
		{"active token and binding", func(t *testing.T) {
			got, scope, _, err := s.Resolve(ctx, plain)
			if err != nil || got.ID != a.ID || got.AppleSub != "owner-sub" || scope != ScopeFull {
				t.Fatalf("Resolve = %+v, %q, %v", got, scope, err)
			}
		}},
		{"revoked token", func(t *testing.T) {
			if _, _, _, err := s.Resolve(ctx, revokedPlain); err != ErrUnauthorized {
				t.Fatalf("revoked token = %v", err)
			}
		}},
		{"deleted token", func(t *testing.T) {
			if _, _, _, err := s.Resolve(ctx, deletedPlain); err != ErrUnauthorized {
				t.Fatalf("deleted token = %v", err)
			}
		}},
		{"open code", func(t *testing.T) {
			if got, err := s.RedeemLinkCode(ctx, openCode, PurposeWeb); err != nil || got.ID != a.ID {
				t.Fatalf("open code = %+v, %v", got, err)
			}
		}},
		{"used code", func(t *testing.T) {
			if _, err := s.RedeemLinkCode(ctx, usedCode, PurposeTelegram); err != ErrCode {
				t.Fatalf("used code = %v", err)
			}
		}},
		{"Telegram link", func(t *testing.T) {
			if got, err := s.ResolveTelegram(ctx, 123); err != nil || got.ID != a.ID {
				t.Fatalf("link = %+v, %v", got, err)
			}
		}},
		{"usage", func(t *testing.T) {
			if got, err := s.GetUsage(ctx, a.ID, "2026-11-25"); err != nil || got != (Usage{1, 1}) {
				t.Fatalf("usage = %+v, %v", got, err)
			}
		}},
		{"revocation obligation", func(t *testing.T) {
			pending, err := s.PendingAppleRevocations(ctx)
			if err != nil || len(pending) != 1 || pending[0].AccountID != deleted.ID || pending[0].Attempts != 1 {
				t.Fatalf("pending = %+v, %v", pending, err)
			}
			failure := errors.New("still unavailable")
			if err := s.RetryAppleRevocation(ctx, pending[0].ID, "fresh", revokerFunc(func(context.Context, string) error { return failure })); err != failure {
				t.Fatalf("retry error = %v", err)
			}
			pending, err = s.PendingAppleRevocations(ctx)
			if err != nil || len(pending) != 1 || pending[0].Attempts != 2 {
				t.Fatalf("failed retry lost queue: %+v, %v", pending, err)
			}
		}},
	} {
		t.Run(tc.name, tc.check)
	}
}
