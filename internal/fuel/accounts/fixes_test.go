package accounts

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitingContext signals when Key starts waiting for the shared fetch.
type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func awaitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not finish")
	}
}

func TestHTTPKeySourceUnknownStorm(t *testing.T) {
	key := rsaKey(t)
	body := jwksBody(t, jwk(&key.PublicKey, "known"))
	for _, outcome := range []string{"success", "status failure", "transport failure", "invalid response"} {
		t.Run(outcome, func(t *testing.T) {
			var clock, calls, active, maxActive atomic.Int64
			clock.Store(testNow.UnixNano())
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			source := NewHTTPKeySource(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				n := active.Add(1)
				defer active.Add(-1)
				for old := maxActive.Load(); n > old; old = maxActive.Load() {
					if maxActive.CompareAndSwap(old, n) {
						break
					}
				}
				if calls.Add(1) == 1 {
					return response(200, body), nil
				}
				if calls.Load() == 2 {
					close(entered)
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				switch outcome {
				case "status failure":
					return response(503, ""), nil
				case "transport failure":
					return nil, errors.New("offline")
				case "invalid response":
					return response(200, "{"), nil
				default:
					return response(200, body), nil
				}
			}))
			source.now = func() time.Time { return time.Unix(0, clock.Load()) }
			if _, err := source.Key(context.Background(), "known"); err != nil {
				t.Fatal(err)
			}
			clock.Store(testNow.Add(time.Minute).UnixNano())
			starterCtx, cancelStarter := context.WithCancel(context.Background())
			defer cancelStarter()
			starterDone := make(chan struct{})
			go func() {
				defer close(starterDone)
				if _, err := source.Key(starterCtx, "starter-unknown"); err != context.Canceled {
					t.Errorf("starter cancellation = %v", err)
				}
			}()
			awaitSignal(t, entered)
			cancelStarter()
			awaitSignal(t, starterDone)

			const callers = 64
			results := make(chan error, callers)
			for i := 0; i < callers; i++ {
				ctx := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
				go func(i int) {
					_, err := source.Key(ctx, fmt.Sprintf("unknown-%d", i))
					results <- err
				}(i)
				awaitSignal(t, ctx.waiting)
			}
			for _, tc := range []struct {
				name   string
				cancel bool
			}{
				{"cached key", false}, {"cancelled waiter", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					waiting := &waitingContext{Context: ctx, waiting: make(chan struct{})}
					done := make(chan struct{})
					go func() {
						defer close(done)
						kid := "known"
						if tc.cancel {
							kid = "cancelled-unknown"
						}
						got, err := source.Key(waiting, kid)
						if tc.cancel {
							if err != context.Canceled {
								t.Errorf("waiter = %v", err)
							}
						} else if err != nil || got.N.Cmp(key.N) != 0 {
							t.Errorf("cached read = %v, %v", got, err)
						}
					}()
					if tc.cancel {
						awaitSignal(t, waiting.waiting)
						cancel()
					}
					awaitSignal(t, done)
				})
			}
			clock.Store(testNow.Add(90 * time.Second).UnixNano())
			unblock()
			var sharedErr error
			for i := 0; i < callers; i++ {
				select {
				case err := <-results:
					if err == nil {
						t.Fatal("unknown key accepted")
					}
					if i == 0 {
						sharedErr = err
					}
					if err != sharedErr {
						t.Fatalf("fetch error not shared: %v, %v", err, sharedErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("storm did not finish")
				}
			}
			for _, tc := range []struct {
				elapsed   time.Duration
				wantCalls int64
			}{
				{0, 2}, {30 * time.Second, 2}, {time.Minute - time.Nanosecond, 2}, {time.Minute, 3},
			} {
				t.Run(tc.elapsed.String(), func(t *testing.T) {
					clock.Store(testNow.Add(90*time.Second + tc.elapsed).UnixNano())
					for i := 0; i < callers; i++ {
						if _, err := source.Key(context.Background(), fmt.Sprintf("new-unknown-%d", i)); err == nil {
							t.Fatal("unknown key accepted")
						}
					}
					if calls.Load() != tc.wantCalls {
						t.Fatalf("fetches = %d, want %d", calls.Load(), tc.wantCalls)
					}
				})
			}
			if maxActive.Load() != 1 {
				t.Fatalf("concurrent fetches = %d", maxActive.Load())
			}
			source.mu.Lock()
			defer source.mu.Unlock()
			if len(source.keys) != 1 || source.keys["known"] == nil || source.refresh != nil {
				t.Fatalf("unknown IDs retained: %+v", source.keys)
			}
		})
	}
}

func TestResolveWriterContention(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lastUsed *time.Time
		state    string
		ok       bool
	}{
		{"unused", nil, "", true},
		{"stale", timePointer(testNow.Add(-time.Minute - time.Nanosecond)), "", true},
		{"exact minute", timePointer(testNow.Add(-time.Minute)), "", true},
		{"recent", timePointer(testNow.Add(-time.Second)), "", true},
		{"future", timePointer(testNow.Add(time.Second)), "", true},
		{"unknown", nil, "unknown", false},
		{"revoked", nil, "revoked", false},
		{"disabled", nil, "disabled", false},
		{"deleted", nil, "deleted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			token, plain := testToken(t, s, a.ID)
			if tc.lastUsed != nil {
				execSQL(t, s, "UPDATE tokens SET last_used_at = ? WHERE id = ?", stamp(*tc.lastUsed), token.ID)
			}
			switch tc.state {
			case "unknown":
				plain = "unknown"
			case "revoked":
				execSQL(t, s, "UPDATE tokens SET revoked_at = ? WHERE id = ?", stamp(testNow), token.ID)
			case "disabled", "deleted":
				execSQL(t, s, "UPDATE accounts SET status = ? WHERE id = ?", tc.state, a.ID)
			}
			execSQL(t, s, "PRAGMA busy_timeout = 5")
			tx, err := writer.db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			got, scope, id, err := s.Resolve(context.Background(), plain)
			if tc.ok {
				if err != nil || got.ID != a.ID || scope != ScopeFull || id != token.ID {
					t.Fatalf("Resolve under writer lock = %+v, %q, %q, %v", got, scope, id, err)
				}
			} else if err != ErrUnauthorized || got != (Account{}) || scope != "" || id != "" {
				t.Fatalf("invalid credential under writer lock = %+v, %q, %q, %v", got, scope, id, err)
			}
			rows, err := s.ListTokens(context.Background(), a.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("tokens: %+v, %v", rows, err)
			}
			if (rows[0].LastUsedAt == nil) != (tc.lastUsed == nil) || (tc.lastUsed != nil && !rows[0].LastUsedAt.Equal(*tc.lastUsed)) {
				t.Fatal("timestamp changed while writer lock held")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func timePointer(t time.Time) *time.Time { return &t }

func TestAppleDeletionSubject(t *testing.T) {
	identityKey, secretKey := rsaKey(t), ecKey(t)
	for _, tc := range []struct {
		name, accountSub, tokenSub string
		change                     func(map[string]any)
		missing, tampered          bool
		ok                         bool
	}{
		{name: "A deletes A", accountSub: "A", tokenSub: "A", ok: true},
		{name: "B deletes B", accountSub: "B", tokenSub: "B", ok: true},
		{name: "A code for B", accountSub: "A", tokenSub: "B"},
		{name: "B code for A", accountSub: "B", tokenSub: "A"},
		{name: "missing identity", accountSub: "A", tokenSub: "A", missing: true},
		{name: "bad signature", accountSub: "A", tokenSub: "A", tampered: true},
		{name: "expired", accountSub: "A", tokenSub: "A", change: func(c map[string]any) { c["exp"] = testNow.Unix() }},
		{name: "wrong audience", accountSub: "A", tokenSub: "A", change: func(c map[string]any) { c["aud"] = "other.app" }},
		{name: "wrong issuer", accountSub: "A", tokenSub: "A", change: func(c map[string]any) { c["iss"] = "other" }},
		{name: "future issuance", accountSub: "A", tokenSub: "A", change: func(c map[string]any) { c["iat"] = testNow.Add(6 * time.Minute).Unix() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			if err := testControls(t, s).BindAppleSub(ctx, a.ID, tc.accountSub); err != nil {
				t.Fatal(err)
			}
			_, plain := testToken(t, s, a.ID)
			claims := map[string]any{"iss": appleIssuer, "aud": "fuel.app", "sub": tc.tokenSub, "iat": testNow.Unix(), "exp": testNow.Add(time.Hour).Unix()}
			if tc.change != nil {
				tc.change(claims)
			}
			identity := signIdentity(t, identityKey, map[string]any{"alg": "RS256", "kid": "known"}, claims)
			if tc.missing {
				identity = ""
			}
			if tc.tampered {
				identity += "!"
			}
			exchanges, revokes := 0, 0
			client := &AppleClient{
				TeamID: "team-id", KeyID: "key-id", ClientID: "fuel.app", PrivateKey: secretKey,
				Now:  func() time.Time { return testNow },
				Keys: keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &identityKey.PublicKey, nil }),
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/auth/token":
						exchanges++
						return response(200, fmt.Sprintf(`{"refresh_token":"private-refresh","id_token":%q}`, identity)), nil
					case "/auth/revoke":
						revokes++
						return response(200, ""), nil
					default:
						t.Errorf("unexpected endpoint: %s", req.URL)
						return response(404, ""), nil
					}
				}),
			}
			if err := testControls(t, s).DeleteWithApple(ctx, a.ID, "fresh", client); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := s.Resolve(ctx, plain); err != ErrUnauthorized {
				t.Fatalf("local deletion: %v", err)
			}
			wantRevokes := 0
			if tc.ok {
				wantRevokes = 1
			}
			if exchanges != 1 || revokes != wantRevokes {
				t.Fatalf("exchange/revoke calls = %d/%d", exchanges, revokes)
			}
			pending, err := s.PendingAppleRevocations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.ok {
				if len(pending) != 0 {
					t.Fatalf("completed obligation still pending: %+v", pending)
				}
			} else {
				if len(pending) != 1 || pending[0].Attempts != 1 || pending[0].AccountID != a.ID {
					t.Fatalf("missing obligation: %+v", pending)
				}
				if strings.Contains(pending[0].LastError, "private-refresh") {
					t.Fatal("stored credential")
				}
				if err := s.RetryAppleRevocation(ctx, pending[0].ID, "fresh-again", client); err != ErrAppleIdentity {
					t.Fatalf("retry mismatch = %v", err)
				}
				if revokes != 0 {
					t.Fatal("retry revoked wrong account")
				}
				claims["sub"], claims["iss"], claims["aud"] = tc.accountSub, appleIssuer, "fuel.app"
				claims["iat"], claims["exp"] = testNow.Unix(), testNow.Add(time.Hour).Unix()
				identity = signIdentity(t, identityKey, map[string]any{"alg": "RS256", "kid": "known"}, claims)
				if err := s.RetryAppleRevocation(ctx, pending[0].ID, "fresh-matching", client); err != nil {
					t.Fatal(err)
				}
				if revokes != 1 {
					t.Fatalf("matching retry calls = %d", revokes)
				}
				pending, err = s.PendingAppleRevocations(ctx)
				if err != nil || len(pending) != 0 {
					t.Fatalf("retry queue = %+v, %v", pending, err)
				}
			}
		})
	}
}

func TestHTTPKeySourceInitialFailureCooldown(t *testing.T) {
	for _, status := range []int{200, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			now, calls := testNow, 0
			source := NewHTTPKeySource(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return response(status, "invalid"), nil
			}))
			source.now = func() time.Time { return now }
			for _, tc := range []struct {
				age   time.Duration
				calls int
			}{
				{0, 1}, {time.Minute - time.Nanosecond, 1}, {time.Minute, 2},
			} {
				now = testNow.Add(tc.age)
				if _, err := source.Key(context.Background(), "unknown"); err == nil || calls != tc.calls {
					t.Fatalf("at %s: error = %v, fetches = %d", tc.age, err, calls)
				}
				if len(source.keys) != 0 {
					t.Fatal("failed fetch cached a key")
				}
			}
		})
	}
}

// legacyRevoker cannot establish which account owns a refresh token.
type legacyRevoker struct{ calls int }

func (c *legacyRevoker) Revoke(context.Context, string) error { c.calls++; return nil }

func TestDeletionRefusesLegacyRevoker(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			if err := testControls(t, s).BindAppleSub(ctx, a.ID, "subject"); err != nil {
				t.Fatal(err)
			}
			client := &legacyRevoker{}
			if err := testControls(t, s).DeleteWithApple(ctx, a.ID, "fresh", client); err != nil {
				t.Fatal(err)
			}
			pending, err := s.PendingAppleRevocations(ctx)
			if err != nil || len(pending) != 1 {
				t.Fatalf("queue = %+v, %v", pending, err)
			}
			if retry {
				if err := s.RetryAppleRevocation(ctx, pending[0].ID, "fresh-again", client); err != ErrInvalid {
					t.Fatalf("legacy retry: %v", err)
				}
			}
			if client.calls != 0 {
				t.Fatal("called revoker without subject verification")
			}
			pending, err = s.PendingAppleRevocations(ctx)
			if err != nil || len(pending) != 1 {
				t.Fatalf("lost obligation: %+v, %v", pending, err)
			}
		})
	}
}

func TestAppleClientSubjectWithHTTPKeys(t *testing.T) {
	identityKey, secretKey := rsaKey(t), ecKey(t)
	identity := signIdentity(t, identityKey, map[string]any{"alg": "RS256", "kid": "known"}, map[string]any{
		"iss": appleIssuer, "aud": "fuel.app", "sub": "subject", "iat": testNow.Unix(), "exp": testNow.Add(time.Hour).Unix(),
	})
	body := jwksBody(t, jwk(&identityKey.PublicKey, "known"))
	for _, tc := range []struct {
		name, expected                       string
		err                                  error
		wantExchanges, wantKeys, wantRevokes int
	}{
		{"match", "subject", nil, 2, 1, 2},
		{"mismatch", "other", ErrAppleIdentity, 2, 1, 0},
		{"empty subject", "", ErrInvalid, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exchanges, keys, revokes := 0, 0, 0
			client := &AppleClient{
				TeamID: "team-id", KeyID: "key-id", ClientID: "fuel.app", PrivateKey: secretKey,
				Now: func() time.Time { return testNow },
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/auth/token":
						exchanges++
						return response(200, fmt.Sprintf(`{"refresh_token":"private-refresh","id_token":%q}`, identity)), nil
					case "/auth/keys":
						keys++
						return response(200, body), nil
					case "/auth/revoke":
						revokes++
						return response(200, ""), nil
					default:
						t.Errorf("unexpected endpoint: %s", req.URL)
						return response(404, ""), nil
					}
				}),
			}
			for i := 0; i < 2; i++ {
				if err := client.RevokeForSubject(context.Background(), "fresh", tc.expected); err != tc.err {
					t.Fatalf("RevokeForSubject = %v", err)
				}
			}
			if exchanges != tc.wantExchanges || keys != tc.wantKeys || revokes != tc.wantRevokes {
				t.Fatalf("exchange/key/revoke calls = %d/%d/%d", exchanges, keys, revokes)
			}
		})
	}
}
