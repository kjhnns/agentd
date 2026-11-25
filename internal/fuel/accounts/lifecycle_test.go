package accounts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLifecycle(t *testing.T, s *Store, timeout time.Duration) *Lifecycle {
	t.Helper()
	if l := s.lifecycle.Load(); l != nil {
		return l
	}
	owner, err := AcquireOwner(filepath.Dir(s.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close() })
	l, err := NewLifecycle(context.Background(), s, owner, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func testLease(t *testing.T, l *Lifecycle, a Account, token Token) *Lease {
	t.Helper()
	lease, err := l.Begin(context.Background(), a.ID, token.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Done)
	return lease
}

func TestLifecycleOptIn(t *testing.T) {
	s := testStore(t)
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			if enabled {
				l := testLifecycle(t, s, time.Second)
				again := testLifecycle(t, s, 2*time.Second)
				if l != again {
					t.Fatal("created a second coordinator on the same store")
				}
			}
			want := 0
			if enabled {
				want = 2
			}
			if got := countSQL(t, s, "SELECT count(*) FROM sqlite_master WHERE name IN ('account_lifecycle', 'lifecycle_owner')"); got != want {
				t.Fatalf("control tables = %d", got)
			}
			if got := countSQL(t, s, "PRAGMA user_version"); got != 2 {
				t.Fatalf("changed ordinary schema version: %d", got)
			}
		})
	}
	for _, tc := range []struct {
		store   *Store
		timeout time.Duration
	}{{nil, time.Second}, {s, 0}, {s, -time.Second}} {
		if _, err := NewLifecycle(context.Background(), tc.store, nil, tc.timeout); err != ErrInvalid {
			t.Fatalf("constructor = %v", err)
		}
	}
}

func TestLifecycleAuthorization(t *testing.T) {
	for _, state := range []string{"active", "disabled", "deleted", "revoked", "foreign token", "missing account", "bad account", "missing token", "cancelled", "old generation"} {
		t.Run(state, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var err error
			switch state {
			case "disabled":
				err = testControls(t, s).Disable(ctx, a.ID)
			case "deleted":
				err = testControls(t, s).Delete(ctx, a.ID)
			case "revoked":
				err = s.RevokeToken(ctx, a.ID, token.ID)
			case "foreign token":
				other := testAccount(t, s)
				token, _ = testToken(t, s, other.ID)
			case "missing account":
				a.ID = "ac_00000000000000000000"
			case "bad account":
				a.ID = "../bad"
			case "missing token":
				token.ID = "missing"
			case "cancelled":
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			var lease *Lease
			if state == "old generation" {
				lease, err = l.BeginGeneration(ctx, a.ID, token.ID, 99)
			} else {
				lease, err = l.Begin(ctx, a.ID, token.ID)
			}
			if state != "active" {
				if err != ErrUnauthorized || lease != nil {
					t.Fatalf("Begin = %v, %v", lease, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if lease.Generation() != 1 {
				t.Fatal("initial generation")
			}
			lease.Done()
			lease.Done()
			if err = lease.Commit(func(context.Context) error { t.Fatal("finished lease committed"); return nil }); err != ErrUnauthorized {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleRaceOrders(t *testing.T) {
	for _, transition := range []string{"disable", "delete", "revoke"} {
		for _, first := range []string{"commit", "transition"} {
			t.Run(transition+"/"+first, func(t *testing.T) {
				s := testStore(t)
				l := testLifecycle(t, s, time.Second)
				a := testAccount(t, s)
				token, plain := testToken(t, s, a.ID)
				lease := testLease(t, l, a, token)
				change := func(ctx context.Context) error {
					switch transition {
					case "disable":
						return testControls(t, s).Disable(ctx, a.ID)
					case "delete":
						return testControls(t, s).Delete(ctx, a.ID)
					default:
						return s.RevokeToken(ctx, a.ID, token.ID)
					}
				}
				var committed atomic.Bool
				if first == "commit" {
					entered, release := make(chan struct{}), make(chan struct{})
					var releaseOnce sync.Once
					unblock := func() { releaseOnce.Do(func() { close(release) }) }
					defer unblock()
					commitDone := make(chan error, 1)
					go func() {
						commitDone <- lease.Commit(func(context.Context) error { close(entered); <-release; committed.Store(true); return nil })
					}()
					awaitSignal(t, entered)
					ctx := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
					transitionDone := make(chan error, 1)
					go func() { transitionDone <- change(ctx) }()
					awaitSignal(t, ctx.waiting)
					select {
					case err := <-transitionDone:
						t.Fatalf("transition crossed commit: %v", err)
					default:
					}
					// Even an early Done cannot release a running callback.
					lease.Done()
					unblock()
					if err := <-commitDone; err != nil {
						t.Fatalf("known commit changed outcome: %v", err)
					}
					if err := <-transitionDone; err != nil {
						t.Fatal(err)
					}
					if !committed.Load() {
						t.Fatal("commit lost")
					}
				} else {
					transitionDone := make(chan error, 1)
					go func() { transitionDone <- change(context.Background()) }()
					awaitSignal(t, lease.Context().Done())
					if err := lease.Commit(func(context.Context) error { committed.Store(true); return nil }); err != ErrUnauthorized {
						t.Fatalf("late commit = %v", err)
					}
					if err := <-transitionDone; err != nil {
						t.Fatal(err)
					}
					if committed.Load() {
						t.Fatal("late write")
					}
				}
				if _, _, _, err := s.Resolve(context.Background(), plain); err != ErrUnauthorized {
					t.Fatalf("Resolve after transition = %v", err)
				}
				state, err := l.State(context.Background(), a.ID)
				if err != nil {
					t.Fatal(err)
				}
				wantGeneration := int64(2)
				if transition == "revoke" {
					wantGeneration = 1
				}
				if state.Generation != wantGeneration || state.CleanupPending != (transition == "delete") {
					t.Fatalf("state = %+v", state)
				}
			})
		}
	}
}

func TestLifecycleDrainDeadline(t *testing.T) {
	for _, transition := range []string{"disable", "delete"} {
		for _, budget := range []string{"coordinator deadline", "caller deadline"} {
			t.Run(transition+"/"+budget, func(t *testing.T) {
				s := testStore(t)
				l := testLifecycle(t, s, 40*time.Millisecond)
				a := testAccount(t, s)
				token, _ := testToken(t, s, a.ID)
				lease := testLease(t, l, a, token)
				ctx := context.Background()
				if budget == "caller deadline" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
					defer cancel()
				}
				start := time.Now()
				var err error
				if transition == "disable" {
					err = l.Disable(ctx, a.ID)
				} else {
					_, err = l.Delete(ctx, a.ID)
				}
				if !errors.Is(err, ErrDrainTimeout) || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("drain = %v", err)
				}
				if time.Since(start) > time.Second {
					t.Fatal("unbounded drain")
				}
				if lease.Context().Err() != context.Canceled {
					t.Fatal("lease was not cancelled")
				}
				state, err := l.State(context.Background(), a.ID)
				if err != nil || state.Status == StatusActive || state.Generation != 2 {
					t.Fatalf("mark rolled back: %+v %v", state, err)
				}
				if transition == "delete" {
					err := l.Cleanup(context.Background(), a.ID, func(context.Context) error { t.Fatal("removed files under a holder"); return nil })
					if !errors.Is(err, ErrDrainTimeout) {
						t.Fatalf("cleanup = %v", err)
					}
					lease.Done()
					calls := 0
					for i := 0; i < 2; i++ {
						if err = l.Cleanup(context.Background(), a.ID, func(context.Context) error { calls++; return nil }); err != nil {
							t.Fatal(err)
						}
					}
					if calls != 1 {
						t.Fatalf("cleanup called %d times", calls)
					}
				} else {
					if err := testControls(t, s).Enable(context.Background(), a.ID); err != nil {
						t.Fatal(err)
					}
					if err := lease.Commit(func(context.Context) error { t.Fatal("revived old work"); return nil }); err != ErrUnauthorized {
						t.Fatal(err)
					}
					fresh := testLease(t, l, a, token)
					if fresh.Generation() != 3 {
						t.Fatal("enable restored generation")
					}
				}
			})
		}
	}
}

func TestLifecycleRestartFencing(t *testing.T) {
	for _, transition := range []string{"restart only", "disable then enable", "delete", "failed cleanup"} {
		t.Run(transition, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accounts.sqlite")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			l := testLifecycle(t, s, 10*time.Millisecond)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			old := testLease(t, l, a, token)
			if transition == "disable then enable" {
				if err := l.Disable(context.Background(), a.ID); !errors.Is(err, ErrDrainTimeout) {
					t.Fatal(err)
				}
				if err := l.Enable(context.Background(), a.ID); err != nil {
					t.Fatal(err)
				}
			} else if transition == "delete" || transition == "failed cleanup" {
				if _, err := l.Delete(context.Background(), a.ID); !errors.Is(err, ErrDrainTimeout) {
					t.Fatal(err)
				}
				if transition == "failed cleanup" {
					old.Done()
					want := errors.New("files busy")
					if err := l.Cleanup(context.Background(), a.ID, func(context.Context) error { return want }); err != want {
						t.Fatal(err)
					}
				}
			}
			// Release the process lock while retaining the old lease to prove fencing.
			if err := l.owner.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			next := testLifecycle(t, reopened, time.Second)
			if err := old.Commit(func(context.Context) error { t.Fatal("old owner committed"); return nil }); err != ErrUnauthorized {
				t.Fatalf("old lease = %v", err)
			}
			if _, err := l.Begin(context.Background(), a.ID, token.ID); err != ErrUnauthorized {
				t.Fatalf("old coordinator admitted work: %v", err)
			}
			for _, change := range []func(context.Context, string) error{l.Disable, l.Enable, func(ctx context.Context, id string) error { _, err := l.Delete(ctx, id); return err }} {
				if err := change(context.Background(), a.ID); err != ErrUnauthorized {
					t.Fatalf("old coordinator changed status: %v", err)
				}
			}
			lease, err := next.BeginGeneration(context.Background(), a.ID, token.ID, old.Generation())
			if transition == "restart only" {
				if err != nil {
					t.Fatal(err)
				}
				lease.Done()
			} else if err != ErrUnauthorized {
				t.Fatalf("resumed old durable work: %v", err)
			}
			state, err := next.State(context.Background(), a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if transition == "delete" || transition == "failed cleanup" {
				if !state.CleanupPending {
					t.Fatal("lost cleanup obligation")
				}
				called := false
				if err := next.Cleanup(context.Background(), a.ID, func(context.Context) error { called = true; return nil }); err != nil || !called {
					t.Fatalf("restart cleanup: %v", err)
				}
			}
		})
	}
}

func TestLifecycleManyAccounts(t *testing.T) {
	for _, held := range []string{"commit", "drain"} {
		t.Run(held, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, 5*time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			lease := testLease(t, l, a, token)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			heldDone := make(chan error, 1)
			if held == "commit" {
				go func() {
					heldDone <- lease.Commit(func(context.Context) error { close(entered); <-release; return nil })
				}()
				awaitSignal(t, entered)
			} else {
				go func() { _, err := l.Delete(context.Background(), a.ID); heldDone <- err }()
				awaitSignal(t, lease.Context().Done())
			}
			const count = 32
			results := make(chan error, count)
			for i := 0; i < count; i++ {
				other := testAccount(t, s)
				credential, _ := testToken(t, s, other.ID)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					work, err := l.Begin(ctx, other.ID, credential.ID)
					if err == nil {
						err = work.Commit(func(context.Context) error { return nil })
					}
					if err == nil {
						err = testControls(t, s).Disable(ctx, other.ID)
					}
					results <- err
				}()
			}
			for i := 0; i < count; i++ {
				if err := <-results; err != nil {
					t.Fatalf("independent account blocked: %v", err)
				}
			}
			select {
			case err := <-heldDone:
				t.Fatalf("held work exited: %v", err)
			default:
			}
			unblock()
			lease.Done()
			if err := <-heldDone; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleCancellationAndCommitResults(t *testing.T) {
	for _, mode := range []string{"cancel before commit", "cancel while waiting", "commit failure", "commit success", "transition deadline"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lease, err := l.Begin(ctx, a.ID, token.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			if mode == "cancel before commit" {
				cancel()
			}
			if mode == "cancel while waiting" || mode == "transition deadline" {
				b := l.barrier(a.ID)
				if err := b.lock(context.Background()); err != nil {
					t.Fatal(err)
				}
				if mode == "transition deadline" {
					deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
					_, err := l.Delete(deadline, a.ID)
					stop()
					b.unlock()
					if err != context.DeadlineExceeded {
						t.Fatalf("lock deadline: %v", err)
					}
					state, err := l.State(context.Background(), a.ID)
					if err != nil || state.Status != StatusActive {
						t.Fatalf("mark crossed locked commit: %+v, %v", state, err)
					}
					return
				}
				done := make(chan error, 1)
				go func() {
					done <- lease.Commit(func(context.Context) error { t.Error("cancelled callback ran"); return nil })
				}()
				cancel()
				if err := <-done; err != ErrUnauthorized {
					t.Fatal(err)
				}
				b.unlock()
				return
			}
			want := error(nil)
			if mode == "commit failure" {
				want = errors.New("transaction failed")
			}
			called := false
			err = lease.Commit(func(context.Context) error { called = true; return want })
			if mode == "cancel before commit" {
				if err != ErrUnauthorized || called {
					t.Fatalf("cancelled commit: %v, %t", err, called)
				}
			} else if err != want || !called {
				t.Fatalf("callback outcome: %v, %t", err, called)
			}
			if err = lease.Commit(func(context.Context) error { t.Fatal("second commit ran"); return nil }); err != ErrUnauthorized {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleTransitionRollback(t *testing.T) {
	for _, transition := range []string{"disable", "delete"} {
		t.Run(transition, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, plain := testToken(t, s, a.ID)
			lease := testLease(t, l, a, token)
			code := testCode(t, s, a.ID, PurposeTelegram)
			execSQL(t, s, "CREATE TRIGGER fail_control BEFORE INSERT ON account_lifecycle BEGIN SELECT RAISE(ABORT, 'control failure'); END")
			var err error
			if transition == "disable" {
				err = l.Disable(context.Background(), a.ID)
			} else {
				_, err = l.Delete(context.Background(), a.ID)
			}
			if err == nil {
				t.Fatal("transition ignored metadata failure")
			}
			state, err := l.State(context.Background(), a.ID)
			if err != nil || state.Status != StatusActive || state.Generation != 1 || state.CleanupPending {
				t.Fatalf("partial transition: %+v, %v", state, err)
			}
			if lease.Context().Err() != nil {
				t.Fatal("failed transition cancelled work")
			}
			if _, _, _, err := s.Resolve(context.Background(), plain); err != nil {
				t.Fatal("token revoked on rollback")
			}
			if _, err := s.RedeemLinkCode(context.Background(), code, PurposeTelegram); err != nil {
				t.Fatal("code removed on rollback")
			}
			if err := lease.Commit(func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleDrainDoesNotCancelNewGeneration(t *testing.T) {
	for _, finish := range []string{"Done", "Commit"} {
		t.Run(finish, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			old := testLease(t, l, a, token)
			done := make(chan error, 1)
			go func() { done <- l.Disable(context.Background(), a.ID) }()
			awaitSignal(t, old.Context().Done())
			if err := l.Enable(context.Background(), a.ID); err != nil {
				t.Fatal(err)
			}
			fresh := testLease(t, l, a, token)
			if finish == "Done" {
				old.Done()
			} else if err := old.Commit(func(context.Context) error { t.Fatal("old write ran"); return nil }); err != ErrUnauthorized {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if fresh.Context().Err() != nil {
				t.Fatal("drain cancelled new work")
			}
			if err := fresh.Commit(func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleTokenRevocationIsolation(t *testing.T) {
	for _, revoke := range []string{"same token", "other token"} {
		t.Run(revoke, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			other, _ := testToken(t, s, a.ID)
			lease := testLease(t, l, a, token)
			target := token.ID
			if revoke == "other token" {
				target = other.ID
			}
			if err := s.RevokeToken(context.Background(), a.ID, target); err != nil {
				t.Fatal(err)
			}
			called := false
			err := lease.Commit(func(context.Context) error { called = true; return nil })
			if revoke == "same token" {
				if err != ErrUnauthorized || called {
					t.Fatalf("revoked token = %v, %t", err, called)
				}
			} else if err != nil || !called {
				t.Fatalf("unrelated token = %v, %t", err, called)
			}
		})
	}
}

func TestLifecycleCredentialMutationsShareLock(t *testing.T) {
	for _, operation := range []string{"bind apple", "create token", "revoke token", "create code", "consume code", "web code", "telegram replace", "telegram unlink"} {
		t.Run(operation, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			other := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			webCode := testCode(t, s, a.ID, PurposeWeb)
			linkCode := testCode(t, s, a.ID, PurposeTelegram)
			if _, err := s.RedeemTelegramCode(context.Background(), linkCode, 123); err != nil {
				t.Fatal(err)
			}
			replacement := testCode(t, s, other.ID, PurposeTelegram)
			change := func(ctx context.Context) error {
				switch operation {
				case "bind apple":
					return testControls(t, s).BindAppleSub(ctx, a.ID, "subject")
				case "create token":
					_, _, err := s.CreateToken(ctx, a.ID, "new", KindAPI, ScopeRead)
					return err
				case "revoke token":
					return s.RevokeToken(ctx, a.ID, token.ID)
				case "create code":
					_, err := s.CreateLinkCode(ctx, a.ID, PurposeWeb)
					return err
				case "consume code":
					_, err := s.RedeemLinkCode(ctx, code, PurposeTelegram)
					return err
				case "web code":
					_, _, err := s.RedeemWebCode(ctx, webCode, "browser", ScopeRead)
					return err
				case "telegram replace":
					_, err := s.RedeemTelegramCode(ctx, replacement, 123)
					return err
				default:
					return s.UnlinkTelegram(ctx, a.ID, 123)
				}
			}
			lease := testLease(t, l, a, token)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			done := make(chan error, 1)
			go func() { done <- lease.Commit(func(context.Context) error { close(entered); <-release; return nil }) }()
			awaitSignal(t, entered)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if err := change(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("control write crossed commit lock: %v", err)
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := change(context.Background()); err != nil {
				t.Fatalf("control write after commit: %v", err)
			}
		})
	}
}

func TestLifecycleCallbackControlWrites(t *testing.T) {
	for _, operation := range []string{"create", "revoke", "bind", "code", "disable", "enable", "delete", "cleanup", "unlink", "foreign account"} {
		t.Run(operation, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			token, _ := testToken(t, s, a.ID)
			target, _ := testToken(t, s, a.ID)
			other := testAccount(t, s)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			lease, err := l.Begin(ctx, a.ID, token.ID)
			if err != nil {
				t.Fatal(err)
			}
			var saved context.Context
			err = lease.Commit(func(ctx context.Context) error {
				saved = context.WithoutCancel(ctx)
				switch operation {
				case "create":
					_, _, err := s.CreateToken(ctx, a.ID, "new", KindAPI, ScopeRead)
					return err
				case "revoke":
					return s.RevokeToken(ctx, a.ID, target.ID)
				case "bind":
					return testControls(t, s).BindAppleSub(ctx, a.ID, "subject")
				case "code":
					_, err := s.CreateLinkCode(ctx, a.ID, PurposeWeb)
					return err
				case "disable":
					return testControls(t, s).Disable(ctx, a.ID)
				case "enable":
					return testControls(t, s).Enable(ctx, a.ID)
				case "delete":
					return testControls(t, s).Delete(ctx, a.ID)
				case "cleanup":
					return l.Cleanup(ctx, a.ID, func(context.Context) error { return nil })
				case "unlink":
					return s.UnlinkTelegram(ctx, a.ID, 123)
				default:
					_, _, err := s.CreateToken(ctx, other.ID, "new", KindAPI, ScopeRead)
					return err
				}
			})
			want := error(nil)
			switch operation {
			case "disable", "enable", "delete", "cleanup", "unlink", "foreign account":
				want = ErrInvalid
			}
			if err != want {
				t.Fatalf("callback control write: %v, want %v", err, want)
			}
			if _, _, err := s.CreateToken(saved, a.ID, "late", KindAPI, ScopeRead); err != ErrInvalid {
				t.Fatalf("reused callback context: %v", err)
			}
		})
	}
}

// Existing behavioral tests exercise status changes through the required owner.
type testControl struct{ l *Lifecycle }

func testControls(t *testing.T, s *Store) testControl {
	t.Helper()
	return testControl{testLifecycle(t, s, time.Second)}
}
func (c testControl) Disable(ctx context.Context, id string) error { return c.l.Disable(ctx, id) }
func (c testControl) Enable(ctx context.Context, id string) error  { return c.l.Enable(ctx, id) }
func (c testControl) BindAppleSub(ctx context.Context, id, sub string) error {
	return c.l.BindAppleSub(ctx, id, sub)
}
func (c testControl) Delete(ctx context.Context, id string) error {
	_, err := c.l.Delete(ctx, id)
	return err
}
func (c testControl) DeleteWithApple(ctx context.Context, id, code string, client AppleRevoker) error {
	return c.l.store.DeleteWithApple(ctx, id, code, client)
}
