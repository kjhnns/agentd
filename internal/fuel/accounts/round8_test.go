package accounts

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTelegramCommandResults(t *testing.T) {
	for _, tc := range []struct {
		name, command, want string
	}{
		{"start", "start", "linked"}, {"slash start", "/start", "linked"},
		{"unlink", "unlink", "unlinked"}, {"slash unlink", "/unlink", "unlinked"},
		{"wrong account", "unlink", "stale"}, {"wrong version", "unlink", "stale"},
		{"missing link", "unlink", "stale"}, {"empty version", "unlink", "stale"},
		{"wrong purpose", "start", "invalid"}, {"expired", "start", "invalid"},
		{"spent", "start", "invalid"}, {"disabled", "start", "invalid"},
		{"missing code", "start", "invalid"}, {"unknown command", "other", "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := s.RedeemTelegramCode(ctx, testCode(t, s, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			id, version, err := s.LinkVersion(ctx, 42)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "wrong account":
				id = testAccount(t, s).ID
			case "wrong version":
				version = "old"
			case "empty version":
				version = ""
			case "missing link":
				if err := s.UnlinkTelegram(ctx, id, 42); err != nil {
					t.Fatal(err)
				}
			case "wrong purpose":
				code = testCode(t, s, a.ID, PurposeWeb)
			case "expired":
				s.now = func() time.Time { return testNow.Add(10 * time.Minute) }
			case "spent":
				if _, err := s.RedeemLinkCode(ctx, code, PurposeTelegram); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				if err := l.Disable(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			case "missing code":
				code = "missing"
			}
			got, err := l.ExecuteTelegramCommand(ctx, 7, 42, tc.command, code, id, version)
			if err != nil || got != tc.want {
				t.Fatalf("command = %q, %v; want %q", got, err, tc.want)
			}
			if countSQL(t, s, "SELECT count(*) FROM telegram_commands WHERE update_id = 7") != 1 {
				t.Fatal("missing receipt")
			}
			if tc.want == "linked" {
				linkedID, linkedAt, err := s.LinkVersion(ctx, 42)
				if err != nil || linkedID != a.ID || linkedAt == version {
					t.Fatalf("replacement identity = %q, %q, %v", linkedID, linkedAt, err)
				}
				if countSQL(t, s, "SELECT count(*) FROM link_codes WHERE code_hash = ? AND used_at IS NOT NULL", secretHash(code)) != 1 {
					t.Fatal("code not consumed")
				}
			}
			if tc.want == "unlinked" && countSQL(t, s, "SELECT count(*) FROM telegram_links") != 0 {
				t.Fatal("link survived unlink")
			}
			if tc.want == "stale" && tc.name != "missing link" && countSQL(t, s, "SELECT count(*) FROM telegram_links") != 1 {
				t.Fatal("stale unlink removed current link")
			}
			if err := s.UnlinkTelegram(ctx, a.ID, 42); err != nil {
				t.Fatal(err)
			}
			s.now = func() time.Time { return testNow.Add(72 * time.Hour) }
			got, err = l.ExecuteTelegramCommand(ctx, 7, 42, "different", "expired", "", "")
			if err != nil || got != tc.want || countSQL(t, s, "SELECT count(*) FROM telegram_links") != 0 {
				t.Fatalf("historical replay = %q, %v", got, err)
			}
		})
	}
}

func TestAdmissionSingleWriter(t *testing.T) {
	for _, sameClient := range []bool{true, false} {
		t.Run(fmt.Sprint(sameClient), func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			var wg sync.WaitGroup
			var fresh atomic.Int32
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					client := "one"
					if !sameClient {
						client = fmt.Sprint(i)
					}
					got, err := s.AdmitWithQuota(context.Background(), a.ID, client, "hash", true, Limits{Turns: 1}, "2026-11-25")
					if err != nil {
						t.Error(err)
						return
					}
					if got == New {
						fresh.Add(1)
						return
					}
					want := OverQuota
					if sameClient {
						want = Replay
					}
					if got != want {
						t.Errorf("result = %q, want %q", got, want)
					}
				}(i)
			}
			wg.Wait()
			if fresh.Load() != 1 || countSQL(t, s, "SELECT sum(turns) FROM usage") != 1 || countSQL(t, s, "SELECT count(*) FROM admissions") != 1 {
				t.Fatal("single writer failed to serialize admission")
			}
			other := testAccount(t, s)
			if got, err := s.AdmitWithQuota(context.Background(), other.ID, "one", "different", false, Limits{}, "2026-11-25"); err != nil || got != New {
				t.Fatalf("other account = %q, %v", got, err)
			}
		})
	}
}

func TestTelegramCommandInputAndLocks(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"negative update", ErrInvalid}, {"zero user", ErrInvalid},
		{"negative user", ErrInvalid}, {"other user replay", ErrConflict},
		{"inside commit", ErrInvalid}, {"cancelled lock", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			ctx := context.Background()
			code := testCode(t, s, a.ID, PurposeTelegram)
			update, user := int64(1), int64(42)
			switch tc.name {
			case "negative update":
				update = -1
			case "zero user":
				user = 0
			case "negative user":
				user = -1
			case "other user replay":
				if _, err := l.ExecuteTelegramCommand(ctx, update, 43, "unknown", "", "", ""); err != nil {
					t.Fatal(err)
				}
			case "cancelled lock":
				b := l.barrier(a.ID)
				if err := b.lock(ctx); err != nil {
					t.Fatal(err)
				}
				defer b.unlock()
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			call := func(ctx context.Context) error {
				_, err := l.ExecuteTelegramCommand(ctx, update, user, "start", code, "", "")
				return err
			}
			var err error
			if tc.name == "inside commit" {
				token, _ := testToken(t, s, a.ID)
				err = testLease(t, l, a, token).Commit(call)
			} else {
				err = call(ctx)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("command = %v", err)
			}
			if countSQL(t, s, "SELECT count(*) FROM telegram_links") != 0 || countSQL(t, s, "SELECT count(*) FROM link_codes WHERE code_hash = ? AND used_at IS NULL", secretHash(code)) != 1 {
				t.Fatal("rejected command changed link")
			}
		})
	}
}

func TestTelegramCommitHoldsTransitionLock(t *testing.T) {
	for _, transition := range []string{"start", "unlink"} {
		t.Run(transition, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			ctx := context.Background()
			if _, err := s.RedeemTelegramCode(ctx, testCode(t, s, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			id, version, _ := s.LinkVersion(ctx, 42)
			code := testCode(t, s, testAccount(t, s).ID, PurposeTelegram)
			state, _ := l.State(ctx, id)
			lease, err := l.BeginTelegram(ctx, 42, id, version, state.Generation)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			err = lease.Commit(func(commitCtx context.Context) error {
				// A command cannot pass this commit's account lock before its deadline.
				commandCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
				if _, err := l.ExecuteTelegramCommand(commandCtx, 1, 42, transition, code, id, version); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("transition under commit = %v", err)
				}
				return s.CheckTelegramLink(commitCtx, 42, id, version)
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.ExecuteTelegramCommand(ctx, 1, 42, transition, code, id, version); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRound8Migration(t *testing.T) {
	for _, kind := range []string{KindApp, KindWeb} {
		t.Run(kind, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			_, plain, err := s.CreateToken(ctx, a.ID, "old", kind, ScopeFull)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.RedeemTelegramCode(ctx, testCode(t, s, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			_, version, _ := s.LinkVersion(ctx, 42)
			for _, statement := range []string{
				"ALTER TABLE tokens DROP COLUMN expires_at", "ALTER TABLE tokens DROP COLUMN lifetime_ns", "ALTER TABLE tokens DROP COLUMN renewed_at",
				"DROP TABLE telegram_commands", "DROP TABLE telegram_link_versions", "DROP TABLE admissions",
			} {
				execSQL(t, s, statement)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer upgraded.Close()
			upgraded.now = func() time.Time { return testNow }
			if countSQL(t, upgraded, "PRAGMA user_version") != 1 || countSQL(t, upgraded, "SELECT count(*) FROM tokens WHERE expires_at IS NULL") != 1 {
				t.Fatal("migration rewrote old data")
			}
			if _, _, _, err := upgraded.Resolve(ctx, plain); err != nil {
				t.Fatal(err)
			}
			if err := upgraded.UnlinkTelegram(ctx, a.ID, 42); err != nil {
				t.Fatal(err)
			}
			if _, err := upgraded.RedeemTelegramCode(ctx, testCode(t, upgraded, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			if _, next, err := upgraded.LinkVersion(ctx, 42); err != nil || next == version {
				t.Fatalf("old identity reused = %q, %v", next, err)
			}
			if err := upgraded.migrate(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTelegramCommandAtomicity(t *testing.T) {
	for _, command := range []string{"start", "unlink"} {
		t.Run(command, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := s.RedeemTelegramCode(ctx, testCode(t, s, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			id, version, _ := s.LinkVersion(ctx, 42)
			execSQL(t, s, `CREATE TRIGGER reject_receipt BEFORE INSERT ON telegram_commands BEGIN SELECT RAISE(ABORT, 'test failure'); END`)
			if _, err := l.ExecuteTelegramCommand(ctx, 7, 42, command, code, id, version); err == nil {
				t.Fatal("receipt failure succeeded")
			}
			gotID, gotVersion, err := s.LinkVersion(ctx, 42)
			if err != nil || gotID != id || gotVersion != version || countSQL(t, s, "SELECT count(*) FROM link_codes WHERE code_hash = ? AND used_at IS NULL", secretHash(code)) != 1 {
				t.Fatal("partial command committed")
			}
			execSQL(t, s, "DROP TRIGGER reject_receipt")
			if _, err := l.ExecuteTelegramCommand(ctx, 7, 42, command, code, id, version); err != nil {
				t.Fatal(err)
			}
			if err := l.owner.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			l = testLifecycle(t, reopened, time.Second)
			want := "linked"
			if command == "unlink" {
				want = "unlinked"
			}
			if got, err := l.ExecuteTelegramCommand(ctx, 7, 42, command, "missing", "", ""); err != nil || got != want {
				t.Fatalf("reopen replay = %q, %v", got, err)
			}
		})
	}
}

func TestTelegramCommandConcurrency(t *testing.T) {
	for _, sameUpdate := range []bool{true, false} {
		t.Run(map[bool]string{true: "one update", false: "one code"}[sameUpdate], func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			var wg sync.WaitGroup
			var linked atomic.Int32
			for i := int64(0); i < 20; i++ {
				wg.Add(1)
				go func(i int64) {
					defer wg.Done()
					update, user := i, i+1
					if sameUpdate {
						update, user = 0, 1
					}
					result, err := l.ExecuteTelegramCommand(context.Background(), update, user, "start", code, "", "")
					if err != nil {
						t.Error(err)
					} else if result == "linked" {
						linked.Add(1)
					} else if result != "invalid" {
						t.Errorf("result = %q", result)
					}
				}(i)
			}
			wg.Wait()
			want, receipts := int32(1), 20
			if sameUpdate {
				want, receipts = 20, 1
			}
			if linked.Load() != want || countSQL(t, s, "SELECT count(*) FROM telegram_commands") != receipts || countSQL(t, s, "SELECT count(*) FROM telegram_links") != 1 {
				t.Fatal("command concurrency lost deduplication")
			}
		})
	}
}

func TestTelegramLeaseLinkFence(t *testing.T) {
	for _, change := range []string{"unchanged", "unlink", "relink other", "relink same", "unlink then relink", "clock rollback"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			if _, err := s.RedeemTelegramCode(ctx, testCode(t, s, a.ID, PurposeTelegram), 42); err != nil {
				t.Fatal(err)
			}
			id, version, _ := l.LinkVersion(ctx, 42)
			state, _ := l.State(ctx, id)
			lease, err := l.BeginTelegram(ctx, 42, id, version, state.Generation)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			if change == "unlink" || change == "unlink then relink" {
				if err = s.UnlinkTelegram(ctx, id, 42); err != nil {
					t.Fatal(err)
				}
			}
			if change != "unchanged" && change != "unlink" {
				target := id
				if change == "relink other" {
					target = testAccount(t, s).ID
				}
				code := testCode(t, s, target, PurposeTelegram)
				if change == "clock rollback" {
					s.now = func() time.Time { return testNow.Add(-time.Hour) }
				}
				if _, err = s.RedeemTelegramCode(ctx, code, 42); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			err = lease.Commit(func(commitCtx context.Context) error {
				called = true
				return l.CheckTelegramLink(commitCtx, 42, id, version)
			})
			if change == "unchanged" {
				if err != nil || !called {
					t.Fatalf("unchanged commit = %v, %v", called, err)
				}
			} else {
				if err != ErrUnauthorized || called {
					t.Fatalf("stale commit = %v, %v", called, err)
				}
				if err = s.CheckTelegramLink(ctx, 42, id, version); err != ErrUnauthorized {
					t.Fatalf("stale check = %v", err)
				}
				if lease, err := l.BeginTelegram(ctx, 42, id, version, state.Generation); err != ErrUnauthorized || lease != nil {
					t.Fatalf("stale begin = %v, %v", lease, err)
				}
			}
		})
	}
}

func TestAdmissionRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		photo   bool
		limits  Limits
		want    AdmissionResult
		wantErr error
	}{
		{"new text", false, Limits{}, New, nil},
		{"new photo", true, Limits{}, New, nil},
		{"replay", true, Limits{Turns: 1}, Replay, nil},
		{"replay next day", true, Limits{Turns: 1}, Replay, nil},
		{"conflict", true, Limits{Turns: 1}, Conflict, nil},
		{"turn limit", false, Limits{Turns: 1}, OverQuota, nil},
		{"photo limit", true, Limits{PhotoTurns: 1}, OverQuota, nil},
		{"text ignores photo limit", false, Limits{PhotoTurns: 1}, New, nil},
		{"negative turns", false, Limits{Turns: -1}, "", ErrInvalid},
		{"negative photos", false, Limits{PhotoTurns: -1}, "", ErrInvalid},
		{"bad day", false, Limits{}, "", ErrInvalid},
		{"empty client", false, Limits{}, "", ErrInvalid},
		{"empty hash", false, Limits{}, "", ErrInvalid},
		{"missing account", false, Limits{}, "", ErrInactive},
		{"disabled", false, Limits{}, "", ErrInactive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			day, client, hash := "2026-11-25", "new", "hash"
			if _, err := s.AdmitWithQuota(ctx, a.ID, "old", "hash", true, Limits{}, day); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "replay", "replay next day", "conflict":
				client = "old"
				if tc.name == "conflict" {
					hash = "other"
				}
				if tc.name == "replay next day" {
					day = "2026-11-26"
				}
			case "bad day":
				day = "2026-02-30"
			case "empty client":
				client = ""
			case "empty hash":
				hash = ""
			case "missing account":
				a.ID = "ac_00000000000000000000"
			case "disabled":
				if err := l.Disable(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.AdmitWithQuota(ctx, a.ID, client, hash, tc.photo, tc.limits, day)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("admission = %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
			turns, photos := 1, 1
			if tc.want == New {
				turns++
				if tc.photo {
					photos++
				}
			}
			if countSQL(t, s, "SELECT sum(turns) FROM usage") != turns || countSQL(t, s, "SELECT sum(photo_turns) FROM usage") != photos || countSQL(t, s, "SELECT count(*) FROM admissions") != turns {
				t.Fatal("incorrect identity or quota charge")
			}
		})
	}
}

func TestAdmissionAtomicityAndConcurrency(t *testing.T) {
	for _, failure := range []string{"none", "admission", "usage"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			if failure != "none" {
				table := "admissions"
				if failure == "usage" {
					table = "usage"
				}
				execSQL(t, s, "CREATE TRIGGER fail_admission BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT, 'test failure'); END")
				if _, err := s.AdmitWithQuota(ctx, a.ID, "client", "hash", true, Limits{Turns: 1}, "2026-11-25"); err == nil {
					t.Fatal("failure succeeded")
				}
				if countSQL(t, s, "SELECT count(*) FROM usage") != 0 || countSQL(t, s, "SELECT count(*) FROM admissions") != 0 {
					t.Fatal("partial admission committed")
				}
				execSQL(t, s, "DROP TRIGGER fail_admission")
			}
			var wg sync.WaitGroup
			var fresh atomic.Int32
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					lease, err := l.Begin(ctx, a.ID, token.ID)
					if err != nil {
						t.Error(err)
						return
					}
					defer lease.Done()
					err = lease.Commit(func(ctx context.Context) error {
						got, err := s.AdmitWithQuota(ctx, a.ID, "client", "hash", true, Limits{Turns: 1}, "2026-11-25")
						if got == New {
							fresh.Add(1)
						} else if err == nil && got != Replay {
							t.Errorf("result = %q", got)
						}
						return err
					})
					if err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if fresh.Load() != 1 || countSQL(t, s, "SELECT sum(turns) FROM usage") != 1 || countSQL(t, s, "SELECT sum(photo_turns) FROM usage") != 1 || countSQL(t, s, "SELECT count(*) FROM admissions") != 1 {
				t.Fatal("duplicates charged")
			}
		})
	}
}
