package accounts

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTokenLifetimes(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		lifetime   []time.Duration
		want       time.Duration
		invalid    bool
	}{
		{"default web", KindWeb, nil, DefaultWebTokenLifetime, false},
		{"zero web", KindWeb, []time.Duration{0}, DefaultWebTokenLifetime, false},
		{"short web", KindWeb, []time.Duration{time.Hour}, time.Hour, false},
		{"capped web", KindWeb, []time.Duration{365 * 24 * time.Hour}, MaxWebTokenLifetime, false},
		{"app", KindApp, nil, 0, false}, {"api", KindAPI, nil, 0, false},
		{"negative", KindWeb, []time.Duration{-1}, 0, true},
		{"multiple", KindWeb, []time.Duration{time.Hour, time.Hour}, 0, true},
		{"app lifetime", KindApp, []time.Duration{time.Hour}, 0, true},
		{"api lifetime", KindAPI, []time.Duration{0}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			token, plain, err := s.CreateToken(ctx, a.ID, "test", tc.kind, ScopeFull, tc.lifetime...)
			if tc.invalid {
				if err != ErrInvalid || plain != "" || countSQL(t, s, "SELECT count(*) FROM tokens") != 0 {
					t.Fatalf("invalid creation = %+v, %v", token, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if token.ExpiresAt != nil {
					t.Fatal("non-web token expires")
				}
			} else if token.ExpiresAt == nil || !token.ExpiresAt.Equal(testNow.Add(tc.want)) {
				t.Fatalf("expiry = %v", token.ExpiresAt)
			}
			listed, err := s.ListTokens(ctx, a.ID)
			if err != nil || len(listed) != 1 {
				t.Fatalf("metadata = %+v, %v", listed, err)
			}
			if tc.want != 0 && (listed[0].ExpiresAt == nil || !listed[0].ExpiresAt.Equal(*token.ExpiresAt)) {
				t.Fatal("expiry metadata lost")
			}
			if tc.want == 0 {
				s.now = func() time.Time { return testNow.Add(365 * 24 * time.Hour) }
				if _, _, _, err := s.Resolve(ctx, plain); err != nil {
					t.Fatal(err)
				}
			} else {
				s.now = func() time.Time { return testNow.Add(tc.want) }
				if _, _, _, err := s.Resolve(ctx, plain); err != ErrUnauthorized {
					t.Fatalf("expiry boundary = %v", err)
				}
			}
		})
	}
}

func TestWebTokenRenewal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lifetime time.Duration
		uses     []time.Duration
		want     []time.Duration
	}{
		{"daily", 0, []time.Duration{0, time.Hour, 24*time.Hour - time.Nanosecond, 24 * time.Hour, 25 * time.Hour, 48 * time.Hour}, []time.Duration{30 * 24 * time.Hour, 30 * 24 * time.Hour, 30 * 24 * time.Hour, 31 * 24 * time.Hour, 31 * 24 * time.Hour, 32 * 24 * time.Hour}},
		{"custom", 3 * 24 * time.Hour, []time.Duration{24 * time.Hour, 25 * time.Hour, 48 * time.Hour}, []time.Duration{4 * 24 * time.Hour, 4 * 24 * time.Hour, 5 * 24 * time.Hour}},
		{"absolute cap", 0, []time.Duration{29 * 24 * time.Hour, 58 * 24 * time.Hour, 87 * 24 * time.Hour, 89 * 24 * time.Hour}, []time.Duration{59 * 24 * time.Hour, 88 * 24 * time.Hour, 90 * 24 * time.Hour, 90 * 24 * time.Hour}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			_, plain, err := s.CreateToken(ctx, a.ID, "browser", KindWeb, ScopeFull, tc.lifetime)
			if err != nil {
				t.Fatal(err)
			}
			for i, elapsed := range tc.uses {
				now := testNow.Add(elapsed)
				s.now = func() time.Time { return now }
				if _, _, _, err := s.Resolve(ctx, plain); err != nil {
					t.Fatalf("use %v: %v", elapsed, err)
				}
				listed, err := s.ListTokens(ctx, a.ID)
				if err != nil || len(listed) != 1 || listed[0].ExpiresAt == nil || !listed[0].ExpiresAt.Equal(testNow.Add(tc.want[i])) {
					t.Fatalf("use %v metadata = %+v, %v; want %v", elapsed, listed, err, testNow.Add(tc.want[i]))
				}
			}
			s.now = func() time.Time { return testNow.Add(MaxWebTokenLifetime) }
			if _, _, _, err := s.Resolve(ctx, plain); err != ErrUnauthorized {
				t.Fatalf("cap = %v", err)
			}
		})
	}
}

func TestWebExpiryAtLeaseCommit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    error
	}{
		{"before", time.Hour - time.Nanosecond, nil}, {"at expiry", time.Hour, ErrUnauthorized}, {"after", 2 * time.Hour, ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			ctx := context.Background()
			token, _, err := s.CreateToken(ctx, a.ID, "browser", KindWeb, ScopeFull, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := l.Begin(ctx, a.ID, token.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			s.now = func() time.Time { return testNow.Add(tc.elapsed) }
			called := false
			err = lease.Commit(func(context.Context) error { called = true; return nil })
			if !errors.Is(err, tc.want) || called != (tc.want == nil) {
				t.Fatalf("commit = %v, %v", called, err)
			}
			next, err := l.Begin(ctx, a.ID, token.ID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("begin = %v", err)
			}
			if next != nil {
				next.Done()
			}
		})
	}
}

func TestOldWebTokenAndRenewalFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    error
	}{
		{"old valid", 24 * time.Hour, nil}, {"old expired", 30 * 24 * time.Hour, ErrUnauthorized},
		{"write failure", 24 * time.Hour, nil}, {"revoked", 24 * time.Hour, ErrUnauthorized},
		{"malformed expiry", 24 * time.Hour, ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			token, plain, err := s.CreateToken(ctx, a.ID, "browser", KindWeb, ScopeFull)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "old valid", "old expired":
				execSQL(t, s, "UPDATE tokens SET expires_at = NULL, lifetime_ns = NULL, renewed_at = NULL")
			case "write failure":
				execSQL(t, s, "CREATE TRIGGER fail_renewal BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT, 'test failure'); END")
			case "revoked":
				if err := s.RevokeToken(ctx, a.ID, token.ID); err != nil {
					t.Fatal(err)
				}
			case "malformed expiry":
				execSQL(t, s, "UPDATE tokens SET expires_at = 'bad'")
			}
			s.now = func() time.Time { return testNow.Add(tc.elapsed) }
			if _, _, _, err := s.Resolve(ctx, plain); !errors.Is(err, tc.want) {
				t.Fatalf("resolve = %v", err)
			}
			if tc.name == "old valid" {
				if countSQL(t, s, "SELECT count(*) FROM tokens WHERE expires_at = ?", stamp(testNow.Add(31*24*time.Hour))) != 1 {
					t.Fatal("old token not renewed")
				}
			}
			if tc.name == "write failure" {
				if countSQL(t, s, "SELECT count(*) FROM tokens WHERE expires_at = ? AND last_used_at IS NULL", stamp(testNow.Add(30*24*time.Hour))) != 1 {
					t.Fatal("failed renewal changed token")
				}
			}
		})
	}
}
