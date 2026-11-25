package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOwnerProcess(t *testing.T) {
	if root := os.Getenv("FUEL_TEST_OWNER_ROOT"); root != "" {
		o, err := AcquireOwner(root)
		if o != nil {
			o.Close()
		}
		if os.Getenv("FUEL_TEST_OWNER_HELD") == "true" {
			if err != ErrOwnerHeld {
				t.Fatalf("child lock = %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprint(held), func(t *testing.T) {
			root := t.TempDir()
			o, err := AcquireOwner(root)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			if !held {
				if err = o.Close(); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestOwnerProcess$")
			cmd.Env = append(os.Environ(), "FUEL_TEST_OWNER_ROOT="+root, fmt.Sprintf("FUEL_TEST_OWNER_HELD=%t", held))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
		})
	}
}

func TestOwnerConstruction(t *testing.T) {
	for _, mode := range []string{"missing", "zero", "closed", "other root", "second store", "same store", "symlink root", "held"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			root := filepath.Dir(s.path)
			o, err := AcquireOwner(root)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			owner := o
			want := error(nil)
			switch mode {
			case "missing":
				owner = nil
				want = ErrInvalid
			case "zero":
				owner = &Owner{}
				want = ErrUnauthorized
			case "closed":
				o.Close()
				want = ErrUnauthorized
			case "other root":
				owner, err = AcquireOwner(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				want = ErrInvalid
			case "held", "symlink root":
				if mode == "symlink root" {
					alias := filepath.Join(t.TempDir(), "alias")
					if err := os.Symlink(root, alias); err != nil {
						t.Fatal(err)
					}
					root = alias
				}
				if second, err := AcquireOwner(root); err != ErrOwnerHeld {
					if second != nil {
						second.Close()
					}
					t.Fatalf("second owner: %v", err)
				}
			}
			l, err := NewLifecycle(context.Background(), s, owner, time.Second)
			if err != want {
				t.Fatalf("constructor = %v, want %v", err, want)
			}
			if err != nil {
				return
			}
			if mode == "same store" {
				again, err := NewLifecycle(context.Background(), s, owner, time.Second)
				if err != nil || again != l {
					t.Fatalf("repeat = %p, %v", again, err)
				}
			}
			if mode == "second store" {
				other, err := Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if _, err = NewLifecycle(context.Background(), other, owner, time.Second); err != ErrCoordinator {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOwnerCloseWaitsForCommit(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprint(nested), func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			tok, _ := testToken(t, s, a.ID)
			lease := testLease(t, l, a, tok)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			committed := make(chan error, 1)
			go func() {
				committed <- lease.Commit(func(ctx context.Context) error {
					close(entered)
					<-release
					if nested {
						_, _, err := s.CreateToken(ctx, a.ID, "nested", KindAPI, ScopeRead)
						return err
					}
					return nil
				})
			}()
			awaitSignal(t, entered)
			closed := make(chan error, 1)
			go func() { closed <- l.owner.Close() }()
			awaitCondition(t, func() bool { l.owner.mu.Lock(); defer l.owner.mu.Unlock(); return l.owner.closing })
			if o, err := AcquireOwner(filepath.Dir(s.path)); err != ErrOwnerHeld {
				if o != nil {
					o.Close()
				}
				t.Fatalf("released executing owner: %v", err)
			}
			unblock()
			want := error(nil)
			if nested {
				want = ErrUnauthorized
			}
			if err := <-committed; err != want {
				t.Fatal(err)
			}
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
			o, err := AcquireOwner(filepath.Dir(s.path))
			if err != nil {
				t.Fatal(err)
			}
			o.Close()
		})
	}
}

func TestPlainStoreStatusRefused(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprint(owned), func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			if owned {
				testLifecycle(t, s, time.Second)
			}
			for _, op := range []struct {
				name string
				run  func() error
			}{
				{"disable", func() error { return s.Disable(context.Background(), a.ID) }},
				{"enable", func() error { return s.Enable(context.Background(), a.ID) }},
				{"delete", func() error { return s.Delete(context.Background(), a.ID) }},
				{"bind", func() error { return s.BindAppleSub(context.Background(), a.ID, "sub") }},
			} {
				t.Run(op.name, func(t *testing.T) {
					if err := op.run(); err != ErrCoordinator || !strings.Contains(err.Error(), "coordinator") {
						t.Fatal(err)
					}
				})
			}
			got, err := s.GetAccount(context.Background(), a.ID)
			if err != nil || got.Status != StatusActive || got.AppleSub != "" {
				t.Fatalf("mutated: %+v, %v", got, err)
			}
		})
	}
}

func TestCommitOriginalCredential(t *testing.T) {
	for _, action := range []string{"none", "revoke original", "revoke other", "durable revoke", "disable", "disable enable", "enable", "bind", "delete", "foreign"} {
		for _, mutation := range []string{"domain", "token", "delete"} {
			t.Run(action+"/"+mutation, func(t *testing.T) {
				ctx := context.Background()
				s := testStore(t)
				l := testLifecycle(t, s, time.Millisecond)
				a := testAccount(t, s)
				original, plain := testToken(t, s, a.ID)
				other, _ := testToken(t, s, a.ID)
				if _, _, _, err := s.Resolve(ctx, plain); err != nil {
					t.Fatal(err)
				}
				lease := testLease(t, l, a, original)
				var err error
				switch action {
				case "revoke original":
					err = l.RevokeToken(ctx, a.ID, original.ID)
				case "revoke other":
					err = l.RevokeToken(ctx, a.ID, other.ID)
				case "durable revoke":
					err = s.revokeToken(ctx, a.ID, original.ID)
				case "disable", "disable enable":
					err = l.Disable(ctx, a.ID)
					if !errors.Is(err, ErrDrainTimeout) {
						t.Fatal(err)
					}
					if action == "disable enable" {
						err = l.Enable(ctx, a.ID)
					}
				case "enable":
					err = l.Enable(ctx, a.ID)
				case "bind":
					err = l.BindAppleSub(ctx, a.ID, "subject")
				case "delete":
					_, err = l.Delete(ctx, a.ID)
				case "foreign":
					b := testAccount(t, s)
					if _, _, err := l.CreateToken(ctx, b.ID, original.ID, "bad", KindAPI, ScopeFull); err != ErrUnauthorized {
						t.Fatal(err)
					}
				}
				if err != nil && !errors.Is(err, ErrDrainTimeout) {
					t.Fatal(err)
				}
				allowed := action == "none" || action == "revoke other" || action == "foreign"
				before := countSQL(t, s, "SELECT count(*) FROM tokens")
				called := false
				if mutation == "domain" {
					err = lease.Commit(func(context.Context) error { called = true; return nil })
				} else if mutation == "delete" {
					var cleanup *Cleanup
					cleanup, err = lease.Delete()
					called = cleanup != nil
				} else {
					var plain string
					_, plain, err = lease.CreateToken("child", KindAPI, ScopeRead)
					called = plain != ""
				}
				if allowed {
					if err != nil || !called {
						t.Fatalf("valid commit: %v, %t", err, called)
					}
				} else if err != ErrUnauthorized || called {
					t.Fatalf("stale commit: %v, %t", err, called)
				}
				want := before
				if mutation == "token" && allowed {
					want++
				}
				if got := countSQL(t, s, "SELECT count(*) FROM tokens"); got != want {
					t.Fatalf("tokens=%d want %d", got, want)
				}
				state, err := l.State(ctx, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				generation := int64(1)
				switch action {
				case "disable", "enable", "bind", "delete":
					generation = 2
				case "disable enable":
					generation = 3
				}
				if mutation == "delete" && allowed {
					generation++
				}
				if state.Generation != generation {
					t.Fatalf("generation=%d want %d", state.Generation, generation)
				}
			})
		}
	}
}

func TestInviteTransactionRecovery(t *testing.T) {
	for _, point := range []string{"before redemption", "after redemption", "after account insert", "commit", "after commit"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			codes, err := s.CreateInvites(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			switch point {
			case "before redemption":
				execSQL(t, s, `CREATE TRIGGER crash BEFORE UPDATE ON invites BEGIN SELECT RAISE(ABORT,'crash'); END`)
			case "after redemption":
				execSQL(t, s, `CREATE TRIGGER crash BEFORE INSERT ON accounts BEGIN SELECT RAISE(ABORT,'crash'); END`)
			case "after account insert":
				execSQL(t, s, `CREATE TRIGGER crash AFTER INSERT ON accounts BEGIN SELECT RAISE(ABORT,'crash'); END`)
			case "commit":
				execSQL(t, s, `CREATE TABLE deferred_failure (account_id TEXT REFERENCES accounts(id) DEFERRABLE INITIALLY DEFERRED)`)
				execSQL(t, s, `CREATE TRIGGER crash AFTER INSERT ON accounts BEGIN INSERT INTO deferred_failure VALUES ('missing'); END`)
			}
			first, err := s.SignInAppleWithInvite(ctx, "subject", "same@email", codes[0])
			if point != "after commit" {
				if err == nil {
					t.Fatal("injected failure ignored")
				}
				if countSQL(t, s, "SELECT count(*) FROM accounts") != 0 || countSQL(t, s, "SELECT count(*) FROM invites WHERE used_at IS NOT NULL") != 0 {
					t.Fatal("partial signup")
				}
				execSQL(t, s, "DROP TRIGGER crash")
			} else if err != nil {
				t.Fatal(err)
			}
			// Reopen the database to model losing the reply after a process crash.
			reopened, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			a, err := reopened.SignInAppleWithInvite(ctx, "subject", "changed@email", codes[0])
			if err != nil {
				t.Fatal(err)
			}
			if first.ID != "" && first.ID != a.ID {
				t.Fatal("created a second account")
			}
			again, err := reopened.SignInAppleWithInvite(ctx, "subject", "ignored", "not a code")
			if err != nil || again.ID != a.ID {
				t.Fatalf("retry: %+v %v", again, err)
			}
			if _, err := reopened.SignInAppleWithInvite(ctx, "other", "same@email", codes[0]); err != ErrInvite {
				t.Fatalf("stolen invite: %v", err)
			}
			if countSQL(t, s, "SELECT count(*) FROM accounts") != 1 || countSQL(t, s, "SELECT count(*) FROM invites WHERE used_by_sub = 'subject'") != 1 {
				t.Fatal("redemption mismatch")
			}
		})
	}
}

func TestInviteRules(t *testing.T) {
	for _, mode := range []string{"format", "zero", "negative", "empty subject", "invalid code", "disabled", "deleted", "batch rollback", "concurrent same", "concurrent different"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			codes, err := s.CreateInvites(ctx, 3)
			if err != nil {
				t.Fatal(err)
			}
			for _, code := range codes {
				if len(code) != 12 || strings.Trim(code, codeAlphabet) != "" {
					t.Fatalf("code %q", code)
				}
				if countSQL(t, s, "SELECT count(*) FROM invites WHERE code_hash=?", secretHash(code)) != 1 {
					t.Fatal("missing hash")
				}
				if countSQL(t, s, "SELECT count(*) FROM invites WHERE code_hash=?", []byte(code)) != 0 {
					t.Fatal("plaintext stored")
				}
			}
			switch mode {
			case "zero", "negative":
				n := 0
				if mode == "negative" {
					n = -1
				}
				if _, err := s.CreateInvites(ctx, n); err != ErrInvalid {
					t.Fatal(err)
				}
			case "empty subject":
				if _, err := s.SignInAppleWithInvite(ctx, "", "", codes[0]); err != ErrInvalid {
					t.Fatal(err)
				}
			case "invalid code":
				if _, err := s.SignInAppleWithInvite(ctx, "sub", "", "bad"); err != ErrInvite {
					t.Fatal(err)
				}
			case "disabled", "deleted":
				l := testLifecycle(t, s, time.Second)
				a, err := s.SignInAppleWithInvite(ctx, "sub", "", codes[0])
				if err != nil {
					t.Fatal(err)
				}
				if mode == "disabled" {
					err = l.Disable(ctx, a.ID)
				} else {
					_, err = l.Delete(ctx, a.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.SignInAppleWithInvite(ctx, "sub", "", codes[1]); err != ErrInactive {
					t.Fatal(err)
				}
				if countSQL(t, s, "SELECT count(*) FROM invites WHERE used_at IS NOT NULL") != 1 {
					t.Fatal("consumed retry code")
				}
			case "batch rollback":
				execSQL(t, s, `CREATE TRIGGER crash BEFORE INSERT ON invites WHEN (SELECT count(*) FROM invites) >= 4 BEGIN SELECT RAISE(ABORT,'crash'); END`)
				if codes, err := s.CreateInvites(ctx, 3); err == nil || codes != nil {
					t.Fatal("batch failure")
				}
				if countSQL(t, s, "SELECT count(*) FROM invites") != 3 {
					t.Fatal("partial batch")
				}
			case "concurrent same", "concurrent different":
				second, err := Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer second.Close()
				results := make(chan error, 2)
				for i, store := range []*Store{s, second} {
					go func(i int, store *Store) {
						sub := "sub"
						if mode == "concurrent different" {
							sub = fmt.Sprint(i)
						}
						_, err := store.SignInAppleWithInvite(ctx, sub, "", codes[0])
						results <- err
					}(i, store)
				}
				success := 0
				for i := 0; i < 2; i++ {
					err := <-results
					if err == nil {
						success++
					} else if err != ErrInvite {
						t.Fatal(err)
					}
				}
				want := 2
				if mode == "concurrent different" {
					want = 1
				}
				if success != want {
					t.Fatalf("success=%d", success)
				}
				if countSQL(t, s, "SELECT count(*) FROM accounts") != 1 {
					t.Fatal("duplicate account")
				}
			}
		})
	}
}

func TestAdminRequests(t *testing.T) {
	for _, kind := range []string{AdminDisable, AdminEnable, AdminDelete, AdminBindApple} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Millisecond)
			a := testAccount(t, s)
			tok, _ := testToken(t, s, a.ID)
			lease := testLease(t, l, a, tok)
			submitter, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer submitter.Close()
			argument := ""
			if kind == AdminBindApple {
				argument = "verified-sub"
			}
			id, err := submitter.Submit(ctx, kind, a.ID, argument)
			if err != nil {
				t.Fatal(err)
			}
			waited := make(chan AdminRequest, 1)
			failures := make(chan error, 1)
			go func() { r, err := submitter.Wait(ctx, id, time.Second); waited <- r; failures <- err }()
			// Two daemon ticks must never repeat the same transition.
			runs := make(chan error, 2)
			for i := 0; i < 2; i++ {
				go func() { runs <- l.RunPending(ctx) }()
			}
			for i := 0; i < 2; i++ {
				if err := <-runs; err != nil && !errors.Is(err, ErrDrainTimeout) {
					t.Fatal(err)
				}
			}
			r := <-waited
			if err := <-failures; err != nil {
				t.Fatal(err)
			}
			if r.ID != id || r.Kind != kind || r.AccountID != a.ID || r.Argument != argument || r.DoneAt == nil || r.Error != "" {
				t.Fatalf("result=%+v", r)
			}
			if err := lease.Commit(func(context.Context) error { t.Fatal("admin transition revived lease"); return nil }); err != ErrUnauthorized {
				t.Fatal(err)
			}
			state, err := l.State(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if state.Generation != 2 || state.CleanupPending != (kind == AdminDelete) {
				t.Fatalf("state=%+v", state)
			}
			if err := l.RunPending(ctx); err != nil {
				t.Fatal(err)
			}
			again, err := l.State(ctx, a.ID)
			if err != nil || again != state {
				t.Fatalf("replayed transition: %+v %v", again, err)
			}
			switch kind {
			case AdminDisable:
				if state.Status != StatusDisabled {
					t.Fatal(state)
				}
			case AdminDelete:
				if state.Status != StatusDeleted {
					t.Fatal(state)
				}
			case AdminBindApple:
				got, err := s.GetAccount(ctx, a.ID)
				if err != nil || got.AppleSub != argument {
					t.Fatal(got, err)
				}
			}
		})
	}
}

func TestAdminFailureRecovery(t *testing.T) {
	for _, point := range []string{"transition", "result", "after commit", "missing account", "conflicting binding", "cancelled"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			account := a.ID
			want := ""
			initialGeneration := int64(1)
			switch point {
			case "transition":
				execSQL(t, s, `CREATE TRIGGER crash BEFORE INSERT ON account_lifecycle BEGIN SELECT RAISE(ABORT,'private detail'); END`)
				want = "accounts: admin transition failed"
			case "result":
				execSQL(t, s, `CREATE TRIGGER crash BEFORE UPDATE OF done_at ON admin_requests BEGIN SELECT RAISE(ABORT,'crash'); END`)
			case "missing account":
				account = "ac_00000000000000000000"
				want = ErrNotFound.Error()
			case "conflicting binding":
				if err := l.BindAppleSub(ctx, a.ID, "existing"); err != nil {
					t.Fatal(err)
				}
				initialGeneration = 2
				want = ErrConflict.Error()
			}
			id, err := s.Submit(ctx, AdminBindApple, account, "new-sub")
			if err != nil {
				t.Fatal(err)
			}
			runCtx := ctx
			if point == "cancelled" {
				var cancel context.CancelFunc
				runCtx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err = l.RunPending(runCtx)
			if point == "result" || point == "cancelled" {
				if err == nil {
					t.Fatal("failure ignored")
				}
				r, err := readAdmin(ctx, s.read, id)
				if err != nil || r.DoneAt != nil {
					t.Fatal(r, err)
				}
				state, err := l.State(ctx, a.ID)
				if err != nil || state.Generation != initialGeneration {
					t.Fatal(state, err)
				}
				got, err := s.GetAccount(ctx, a.ID)
				if err != nil || got.AppleSub != "" {
					t.Fatal("partial binding", got, err)
				}
				if point == "result" {
					execSQL(t, s, "DROP TRIGGER crash")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if point == "after commit" || point == "result" || point == "cancelled" {
				if err := l.owner.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				next := testLifecycle(t, reopened, time.Second)
				if err := next.RunPending(ctx); err != nil {
					t.Fatal(err)
				}
			}
			r, err := s.Wait(ctx, id, time.Second)
			if err != nil || r.Error != want {
				t.Fatalf("result=%+v err=%v want=%s", r, err, want)
			}
			state, err := l.State(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := initialGeneration
			if want == "" {
				expected++
			}
			if state.Generation != expected {
				t.Fatalf("generation=%d want=%d", state.Generation, expected)
			}
			if point == "transition" {
				got, err := s.GetAccount(ctx, a.ID)
				if err != nil || got.AppleSub != "" {
					t.Fatal("partial transition", got, err)
				}
			}
		})
	}
}

func TestAdminValidationAndWait(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := testAccount(t, s)
	for _, tc := range []struct{ kind, account, arg string }{
		{"unknown", a.ID, ""}, {AdminDisable, "../bad", ""}, {AdminEnable, a.ID, "unexpected"}, {AdminDelete, a.ID, "unexpected"}, {AdminBindApple, a.ID, ""},
	} {
		t.Run(tc.kind+tc.account+tc.arg, func(t *testing.T) {
			if _, err := s.Submit(ctx, tc.kind, tc.account, tc.arg); err != ErrInvalid {
				t.Fatal(err)
			}
		})
	}
	id, err := s.Submit(ctx, AdminDisable, a.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		id      int64
		timeout time.Duration
		cancel  bool
		want    error
	}{
		{"no owner", id, 10 * time.Millisecond, false, context.DeadlineExceeded},
		{"missing", id + 1, time.Second, false, ErrNotFound},
		{"bad id", 0, time.Second, false, ErrInvalid},
		{"bad timeout", id, 0, false, ErrInvalid},
		{"cancel", id, time.Second, true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			if _, err := s.Wait(ctx, tc.id, tc.timeout); !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
		})
	}
	if countSQL(t, s, "SELECT count(*) FROM admin_requests WHERE done_at IS NULL") != 1 {
		t.Fatal("wait cancelled request")
	}
}

func TestAdminSharesAccountBarrier(t *testing.T) {
	for _, kind := range []string{AdminDisable, AdminEnable, AdminDelete, AdminBindApple} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			b := testAccount(t, s)
			tok, _ := testToken(t, s, a.ID)
			other, _ := testToken(t, s, b.ID)
			lease := testLease(t, l, a, tok)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			done := make(chan error, 1)
			go func() { done <- lease.Commit(func(context.Context) error { close(entered); <-release; return nil }) }()
			awaitSignal(t, entered)
			arg := ""
			if kind == AdminBindApple {
				arg = "sub"
			}
			id, err := s.Submit(ctx, kind, a.ID, arg)
			if err != nil {
				t.Fatal(err)
			}
			deadline, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			if err := l.RunPending(deadline); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			r, err := readAdmin(ctx, s.read, id)
			if err != nil || r.DoneAt != nil {
				t.Fatal("crossed callback", r, err)
			}
			unrelated := testLease(t, l, b, other)
			if err := unrelated.Commit(func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := l.RunPending(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCleanupHandleRecovery(t *testing.T) {
	for _, point := range []string{"marked", "drain", "close failure", "closed", "remove failure", "removed", "done failure", "done"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Millisecond)
			a, err := s.SignInApple(ctx, "sub", "")
			if err != nil {
				t.Fatal(err)
			}
			tok, _ := testToken(t, s, a.ID)
			lease := testLease(t, l, a, tok)
			c, err := l.Delete(ctx, a.ID)
			if !errors.Is(err, ErrDrainTimeout) || c == nil || c.AccountID != a.ID || c.AppleRevocationID == 0 {
				t.Fatal(c, err)
			}
			if err := c.Done(ctx); err != ErrInvalid {
				t.Fatal("early Done", err)
			}
			if err := c.Close(ctx, func(context.Context) error { t.Fatal("close before drain"); return nil }); err != ErrInvalid {
				t.Fatal(err)
			}
			if err := c.Drain(ctx); !errors.Is(err, ErrDrainTimeout) {
				t.Fatal(err)
			}
			lease.Done()
			failed := errors.New("injected filesystem failure")
			closed, removed := 0, 0
			if point != "marked" {
				if err := c.Drain(ctx); err != nil {
					t.Fatal(err)
				}
				if err := c.Remove(ctx, func(context.Context) error { t.Fatal("remove before close"); return nil }); err != ErrInvalid {
					t.Fatal(err)
				}
			}
			if point != "marked" && point != "drain" {
				err = c.Close(ctx, func(context.Context) error {
					closed++
					if point == "close failure" {
						return failed
					}
					return nil
				})
				if point == "close failure" {
					if err != failed {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if point == "remove failure" || point == "removed" || point == "done failure" || point == "done" {
				err = c.Remove(ctx, func(context.Context) error {
					removed++
					if point == "remove failure" {
						return failed
					}
					return nil
				})
				if point == "remove failure" {
					if err != failed {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if point == "done failure" {
				execSQL(t, s, `CREATE TRIGGER crash BEFORE UPDATE OF cleanup_pending ON account_lifecycle BEGIN SELECT RAISE(ABORT,'crash'); END`)
				if err := c.Done(ctx); err == nil {
					t.Fatal("Done failure ignored")
				}
				execSQL(t, s, "DROP TRIGGER crash")
			}
			if point == "done" {
				for i := 0; i < 2; i++ {
					if err := c.Done(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.Close(ctx, func(context.Context) error { t.Fatal("repeated close"); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.owner.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			next := testLifecycle(t, reopened, time.Second)
			pending, err := next.PendingCleanups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if point == "done" {
				want = 0
			}
			if len(pending) != want {
				t.Fatalf("pending=%d want=%d", len(pending), want)
			}
			for _, work := range pending {
				if work.AccountID != a.ID || work.AppleRevocationID != c.AppleRevocationID {
					t.Fatal("lost metadata")
				}
				if err := work.Drain(ctx); err != nil {
					t.Fatal(err)
				}
				if err := work.Close(ctx, func(context.Context) error { closed++; return nil }); err != nil {
					t.Fatal(err)
				}
				if err := work.Remove(ctx, func(context.Context) error { removed++; return nil }); err != nil {
					t.Fatal(err)
				}
				if err := work.Done(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if closed == 0 || removed == 0 {
				t.Fatal("skipped caller teardown")
			}
			pending, err = next.PendingCleanups(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatal(pending, err)
			}
			apple, err := s.PendingAppleRevocations(ctx)
			if err != nil || len(apple) != 1 {
				t.Fatal("cleanup cleared Apple obligation", apple, err)
			}
		})
	}
}

func TestCleanupTransactionRollback(t *testing.T) {
	for _, table := range []string{"apple_revocations", "account_lifecycle"} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a, err := s.SignInApple(ctx, "subject", "")
			if err != nil {
				t.Fatal(err)
			}
			_, plain := testToken(t, s, a.ID)
			execSQL(t, s, "CREATE TRIGGER crash BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'crash'); END")
			c, err := l.Delete(ctx, a.ID)
			if err == nil || c != nil {
				t.Fatal("partial delete", c, err)
			}
			state, err := l.State(ctx, a.ID)
			if err != nil || state.Status != StatusActive || state.Generation != 1 || state.CleanupPending {
				t.Fatal(state, err)
			}
			if _, _, _, err := s.Resolve(ctx, plain); err != nil {
				t.Fatal(err)
			}
			pending, err := l.PendingCleanups(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatal(pending, err)
			}
			if countSQL(t, s, "SELECT count(*) FROM apple_revocations") != 0 {
				t.Fatal("partial Apple obligation")
			}
		})
	}
}
