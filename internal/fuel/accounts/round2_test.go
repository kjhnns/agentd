package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPKeySourceUncooperativeTransport(t *testing.T) {
	key := rsaKey(t)
	body := jwksBody(t, jwk(&key.PublicKey, "known"))
	var calls atomic.Int64
	var clock atomic.Int64
	clock.Store(testNow.UnixNano())
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	source := NewHTTPKeySource(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 2 {
			close(entered)
			<-release // Deliberately ignore the request context.
		}
		return response(200, body), nil
	}))
	source.now = func() time.Time { return time.Unix(0, clock.Load()) }
	if _, err := source.Key(context.Background(), "known"); err != nil {
		t.Fatal(err)
	}
	clock.Store(testNow.Add(time.Minute).UnixNano())
	backgroundDone := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := source.Key(context.Background(), "unknown")
		backgroundDone <- err
	}()
	awaitSignal(t, entered)
	for _, tc := range []struct {
		name   string
		cached bool
		cancel bool
		want   error
	}{
		{"caller deadline", false, false, context.DeadlineExceeded},
		{"caller cancellation", false, true, context.Canceled},
		{"cached read", true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			kid := "unknown"
			if tc.cached {
				kid = "known"
			}
			_, err := source.Key(ctx, kid)
			if err != tc.want {
				t.Fatalf("Key = %v, want %v", err, tc.want)
			}
		})
	}
	select {
	case err := <-backgroundDone:
		if err != context.DeadlineExceeded {
			t.Fatalf("background waiter = %v", err)
		}
		if elapsed := time.Since(start); elapsed < 14*time.Second || elapsed > 18*time.Second {
			t.Fatalf("wait = %s", elapsed)
		}
	case <-time.After(18 * time.Second):
		t.Fatal("background waiter stranded")
	}
	source.mu.Lock()
	refresh := source.refresh
	source.mu.Unlock()
	if refresh == nil {
		t.Fatal("released the occupied fetch slot")
	}
	clock.Store(testNow.Add(time.Hour).UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := source.Key(ctx, "another-unknown"); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("overlapping fetches: %d", calls.Load())
	}
	unblock()
	awaitSignal(t, refresh.done)
	if _, err := source.Key(context.Background(), "another-unknown"); err == nil || calls.Load() != 2 {
		t.Fatalf("cooldown after transport exit: %v, calls %d", err, calls.Load())
	}
}

func awaitCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("condition did not become true")
		}
	}
}

func TestReadPoolDuringConcurrentResolve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.now = func() time.Time { return testNow }
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	a := testAccount(t, s)
	_, stale := testToken(t, s, a.ID)
	recentToken, recent := testToken(t, s, a.ID)
	execSQL(t, s, "UPDATE tokens SET last_used_at = ? WHERE id = ?", stamp(testNow), recentToken.ID)
	code := testCode(t, s, a.ID, PurposeTelegram)
	if _, err = s.RedeemTelegramCode(context.Background(), code, 123); err != nil {
		t.Fatal(err)
	}
	tx, err := writer.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	first := make(chan error, 1)
	go func() { _, _, _, err := s.Resolve(context.Background(), stale); first <- err }()
	awaitCondition(t, func() bool { return s.db.Stats().InUse == 1 })
	for _, tc := range []struct {
		name string
		read func(context.Context) error
	}{
		{"recent resolver", func(ctx context.Context) error { _, _, _, err := s.Resolve(ctx, recent); return err }},
		{"account", func(ctx context.Context) error { _, err := s.GetAccount(ctx, a.ID); return err }},
		{"accounts", func(ctx context.Context) error { _, err := s.ListAccounts(ctx); return err }},
		{"tokens", func(ctx context.Context) error { _, err := s.ListTokens(ctx, a.ID); return err }},
		{"telegram", func(ctx context.Context) error { _, err := s.ResolveTelegram(ctx, 123); return err }},
		{"usage", func(ctx context.Context) error { _, err := s.GetUsage(ctx, a.ID, "2026-11-25"); return err }},
		{"quota", func(ctx context.Context) error { return s.CheckQuota(ctx, a.ID, "2026-11-25", Limits{}) }},
		{"revocations", func(ctx context.Context) error { _, err := s.PendingAppleRevocations(ctx); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if err := tc.read(ctx); err != nil {
				t.Fatalf("read behind blocked writer: %v", err)
			}
		})
	}
	select {
	case err := <-first:
		t.Fatalf("writer no longer blocked: %v", err)
	default:
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = <-first; err != nil {
		t.Fatalf("stale resolver = %v", err)
	}
	for _, tc := range []string{"first connection", "second connection"} {
		t.Run(tc, func(t *testing.T) {
			conn, err := s.read.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			if _, err := conn.ExecContext(context.Background(), "UPDATE accounts SET email = 'bad'"); err == nil {
				t.Fatal("read pool permits writes")
			}
		})
	}
}

func TestResolveSnapshotTimestampRace(t *testing.T) {
	for _, change := range []string{"revoke", "disable", "delete"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accounts.sqlite")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			other, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			a := testAccount(t, s)
			token, plain := testToken(t, s, a.ID)
			// Resolve asks for the time only after it has read the credential.
			s.now = func() time.Time {
				var err error
				switch change {
				case "revoke":
					err = other.RevokeToken(context.Background(), a.ID, token.ID)
				case "disable":
					err = testControls(t, other).Disable(context.Background(), a.ID)
				case "delete":
					err = testControls(t, other).Delete(context.Background(), a.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				return testNow
			}
			got, scope, id, err := s.Resolve(context.Background(), plain)
			if err != nil || got.ID != a.ID || got.Status != StatusActive || scope != ScopeFull || id != token.ID {
				t.Fatalf("earlier snapshot = %+v, %s, %s, %v", got, scope, id, err)
			}
			tokens, err := s.ListTokens(context.Background(), a.ID)
			if err != nil || len(tokens) != 1 || tokens[0].LastUsedAt != nil {
				t.Fatalf("timestamp changed: %+v, %v", tokens, err)
			}
			if _, _, _, err = s.Resolve(context.Background(), plain); !errors.Is(err, ErrUnauthorized) {
				t.Fatal(fmt.Sprint(err))
			}
		})
	}
}
