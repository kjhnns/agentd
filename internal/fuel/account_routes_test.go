package fuel

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type noAppleKeys struct{}

func (noAppleKeys) Key(context.Context, string) (*rsa.PublicKey, error) {
	return nil, errors.New("unexpected Apple fetch")
}

type accountFixture struct {
	cfg          DaemonConfig
	store        *accounts.Store
	h            *AccountHandler
	a, b         accounts.Account
	at, bt, read string
	aid, bid     string
}

func newAccountFixture(t *testing.T, options ...func(*Options)) *accountFixture {
	t.Helper()
	cfg := DefaultDaemonConfig()
	cfg.AccountsEnabled = true
	cfg.AccountsRoot = t.TempDir()
	cfg.AppleAudience, cfg.AppleTeamID, cfg.AppleKeyID, cfg.ApplePrivateKey = "app.fuel", "team", "key", "test-key"
	cfg.QuotaTurnsDay, cfg.QuotaPhotoTurnsDay = 0, 0
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	f := &accountFixture{cfg: cfg, store: store}
	f.a, err = store.CreateAccount(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	f.b, err = store.CreateAccount(context.Background(), "beta")
	if err != nil {
		t.Fatal(err)
	}
	tok, plain, err := store.CreateToken(context.Background(), f.a.ID, "alpha-private-token", "app", "full")
	if err != nil {
		t.Fatal(err)
	}
	f.at, f.aid = plain, tok.ID
	tok, plain, err = store.CreateToken(context.Background(), f.b.ID, "beta-private-token", "app", "full")
	if err != nil {
		t.Fatal(err)
	}
	f.bt, f.bid = plain, tok.ID
	_, f.read, err = store.CreateToken(context.Background(), f.b.ID, "beta-reader", "api", "read")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(cfg.AccountsRoot, 10, time.Hour, 2, func(ctx context.Context, id, dir string, slots chan struct{}) (AccountService, error) {
		prefix := "beta-private"
		if id == f.a.ID {
			prefix = "alpha-private"
		}
		model := &fakeModel{fn: func(ModelInput) string {
			return strings.ReplaceAll(strings.ReplaceAll(skyrWalnuts, "skyr", prefix+"-skyr"), "walnuts", prefix+"-walnuts")
		}}
		opts := Options{PendingTelegram: f.h, StartupContext: ctx, AdmitLog: func(ctx context.Context, photo bool) error { return f.h.AdmitTurn(ctx, photo) }, AccountID: id, DisableRemote: true, ModelSlots: slots, Model: model, StateDir: dir,
			FoodVar: "Food", BodyVar: "Body", BPVar: "BP", SymptomVar: "Symptom", Now: func() time.Time { return time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC) },
			Vars: &VariablesHTTP{Base: "https://no-outbound.invalid", Client: &http.Client{Transport: failOutbound{t}}}}
		for _, option := range options {
			option(&opts)
		}
		svc, err := New(opts)
		if err != nil {
			return nil, err
		}
		if err := svc.Resolve(ctx); err != nil {
			svc.Close()
			return nil, err
		}
		svc.Start(context.Background())
		svc.Stop()
		return svc, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
	if err != nil {
		t.Fatal(err)
	}
	f.h, err = NewAccountHandler(cfg, store, registry, noAppleKeys{}, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.h.Close(); store.Close() })
	return f
}
func (f *accountFixture) do(method, path, token string, body any) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.h.Handler().ServeHTTP(w, r)
	return w
}
func (f *accountFixture) service(t *testing.T, id string) (*Service, func()) {
	t.Helper()
	s, release, err := f.h.registry.Acquire(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s.(*Service), release
}
func requireCode(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("want %d got %d: %s", want, w.Code, w.Body)
	}
}

func TestC6AuthenticationAndAccountRoutes(t *testing.T) {
	f := newAccountFixture(t)
	for _, tc := range []struct {
		name, method, path, token string
		body                      any
		want                      int
	}{
		{"missing", "GET", "/fuel/account", "", nil, 401},
		{"no config fallback", "GET", "/fuel/account", testToken, nil, 401},
		{"account read", "GET", "/fuel/account", f.read, nil, 200},
		{"token list full", "GET", "/fuel/tokens", f.bt, nil, 200},
		{"token list read denied", "GET", "/fuel/tokens", f.read, nil, 403},
		{"export read denied", "GET", "/fuel/export", f.read, nil, 403},
		{"write read denied", "POST", "/fuel/log", f.read, nil, 403},
		{"preview permitted", "POST", "/fuel/preview", f.read, map[string]any{"items": []any{map[string]any{"item": "water", "kind": "drink", "volume_ml": 250, "kcal": 0, "protein_g": 0, "carbs_g": 0, "fat_g": 0, "sat_fat_g": 0}}}, 200},
		{"self revoke", "DELETE", "/fuel/tokens/" + f.bid, f.bt, nil, 400},
		{"foreign revoke", "DELETE", "/fuel/tokens/" + f.aid, f.bt, nil, 404},
		{"missing revoke", "DELETE", "/fuel/tokens/tk_missing", f.bt, nil, 404},
		{"web off", "POST", "/fuel/session", "", nil, 404},
		{"web link off", "POST", "/fuel/session/link", "", nil, 404},
		{"confirm off", "POST", "/fuel/link/confirm", f.bt, nil, 404},
		{"web code off", "POST", "/fuel/link", f.bt, map[string]string{"purpose": "web"}, 404},
		{"telegram code", "POST", "/fuel/link", f.bt, map[string]string{"purpose": "telegram"}, 200},
		{"invalid purpose", "POST", "/fuel/link", f.bt, map[string]string{"purpose": "other"}, 400},
		{"link read denied", "POST", "/fuel/link", f.read, map[string]string{"purpose": "telegram"}, 403},
		{"unknown", "GET", "/fuel/unknown", f.bt, nil, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := f.do(tc.method, tc.path, tc.token, tc.body)
			requireCode(t, w, tc.want)
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Error("missing no-store")
			}
		})
	}
	for _, tc := range []struct {
		status string
		want   int
	}{{"revoked", 401}, {"disabled", 401}, {"deleted", 401}} {
		t.Run(tc.status, func(t *testing.T) {
			a, err := f.store.CreateAccount(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			tok, plain, err := f.store.CreateToken(context.Background(), a.ID, "test", "app", "full")
			if err != nil {
				t.Fatal(err)
			}
			switch tc.status {
			case "revoked":
				err = f.store.RevokeToken(context.Background(), a.ID, tok.ID)
			case "disabled":
				err = f.h.lifecycle.Disable(context.Background(), a.ID)
			case "deleted":
				_, err = f.h.lifecycle.Delete(context.Background(), a.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			requireCode(t, f.do("GET", "/fuel/account", plain, nil), tc.want)
		})
	}
	for _, tc := range []struct {
		name, scope string
		want        int
	}{{"reader", "read", 201}, {"writer", "full", 201}, {"", "full", 400}, {strings.Repeat("x", 41), "read", 201}, {"bad", "admin", 400}} {
		t.Run("create token "+tc.name+tc.scope, func(t *testing.T) {
			w := f.do("POST", "/fuel/tokens", f.bt, map[string]string{"name": tc.name, "scope": tc.scope})
			requireCode(t, w, tc.want)
			if tc.want == 201 {
				var token struct{ ID, Token string }
				if err := json.Unmarshal(w.Body.Bytes(), &token); err != nil {
					t.Fatal(err)
				}
				account, scope, _, err := f.store.Resolve(context.Background(), token.Token)
				if err != nil || account.ID != f.b.ID || scope != tc.scope {
					t.Fatalf("created token: %v", err)
				}
				if strings.Contains(f.do("GET", "/fuel/tokens", f.bt, nil).Body.String(), token.Token) {
					t.Fatal("plain secret repeated")
				}
				requireCode(t, f.do("DELETE", "/fuel/tokens/"+token.ID, f.bt, nil), 204)
				requireCode(t, f.do("GET", "/fuel/account", token.Token, nil), 401)
			}
		})
	}
}

func TestC6GoalsAndTelegramStatus(t *testing.T) {
	f := newAccountFixture(t)
	dir, _ := accounts.AccountDir(f.cfg.AccountsRoot, f.b.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, raw    string
		linked, want bool
	}{{"missing", "", false, false}, {"valid", `{"schema":"fuel.goals/1"}`, false, true}, {"invalid", `{"schema":"bad"}`, false, false}, {"oversized", strings.Repeat(" ", 65537), false, false}, {"linked", `{"schema":"fuel.goals/1"}`, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw != "" {
				if err := os.WriteFile(filepath.Join(dir, "goals.json"), []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.linked {
				code, err := f.store.CreateLinkCode(context.Background(), f.b.ID, "telegram")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.store.RedeemTelegramCode(context.Background(), code, 123); err != nil {
					t.Fatal(err)
				}
			}
			w := f.do("GET", "/fuel/account", f.bt, nil)
			requireCode(t, w, 200)
			var v struct {
				Goals    bool     `json:"has_goals"`
				Telegram bool     `json:"telegram_linked"`
				Features []string `json:"features"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(v.Features, "accounts") || !slices.Contains(v.Features, "tokens") || slices.Contains(v.Features, "records") {
				t.Fatalf("features %v", v.Features)
			}
			if v.Goals != tc.want || v.Telegram != tc.linked {
				t.Fatalf("status %+v", v)
			}
		})
	}
}

func TestC6AppleSignup(t *testing.T) {
	for _, tc := range []struct {
		name, policy, sub, invite, device string
		known, disabled, badVerify        bool
		want                              int
	}{
		{name: "closed new", policy: "closed", sub: "new", want: 403}, {name: "open", policy: "open", sub: "new", want: 200},
		{name: "closed known", policy: "closed", sub: "known", known: true, want: 200},
		{name: "disabled known", policy: "open", sub: "known", known: true, disabled: true, want: 401},
		{name: "invite valid", policy: "invite", sub: "new", invite: "INVITE", want: 200},
		{name: "invite missing", policy: "invite", sub: "new", want: 403},
		{name: "bad signature", policy: "open", sub: "new", badVerify: true, want: 401},
		{name: "long device", policy: "open", sub: "new", device: strings.Repeat("x", 41), want: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.cfg.Signup = tc.policy
			codes, err := f.store.CreateInvites(context.Background(), 2)
			if err != nil {
				t.Fatal(err)
			}
			if tc.invite != "" {
				tc.invite = codes[0]
			}
			if tc.known {
				if err := f.h.lifecycle.BindAppleSub(context.Background(), f.a.ID, tc.sub); err != nil {
					t.Fatal(err)
				}
				if tc.disabled {
					if err := f.h.lifecycle.Disable(context.Background(), f.a.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.h.verify = func(_ context.Context, token, nonce string) (string, string, error) {
				if token != "signed" || nonce != "nonce" {
					t.Error("verification arguments")
				}
				if tc.badVerify {
					return "", "", errors.New("invalid")
				}
				return tc.sub, "alpha", nil
			}
			body := map[string]string{"identity_token": "signed", "nonce": "nonce", "invite_code": tc.invite, "device_name": tc.device}
			w := f.do("POST", "/fuel/account/apple", "", body)
			requireCode(t, w, tc.want)
			if tc.want == 200 {
				var v struct {
					ID    string `json:"account_id"`
					Token string `json:"token"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
					t.Fatal(err)
				}
				account, scope, _, err := f.store.Resolve(context.Background(), v.Token)
				if err != nil || scope != "full" || account.ID != v.ID {
					t.Fatalf("sign in token %v", err)
				}
				if tc.known && v.ID != f.a.ID {
					t.Fatal("known identity changed")
				}
				if !tc.known && v.ID == f.a.ID {
					t.Fatal("email matched existing account")
				}
				if tc.policy == "invite" {
					f.h.verify = func(context.Context, string, string) (string, string, error) { return "another", "", nil }
					requireCode(t, f.do("POST", "/fuel/account/apple", "", body), 403)
				}
			}
		})
	}
}

func TestC6Quotas(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		turns, photos, count, want int
		photo                      bool
	}{{"turn limit", 1, 0, 2, 1, false}, {"photo limit", 0, 1, 2, 1, true}, {"photo cap permits text", 0, 1, 3, 3, false}, {"unlimited", 0, 0, 3, 3, true}, {"concurrent", 3, 2, 12, 3, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.cfg.QuotaTurnsDay = tc.turns
			f.h.cfg.QuotaPhotoTurnsDay = tc.photos
			var mu sync.Mutex
			accepted := 0
			var wg sync.WaitGroup
			for i := 0; i < tc.count; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var buf bytes.Buffer
					typ := "application/json"
					if tc.photo {
						mw := multipart.NewWriter(&buf)
						part, _ := mw.CreateFormFile("image", "photo.jpg")
						_, _ = part.Write([]byte("photo"))
						_ = mw.Close()
						typ = mw.FormDataContentType()
					} else {
						buf.WriteString(`{"text":"meal","client_id":"quota-test-0001"}`)
					}
					r := httptest.NewRequest("POST", "/fuel/log", &buf)
					r.Header.Set("Content-Type", typ)
					w := httptest.NewRecorder()
					lease, leaseErr := f.h.lifecycle.Begin(context.Background(), f.b.ID, f.bid)
					if leaseErr != nil {
						t.Error(leaseErr)
						return
					}
					defer lease.Done()
					p := Principal{f.b.ID, f.bid, "full"}
					ctx := context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease: lease, lifecycle: f.h.lifecycle, principal: p})
					r = r.WithContext(ctx)
					err := f.h.reserveTurn(w, r, p)
					if err == nil {
						mu.Lock()
						accepted++
						mu.Unlock()
					} else if w.Code != 429 {
						t.Errorf("quota: %v %d", err, w.Code)
					}
				}()
			}
			wg.Wait()
			if accepted != tc.want {
				t.Fatalf("accepted %d want %d", accepted, tc.want)
			}
			usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || usage.Turns != tc.want {
				t.Fatalf("usage %+v %v", usage, err)
			}
			if tc.photo && usage.PhotoTurns != tc.want {
				t.Fatal("photo usage")
			}
		})
	}
}

func TestC6DeletionAndExport(t *testing.T) {
	for _, name := range []string{"export", "delete app", "delete api", "missing code"} {
		t.Run(name, func(t *testing.T) {
			f := newAccountFixture(t)
			w := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "seed-export-001", "text": "meal"})
			requireCode(t, w, 200)
			svc, release := f.service(t, f.b.ID)
			var photo string
			var err error
			f.ownerWrite(t, svc, func() error { photo, err = svc.photos.save([]byte("private photo")); return err })
			release()
			if err != nil {
				t.Fatal(err)
			}
			if name == "export" {
				w = f.do("GET", "/fuel/export", f.bt, nil)
				requireCode(t, w, 200)
				zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
				if err != nil {
					t.Fatal(err)
				}
				names := map[string]bool{}
				for _, file := range zr.File {
					names[file.Name] = true
					if file.Name == "fuel.sqlite" {
						r, err := file.Open()
						if err != nil {
							t.Fatal(err)
						}
						raw, err := io.ReadAll(r)
						r.Close()
						if err != nil {
							t.Fatal(err)
						}
						path := filepath.Join(t.TempDir(), "snapshot.sqlite")
						if err := os.WriteFile(path, raw, 0600); err != nil {
							t.Fatal(err)
						}
						db, err := sqlstore.OpenReadOnly(path)
						if err != nil {
							t.Fatal(err)
						}
						if err := db.IntegrityCheck(context.Background()); err != nil {
							t.Fatal(err)
						}
						rows, err := db.LocalValues(context.Background(), "")
						db.Close()
						if err != nil || len(rows) != 2 {
							t.Fatalf("backup rows %d %v", len(rows), err)
						}
					}
				}
				if !names["fuel.sqlite"] || !names["photos/"+photo+".jpg"] {
					t.Fatalf("zip files %v", names)
				}
				return
			}
			tok := f.bt
			want := 204
			code := "fresh"
			if name == "delete api" {
				_, tok, err = f.store.CreateToken(context.Background(), f.b.ID, "api", "api", "full")
				if err != nil {
					t.Fatal(err)
				}
				want = 403
			}
			if name == "missing code" {
				code = ""
				want = 400
			}
			w = f.do("DELETE", "/fuel/account", tok, map[string]string{"authorization_code": code})
			requireCode(t, w, want)
			dir, _ := accounts.AccountDir(f.cfg.AccountsRoot, f.b.ID)
			if want == 204 {
				requireCode(t, f.do("GET", "/fuel/account", f.bt, nil), 401)
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("account files remain: %v", err)
				}
			} else {
				if _, err := os.Stat(dir); err != nil {
					t.Fatal(err)
				}
			}
			requireCode(t, f.do("GET", "/fuel/account", f.at, nil), 200)
		})
	}
}

// Every registered route must describe how it selects its account or objects.
func TestC6EveryRegisteredRouteIsolation(t *testing.T) {
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
	type owned struct{ item, entry, photo, spread, record, recent, workout, weight, workoutButton string }
	seedIndex := 0
	seed := func(token, id string) owned {
		seedIndex++
		w := f.do("POST", "/fuel/log", token, map[string]string{"client_id": fmt.Sprintf("isolation-seed-%03d", seedIndex), "text": "private meal"})
		requireCode(t, w, 200)
		logged := decode[LogResponse](t, w)
		v := owned{item: logged.Items[0].ItemID, entry: logged.EntryID}
		svc, release := f.service(t, id)
		defer release()
		var err error
		f.ownerWrite(t, svc, func() error { v.photo, err = svc.photos.save([]byte(id + " private photo")); return err })
		if err != nil {
			t.Fatal(err)
		}
		sp := testSpread()
		sp.ID = newID("sp_")
		sp.CreatedAt = svc.o.Now()
		sp.PhotoIDs = []string{v.photo}
		sp.Title = id + " private spread"
		if err := sp.validate(); err != nil {
			t.Fatal(err)
		}
		f.ownerWrite(t, svc, func() error { return svc.journal.Append(journalRec{T: "txn", Spread: &sp}) })
		v.spread = sp.ID
		w = f.do("GET", "/fuel/recent", token, nil)
		requireCode(t, w, 200)
		var recent struct {
			Items []RecentItem `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &recent); err != nil {
			t.Fatal(err)
		}
		if len(recent.Items) == 0 {
			t.Fatal("recent list empty")
		}
		v.recent = recent.Items[0].Key
		for _, tc := range []struct {
			path string
			body map[string]any
			id   *string
		}{
			{"/fuel/workout-buttons", map[string]any{"label": id + " workout", "kcal": 100, "minutes": 10}, &v.workoutButton},
			{"/fuel/workouts", map[string]any{"client_id": fmt.Sprintf("isolation-workout-%03d", seedIndex), "label": id + " workout", "kcal": 100, "minutes": 10}, &v.workout},
			{"/fuel/weights", map[string]any{"client_id": fmt.Sprintf("isolation-weight-%03d", seedIndex), "kg": 80}, &v.weight},
		} {
			w := f.do("POST", tc.path, token, tc.body)
			requireCode(t, w, 200)
			*tc.id = decode[map[string]any](t, w)["id"].(string)
		}
		return v
	}
	a, b := seed(f.at, f.a.ID), seed(f.bt, f.b.ID)
	// Prove the foreign ids identify real objects before testing their absence in B.
	for _, pair := range [][2]string{{"entry", a.entry}, {"photo", a.photo}, {"spread", a.spread}} {
		requireCode(t, f.do("GET", "/fuel/"+pair[0]+"/"+pair[1], f.at, nil), 200)
	}
	svcA, releaseA := f.service(t, f.a.ID)
	defer releaseA()
	snapshotA := func() string { return accountDataSnapshot(t, svcA) + accountControlSnapshot(t, f, f.a.ID) }
	before := snapshotA()
	patterns := append(serviceRegistrations(t), consumerRegistrations(t)...)
	for _, pattern := range f.h.patterns {
		if pattern != "/fuel/" {
			patterns = append(patterns, pattern)
		}
	}
	forbidden := []string{f.a.ID, f.aid, a.item, a.entry, a.photo, a.spread, "alpha-private"}
	for index, pattern := range patterns {
		t.Run(pattern, func(t *testing.T) {
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				method, path = "GET", pattern+"not-registered"
			}
			body := map[string]any{"client_id": fmt.Sprintf("isolation-route-%03d", index)}
			foreign, missing, key, ownMarker := "", "", "", ""
			if accountDisabledRoute(pattern) || strings.Contains(pattern, "/fuel/session") || pattern == "POST /fuel/link/confirm" {
				requireCode(t, f.do(method, path, f.bt, body), 404)
				if after := snapshotA(); after != before {
					t.Fatal("disabled route changed A")
				}
				return
			}
			class := ""
			want := 200
			switch pattern {
			case "GET /fuel/goals", "GET /fuel/buttons", "GET /fuel/workouts", "GET /fuel/weights":
				class = "list"
				// Telegram /save shares the safety record guard; PUT and DELETE preserve it.
			case "PUT /fuel/goals", "DELETE /fuel/goals":
				class = "self-only"
				if method == "DELETE" {
					requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"goals": map[string]string{"schema": "fuel.goals/1"}, "base_revision": nil}), 200)
				}
				current := decode[map[string]any](t, f.do("GET", "/fuel/goals", f.bt, nil))
				body = map[string]any{"base_revision": current["revision"]}
				if method == "PUT" {
					body["goals"] = map[string]string{"schema": "fuel.goals/1"}
				}
			case "POST /fuel/buttons/{key}/log":
				class, foreign, missing = "object", a.recent, "missing-key"
			case "PUT /fuel/buttons/{key}":
				class = "object"
				foreign, missing = a.recent, "missing-key"
				body = map[string]any{"pin_rank": 1}
			case "DELETE /fuel/workout-buttons/{id}":
				class = "object"
				foreign, missing = a.workoutButton, "wb_missing"
				body = map[string]any{}
			case "DELETE /fuel/workouts/{id}":
				class = "object"
				foreign, missing = a.workout, "wo_missing"
				body = map[string]any{}
			case "DELETE /fuel/weights/{id}":
				class = "object"
				foreign, missing = a.weight, "wt_missing"
				body = map[string]any{}
			case "POST /fuel/workout-buttons", "POST /fuel/workouts":
				class = "create"
				body["label"], body["kcal"], body["minutes"] = "B workout", 100, 10
				if path == "/fuel/workout-buttons" {
					delete(body, "client_id")
				}
			case "POST /fuel/weights":
				class = "create"
				body["kg"] = 80
			case "GET /fuel/entry/{id}":
				class = "object"
				foreign, missing = a.entry, "en_nonexistent"
				ownMarker = b.entry
			case "GET /fuel/photo/{id}":
				class = "object"
				foreign, missing = a.photo, "ph_nonexistent"
				ownMarker = b.photo
			case "GET /fuel/spread/{id}":
				class = "object"
				foreign, missing = a.spread, "sp_nonexistent"
				ownMarker = b.spread
			case "GET /fuel/record/{id}":
				class = "object"
				foreign, missing = a.record, "rc_nonexistent"
				ownMarker = b.record
			case "DELETE /fuel/tokens/{id}":
				class = "object"
				foreign, missing = f.aid, "tk_nonexistent"
			case "POST /fuel/undo", "POST /fuel/fraction", "POST /fuel/fix", "POST /fuel/recalibration/revert":
				class = "object"
				foreign, missing, key = a.item, "it_nonexistent", "item_id"
				if strings.HasSuffix(path, "fraction") {
					body["fraction"] = 0.5
				}
				if strings.HasSuffix(path, "fix") {
					body["share"] = 0.5
				}
			// Telegram /undo pins a turn from its chat before entering this route.
			case "POST /fuel/turn/{turn_id}/revert":
				class = "object"
				path = strings.ReplaceAll(path, "{turn_id}", "{id}")
				foreign, missing = a.entry, "en_nonexistent"
			case "POST /fuel/move":
				class = "object"
				foreign, missing, key = a.item, "it_nonexistent", "item_id"
				body["day"] = "yesterday"
			case "POST /fuel/record/void":
				class = "object"
				foreign, missing, key = a.record, "rc_nonexistent", "record_id"
			case "POST /fuel/relog":
				class = "object"
				foreign, missing, key = a.recent, "recent_nonexistent", "key"
			case "POST /fuel/spread/{id}/tap":
				class = "object"
				foreign, missing = a.spread, "sp_nonexistent"
				body["dish_id"] = "d1"
				body["delta"] = 1
			case "POST /fuel/spread/{id}/apply":
				class = "object"
				foreign, missing = a.spread, "sp_nonexistent"
				body["changes"] = []map[string]any{{"dish_id": "d1", "delta": 1}}
			case "GET /fuel/spreads":
				class = "list"
				ownMarker = b.spread
			case "GET /fuel/feed":
				class = "list"
				ownMarker = b.entry
			case "GET /fuel/day":
				class = "list"
				ownMarker = b.item
			case "GET /fuel/recent", "GET /fuel/frequent":
				class = "list"
				ownMarker = "beta-private"
			case "GET /fuel/records":
				class = "list"
				path += "?type=blood_pressure"
				ownMarker = b.record
			case "GET /fuel/snapshot", "GET /fuel/week", "GET /fuel/gauges.png", "GET /fuel/admin/store-status":
				class = "account aggregate"
			case "GET /fuel/account":
				class = "account metadata"
				ownMarker = f.b.ID
			case "GET /fuel/tokens":
				class = "list"
				ownMarker = f.bid
			case "GET /fuel/export":
				class = "export"
			// Telegram /yes and /no use this structured confirmation route.
			case "POST /fuel/log":
				class = "create"
				body["text"] = "beta-private meal"
			case "POST /fuel/record":
				class = "create"
				body["type"] = "blood_pressure"
				body["data"] = bp(120, 80)
			case "POST /fuel/items":
				class = "create"
				body["items"] = []map[string]any{{"item": "beta-private water", "kind": "drink", "volume_ml": 250, "kcal": 0, "protein_g": 0, "carbs_g": 0, "fat_g": 0, "sat_fat_g": 0}}
			case "POST /fuel/preview":
				class = "account aggregate"
				body = map[string]any{"items": []map[string]any{{"item": "water", "kind": "drink", "volume_ml": 250, "kcal": 0, "protein_g": 0, "carbs_g": 0, "fat_g": 0, "sat_fat_g": 0}}}
			case "POST /fuel/steps":
				class = "create"
				body = map[string]any{"days": []map[string]any{{"date": "2026-10-01", "steps": 1000}}}
			case "POST /fuel/calibration/run":
				class = "account aggregate"
				body = map[string]any{}
			case "POST /fuel/calibration/accept":
				class = "account aggregate"
				body = map[string]any{"op_id": fmt.Sprintf("isolation-accept-%03d", index)}
				want = 409
			case "POST /fuel/spreads":
				class = "agent-only"
				want = 403
			case "POST /fuel/tokens":
				class = "create"
				body = map[string]any{"name": "beta-created", "scope": "read"}
				want = 201
			case "POST /fuel/link":
				class = "create"
				body = map[string]any{"purpose": "telegram"}
			case "DELETE /fuel/account":
				class = "self-only"
				body = map[string]any{"account_id": f.a.ID, "authorization_code": "fresh"}
				want = 400
			case "POST /fuel/account/apple":
				class = "public verified identity"
				body = map[string]any{"identity_token": "invalid", "nonce": "nonce"}
				want = 401
			case "GET /fuel/web", "GET /fuel/web/", "/fuel/":
				class = "disabled or missing"
				want = 404
			default:
				t.Fatalf("unclassified registered route: %s", pattern)
			}
			if class == "object" {
				request := func(id string) *httptest.ResponseRecorder {
					p := strings.ReplaceAll(strings.ReplaceAll(path, "{id}", id), "{key}", id)
					if _, present := body["client_id"]; present {
						body["client_id"] = fmt.Sprintf("isolation-%03d-%s", index, hashOf(id)[:8])
					}
					if key != "" {
						body[key] = id
					}
					return f.do(method, p, f.bt, body)
				}
				absent, unknown := request(foreign), request(missing)
				left, right := absent.Body.String(), unknown.Body.String()
				if pattern == "POST /fuel/move" {
					// Missing moves preserve legacy no-op receipts and echo caller input.
					left = normalizeMissingMove(t, absent, foreign)
					right = normalizeMissingMove(t, unknown, missing)
				}
				if absent.Code != unknown.Code || left != right {
					t.Fatalf("foreign %d %s; absent %d %s", absent.Code, absent.Body, unknown.Code, unknown.Body)
				}
				if absent.Code < 400 && pattern != "POST /fuel/move" && !strings.HasPrefix(pattern, "DELETE /fuel/workout") && pattern != "DELETE /fuel/weights/{id}" {
					t.Fatalf("foreign object accepted: %d %s", absent.Code, absent.Body)
				}
				if method != "GET" {
					var restoreModel func()
					if pattern == "POST /fuel/fraction" {
						svc, release := f.service(t, f.b.ID)
						previous := svc.o.Model
						svc.o.Model = &fakeModel{fn: func(ModelInput) string {
							return strings.ReplaceAll(skyrWalnuts, `"needs_fraction":false`, `"needs_fraction":true`)
						}}
						restoreModel = func() { svc.o.Model = previous; release() }
					}
					control := seed(f.bt, f.b.ID)
					if restoreModel != nil {
						restoreModel()
					}
					switch pattern {
					case "PUT /fuel/buttons/{key}", "POST /fuel/buttons/{key}/log":
						requireCode(t, request(control.recent), 200)
					case "DELETE /fuel/workout-buttons/{id}":
						requireCode(t, request(control.workoutButton), 200)
					case "DELETE /fuel/workouts/{id}":
						requireCode(t, request(control.workout), 200)
					case "DELETE /fuel/weights/{id}":
						requireCode(t, request(control.weight), 200)
					case "POST /fuel/turn/{turn_id}/revert":
						// This fixture creates legacy entries without protocol receipts.
						// TestProtocolRound18AccountOptimized covers a successful owned revert.
						requireCode(t, request(control.entry), 404)
					case "POST /fuel/recalibration/revert":
						svc, release := f.service(t, f.b.ID)
						item, ok := svc.journal.Item(control.item)
						if !ok {
							t.Fatal("control item missing")
						}
						op := svc.newCorrectionOp(item, requiredKnown(Macros{Kcal: known(1000)}), "recalibrate", nil)
						svc.stateMu.Lock()
						err := svc.journal.Append(journalRec{T: "txn", Ops: []Op{op}})
						svc.stateMu.Unlock()
						release()
						if err != nil {
							t.Fatal(err)
						}
						requireCode(t, request(control.item), 200)
					case "DELETE /fuel/tokens/{id}":
						token, _, err := f.store.CreateToken(context.Background(), f.b.ID, "own deletion control", "api", "full")
						if err != nil {
							t.Fatal(err)
						}
						requireCode(t, request(token.ID), 204)
					case "POST /fuel/record/void":
						requireCode(t, request(control.record), 200)
					case "POST /fuel/relog":
						requireCode(t, request(control.recent), 200)
					case "POST /fuel/spread/{id}/tap", "POST /fuel/spread/{id}/apply":
						requireCode(t, request(control.spread), 200)
					default:
						requireCode(t, request(control.item), 200)
					}
				}
				if ownMarker != "" {
					requireCode(t, request(ownMarker), 200)
				}
			} else {
				w := f.do(method, path, f.bt, body)
				requireCode(t, w, want)
				if pattern == "POST /fuel/account/apple" {
					if err := f.h.lifecycle.BindAppleSub(context.Background(), f.b.ID, "beta-subject"); err != nil {
						t.Fatal(err)
					}
					previous := f.h.verify
					f.h.verify = func(context.Context, string, string) (string, string, error) { return "beta-subject", "", nil }
					requireCode(t, f.do("POST", path, "", map[string]string{"identity_token": "signed", "nonce": "nonce"}), 200)
					f.h.verify = previous
				}
				for _, secret := range forbidden {
					if bytes.Contains(w.Body.Bytes(), []byte(secret)) {
						t.Fatalf("foreign account data in %s response: %s", class, secret)
					}
				}
				if ownMarker != "" && !strings.Contains(w.Body.String(), ownMarker) {
					t.Fatalf("own account missing from %s: %s", class, w.Body)
				}
				if class == "export" {
					zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
					if err != nil {
						t.Fatal(err)
					}
					for _, file := range zr.File {
						stream, err := file.Open()
						if err != nil {
							t.Fatal(err)
						}
						raw, err := io.ReadAll(stream)
						stream.Close()
						if err != nil {
							t.Fatal(err)
						}
						for _, secret := range forbidden {
							// The legacy missing-move feed echoes the id submitted by B.
							if secret == a.item {
								continue
							}
							if bytes.Contains(raw, []byte(secret)) {
								t.Fatalf("foreign export data: %s", secret)
							}
						}
					}
				}
				if class == "account aggregate" && method == "GET" {
					svc, release := f.service(t, f.b.ID)
					defer release()
					req := httptest.NewRequest(method, path, nil)
					lease, err := f.h.lifecycle.Begin(req.Context(), f.b.ID, f.bid)
					if err != nil {
						t.Fatal(err)
					}
					defer lease.Done()
					p := Principal{f.b.ID, f.bid, "full"}
					ctx := context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease: lease, lifecycle: f.h.lifecycle, principal: p})
					req = req.WithContext(ctx)
					direct := httptest.NewRecorder()
					svc.Handler().ServeHTTP(direct, req)
					if direct.Code != w.Code || direct.Body.String() != w.Body.String() {
						t.Fatalf("aggregate differs from account B's Service")
					}
				}
			}
			if after := snapshotA(); after != before {
				t.Fatal("request with B token changed A's rows")
			}
		})
	}
	requireCode(t, f.do("DELETE", "/fuel/account", f.bt, map[string]string{"authorization_code": "fresh"}), 204)
	if after := snapshotA(); after != before {
		t.Fatal("deleting B changed A")
	}
}

func normalizeMissingMove(t *testing.T, w *httptest.ResponseRecorder, supplied string) string {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if items, ok := v["items"].([]any); !ok || len(items) != 0 {
		t.Fatal("missing move changed food")
	}
	delete(v, "entry_id")
	delete(v, "latency_ms")
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), supplied, "REQUESTED_UNKNOWN_ID")
}

type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("body read before authentication and scope checks")
	return 0, io.EOF
}
func (b unreadBody) Close() error { return nil }

func TestC6AdmissionBeforeBody(t *testing.T) {
	f := newAccountFixture(t)
	for _, tc := range []struct {
		token string
		want  int
	}{{"", 401}, {testToken, 401}, {f.read, 403}} {
		t.Run(fmt.Sprint(tc.want)+tc.token[:min(4, len(tc.token))], func(t *testing.T) {
			r := httptest.NewRequest("POST", "/fuel/log", nil)
			r.Body = unreadBody{t}
			r.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			f.h.Handler().ServeHTTP(w, r)
			requireCode(t, w, tc.want)
		})
	}
	f.h.cfg.QuotaTurnsDay = 1
	if err := f.store.AddUsageWithinQuota(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"), false, accounts.Limits{Turns: 1}); err != nil {
		t.Fatal(err)
	}
	requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "quota-denied-001", "text": "meal"}), 429)
	s, release := f.service(t, f.b.ID)
	defer release()
	rows, err := s.local.db.LocalValues(context.Background(), "")
	if err != nil || len(rows) != 0 {
		t.Fatalf("quota wrote food: %v", err)
	}
}

func TestC6AccountJSONAndPublicLimit(t *testing.T) {
	f := newAccountFixture(t)
	for _, raw := range []string{`{}`, `{"name":"x","scope":"full","unknown":true}`, `{"name":"x","scope":"full"} {}`, strings.Repeat(" ", 65537)} {
		t.Run(fmt.Sprint(len(raw)), func(t *testing.T) {
			r := httptest.NewRequest("POST", "/fuel/tokens", strings.NewReader(raw))
			r.Header.Set("Authorization", "Bearer "+f.bt)
			w := httptest.NewRecorder()
			f.h.Handler().ServeHTTP(w, r)
			requireCode(t, w, 400)
		})
	}
	for i := 0; i < 31; i++ {
		want := 400
		if i == 30 {
			want = 429
		}
		requireCode(t, f.do("POST", "/fuel/account/apple", "", map[string]any{}), want)
	}
}

func TestC6DeletionDrainsBeforeRemovingFiles(t *testing.T) {
	f := newAccountFixture(t)
	svc, release := f.service(t, f.b.ID)
	defer release()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.do("DELETE", "/fuel/account", f.bt, map[string]string{"authorization_code": "fresh"})
	}()
	deadline := time.After(time.Second)
	for {
		account, err := f.store.GetAccount(context.Background(), f.b.ID)
		if err != nil {
			t.Fatal(err)
		}
		if account.Status == accounts.StatusDeleted {
			break
		}
		select {
		case <-deadline:
			t.Fatal("deletion did not mark account")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err := os.Stat(svc.o.StateDir); err != nil {
		t.Fatal("files removed beneath active request")
	}
	select {
	case <-done:
		t.Fatal("deletion did not drain")
	default:
	}
	requireCode(t, f.do("GET", "/fuel/account", f.bt, nil), 401)
	release()
	requireCode(t, <-done, 204)
	if _, err := os.Stat(svc.o.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("files remain: %v", err)
	}
}

type deferredApple struct {
	started chan struct{}
	finish  <-chan struct{}
	fail    bool
	t       *testing.T
}

func (d deferredApple) Revoke(context.Context, string) error {
	return errors.New("subject check required")
}
func (d deferredApple) RevokeForSubject(ctx context.Context, code, sub string) error {
	if code != "fresh-code" || sub != "apple-sub" {
		d.t.Errorf("wrong revocation subject or code")
	}
	close(d.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.finish:
	}
	if d.fail {
		return errors.New("Apple unavailable")
	}
	return nil
}
func TestC6AppleRevocationNeverBlocksDeletion(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := newAccountFixture(t)
			if err := f.h.lifecycle.BindAppleSub(context.Background(), f.b.ID, "apple-sub"); err != nil {
				t.Fatal(err)
			}
			started, finish := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(finish) }) }
			defer release()
			f.h.apple = deferredApple{started, finish, fail, t}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- f.do("DELETE", "/fuel/account", f.bt, map[string]string{"authorization_code": "fresh-code"})
			}()
			select {
			case w := <-done:
				requireCode(t, w, 204)
			case <-time.After(time.Second):
				t.Fatal("Apple blocked deletion")
			}
			<-started
			pending, err := f.store.PendingAppleRevocations(context.Background())
			if err != nil || len(pending) != 1 {
				t.Fatalf("obligation %+v %v", pending, err)
			}
			release()
			f.h.appleWorkers.Wait()
			pending, err = f.store.PendingAppleRevocations(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if fail {
				want = 1
			}
			if len(pending) != want {
				t.Fatalf("pending %d want %d", len(pending), want)
			}
		})
	}
}

func TestC6RechecksTokenAfterRegistryWait(t *testing.T) {
	for _, path := range []string{"/fuel/day", "/fuel/export"} {
		t.Run(path, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.registry.mu.Lock()
			f.h.registry.max = 1
			f.h.registry.mu.Unlock()
			_, release := f.service(t, f.a.ID)
			defer release()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- f.do("GET", path, f.bt, nil) }()
			select {
			case <-done:
				t.Fatal("request did not wait for registry capacity")
			case <-time.After(20 * time.Millisecond):
			}
			if err := f.store.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
				t.Fatal(err)
			}
			release()
			requireCode(t, <-done, 401)
		})
	}
}

type pausedAccountBody struct {
	io.Reader
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (b *pausedAccountBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered); <-b.resume })
	return b.Reader.Read(p)
}
func (*pausedAccountBody) Close() error { return nil }

func TestC6RevokedBodyCannotCreateCredentials(t *testing.T) {
	for _, route := range []struct{ path, body string }{
		{"/fuel/tokens", `{"name":"late","scope":"full"}`},
		{"/fuel/link", `{"purpose":"telegram"}`},
	} {
		t.Run(route.path, func(t *testing.T) {
			f := newAccountFixture(t)
			body := &pausedAccountBody{Reader: strings.NewReader(route.body), entered: make(chan struct{}), resume: make(chan struct{})}
			r := httptest.NewRequest("POST", route.path, nil)
			r.Body = body
			r.Header.Set("Authorization", "Bearer "+f.bt)
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { w := httptest.NewRecorder(); f.h.Handler().ServeHTTP(w, r); result <- w }()
			<-body.entered
			_, other, err := f.store.CreateToken(context.Background(), f.b.ID, "replacement", "app", "full")
			if err != nil {
				t.Fatal(err)
			}
			requireCode(t, f.do("DELETE", "/fuel/tokens/"+f.bid, other, nil), 204)
			before, err := f.store.ListTokens(context.Background(), f.b.ID)
			if err != nil {
				t.Fatal(err)
			}
			close(body.resume)
			requireCode(t, <-result, 401)
			after, err := f.store.ListTokens(context.Background(), f.b.ID)
			if err != nil || len(before) != len(after) {
				t.Fatal("revoked request created a token", err)
			}
			var codes int
			if err := f.h.reads.QueryRow("SELECT count(*) FROM link_codes WHERE account_id = ?", f.b.ID).Scan(&codes); err != nil || codes != 0 {
				t.Fatal("revoked request created a code", err)
			}
		})
	}
}

func TestC6ModelCannotCommitAfterTransition(t *testing.T) {
	for _, change := range []string{"disable", "delete", "disable-enable", "revoke-replace"} {
		t.Run(change, func(t *testing.T) {
			f := newAccountFixture(t)
			svc, release := f.service(t, f.b.ID)
			defer release()
			svc.o.Commit = AccountCommit
			entered, resume := make(chan struct{}), make(chan struct{})
			svc.o.Model = &fakeModel{fn: func(ModelInput) string { close(entered); <-resume; return skyrWalnuts }}
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response <- f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "fenced-model-001", "text": "meal"})
			}()
			<-entered
			transition := make(chan error, 1)
			switch change {
			case "revoke-replace":
				err := f.h.lifecycle.RevokeToken(context.Background(), f.b.ID, f.bid)
				if err == nil {
					_, _, err = f.store.CreateToken(context.Background(), f.b.ID, "replacement", "app", "full")
				}
				transition <- err
			default:
				go func() {
					if change == "delete" {
						_, err := f.h.lifecycle.Delete(context.Background(), f.b.ID)
						transition <- err
					} else {
						transition <- f.h.lifecycle.Disable(context.Background(), f.b.ID)
					}
				}()
				deadline := time.After(time.Second)
				for {
					a, err := f.store.GetAccount(context.Background(), f.b.ID)
					if err != nil {
						t.Fatal(err)
					}
					if a.Status != accounts.StatusActive {
						break
					}
					select {
					case <-deadline:
						t.Fatal("status did not change")
					case <-time.After(time.Millisecond):
					}
				}
				if change == "disable-enable" {
					if err := f.h.lifecycle.Enable(context.Background(), f.b.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			close(resume)
			requireCode(t, <-response, 401)
			if err := <-transition; err != nil {
				t.Fatal(err)
			}
			rows, err := svc.local.db.LocalValues(context.Background(), "")
			if err != nil || len(rows) != 0 {
				t.Fatal("late model wrote food", err)
			}
			events, err := svc.local.db.LocalEvents(context.Background(), "journal")
			if err != nil || len(events) != 0 {
				t.Fatal("late model journaled", err)
			}
		})
	}
}

func TestC6QuotaReplayAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		concurrent bool
	}{{"sequential", false}, {"concurrent", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.cfg.QuotaTurnsDay = 1
			body := map[string]string{"client_id": "quota-replay-0001", "text": "meal"}
			results := make(chan *httptest.ResponseRecorder, 4)
			run := func() { results <- f.do("POST", "/fuel/log", f.bt, body) }
			for i := 0; i < 4; i++ {
				if tc.concurrent {
					go run()
				} else {
					run()
				}
			}
			for i := 0; i < 4; i++ {
				requireCode(t, <-results, 200)
			}
			usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || usage.Turns != 1 {
				t.Fatalf("usage %+v: %v", usage, err)
			}
			requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "quota-replay-0002", "text": "meal"}), 429)
		})
	}
	for _, body := range []map[string]string{
		{"client_id": "invalid-log-001"},
		{"client_id": "invalid-log-002", "text": "meal", "local_time": "bad"},
		{"client_id": "invalid-log-003", "text": "meal", "intent": "later"},
	} {
		f := newAccountFixture(t)
		w := f.do("POST", "/fuel/log", f.bt, body)
		if w.Code < 400 {
			t.Fatalf("invalid request succeeded: %s", w.Body)
		}
		usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
		if err != nil || usage.Turns != 0 {
			t.Fatalf("invalid request charged: %+v %v", usage, err)
		}
	}
}

func TestC6CleanupCrashBoundaries(t *testing.T) {
	for _, step := range []int{0, 1, 2, 3, 4} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.stop()
			<-f.h.done
			ctx := context.Background()
			dir, _ := accounts.AccountDir(f.cfg.AccountsRoot, f.b.ID)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "private"), []byte("health"), 0600); err != nil {
				t.Fatal(err)
			}
			cleanup, err := f.h.lifecycle.Delete(ctx, f.b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if step >= 1 {
				if err := cleanup.Drain(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if step >= 2 {
				if err := cleanup.Close(ctx, func(context.Context) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if step >= 3 {
				if err := cleanup.Remove(ctx, func(context.Context) error { return os.RemoveAll(dir) }); err != nil {
					t.Fatal(err)
				}
			}
			if step >= 4 {
				if err := cleanup.Done(ctx); err != nil {
					t.Fatal(err)
				}
			}
			f.h.Close()
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := accounts.Open(filepath.Join(f.cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			owner, err := accounts.AcquireOwner(f.cfg.AccountsRoot)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := NewRegistry(f.cfg.AccountsRoot, 2, time.Hour, 1, func(context.Context, string, string, chan struct{}) (AccountService, error) {
				t.Error("cleanup opened a Service")
				return nil, errors.New("unexpected open")
			})
			if err != nil {
				t.Fatal(err)
			}
			h, err := NewAccountHandler(f.cfg, store, registry, noAppleKeys{}, nil, owner)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			pending, err := h.lifecycle.PendingCleanups(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatal("cleanup obligation remains", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("private files remain", err)
			}
			if _, _, err := registry.Acquire(ctx, f.b.ID); !errors.Is(err, accounts.ErrUnauthorized) && !errors.Is(err, accounts.ErrInactive) {
				t.Fatal("deleted service reopened", err)
			}
		})
	}
}

// accountDataSnapshot compares every logical SQLite table and every auxiliary file.
func accountDataSnapshot(t *testing.T, svc *Service) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(svc.o.StorePath)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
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
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := map[string]any{}
	for _, table := range tables {
		rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(table, `"`, `""`) + `"`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var records []string
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range dest {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, string(raw))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		sort.Strings(records)
		snapshot["table:"+table] = records
	}
	err = filepath.WalkDir(svc.o.StateDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || path == svc.o.StorePath || strings.HasPrefix(path, svc.o.StorePath+"-") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(svc.o.StateDir, path)
		if err != nil {
			return err
		}
		snapshot["file:"+rel] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestC6ConsumerStoreAndIsolation(t *testing.T) {
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Commit = AccountCommit })
	a, releaseA := f.service(t, f.a.ID)
	defer releaseA()
	b, releaseB := f.service(t, f.b.ID)
	defer releaseB()
	if _, err := a.local.db.ListButtons(context.Background()); err != nil {
		t.Fatal("Service handle lacks consumer option", err)
	}
	for _, tc := range []struct{ path, body, list string }{
		{"/fuel/workout-buttons", `{"label":"Run","kcal":100,"minutes":10}`, "/fuel/buttons"},
		{"/fuel/workouts", `{"client_id":"workout-isolation","label":"Run","kcal":100,"minutes":10}`, "/fuel/workouts"},
		{"/fuel/weights", `{"client_id":"weight-isolation","kg":80}`, "/fuel/weights"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			create := func(token string) string {
				var body map[string]any
				if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
					t.Fatal(err)
				}
				w := f.do("POST", tc.path, token, body)
				requireCode(t, w, 200)
				var obj map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
					t.Fatal(err)
				}
				id, ok := obj["id"].(string)
				if !ok {
					t.Fatal("missing object id", w.Body.String())
				}
				return id
			}
			aid, bid := create(f.at), create(f.bt)
			before := accountDataSnapshot(t, a)
			foreign := f.do("DELETE", tc.path+"/"+aid, f.bt, nil)
			absent := f.do("DELETE", tc.path+"/missing", f.bt, nil)
			if foreign.Code != absent.Code || foreign.Body.String() != absent.Body.String() {
				t.Fatal("foreign object differs from absent")
			}
			requireCode(t, f.do("DELETE", tc.path+"/"+bid, f.bt, nil), 200)
			w := f.do("GET", tc.list, f.bt, nil)
			requireCode(t, w, 200)
			if strings.Contains(w.Body.String(), aid) {
				t.Fatal("foreign object leaked")
			}
			if after := accountDataSnapshot(t, a); before != after {
				t.Fatal("mutated foreign account store")
			}
		})
	}
	for _, route := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/fuel/goals", map[string]any{"goals": map[string]string{"schema": "fuel.goals/1"}, "base_revision": nil}},
	} {
		t.Run(route.path, func(t *testing.T) {
			before := accountDataSnapshot(t, a)
			requireCode(t, f.do(route.method, route.path, f.bt, route.body), 200)
			if after := accountDataSnapshot(t, a); before != after {
				t.Fatal("mutated foreign account store")
			}
		})
	}
	logged := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "button-control-001", "text": "meal"})
	requireCode(t, logged, 200)
	uses, err := b.local.db.LoggedUses(context.Background(), "0001-01-01")
	if err != nil || len(uses) == 0 {
		t.Fatal("button control missing", err)
	}
	requireCode(t, f.do("PUT", "/fuel/buttons/"+uses[0].Key, f.bt, map[string]any{"pin_rank": 1}), 200)
	raw, _, err := consumerGoals(context.Background(), b.local.db)
	if err != nil || raw == "" {
		t.Fatal("consumer route did not use Service store", err)
	}
	metadata := f.do("GET", "/fuel/account", f.bt, nil)
	requireCode(t, metadata, 200)
	if !strings.Contains(metadata.Body.String(), `"has_goals":true`) {
		t.Fatal("account metadata ignored consumer goals", metadata.Body.String())
	}
	// A consumer account lists the consumer features and no records.
	var meta struct {
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(metadata.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"accounts", "tokens", "export", "goals", "buttons", "workouts", "weights"} {
		if !slices.Contains(meta.Features, want) {
			t.Fatalf("feature %q missing in %v", want, meta.Features)
		}
	}
	if slices.Contains(meta.Features, "records") {
		t.Fatalf("a consumer account must not list records: %v", meta.Features)
	}
	revision := consumerRevision(raw)
	before := accountDataSnapshot(t, a)
	requireCode(t, f.do("DELETE", "/fuel/goals", f.bt, map[string]any{"base_revision": revision}), 200)
	if after := accountDataSnapshot(t, a); before != after {
		t.Fatal("goals deletion mutated A")
	}
}

func TestC6PendingAdminRunsAutomatically(t *testing.T) {
	f := newAccountFixture(t)
	request, err := f.store.Submit(context.Background(), accounts.AdminDisable, f.b.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.store.Wait(context.Background(), request, 3*time.Second)
	if err != nil || result.Error != "" {
		t.Fatal("owner did not process queue", err, result.Error)
	}
	requireCode(t, f.do("GET", "/fuel/account", f.bt, nil), 401)
}

func accountControlSnapshot(t *testing.T, f *accountFixture, id string) string {
	t.Helper()
	snapshot := map[string][]string{}
	for _, table := range []string{"accounts", "tokens", "link_codes", "telegram_links", "usage", "account_lifecycle", "apple_revocations"} {
		key := "account_id"
		if table == "accounts" {
			key = "id"
		}
		rows, err := f.h.reads.Query("SELECT * FROM "+table+" WHERE "+key+" = ?", id)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var records []string
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range dest {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, string(raw))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		sort.Strings(records)
		snapshot[table] = records
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f *accountFixture) ownerWrite(t *testing.T, svc *Service, fn func() error) {
	t.Helper()
	err := AccountOwnerCommit(context.Background(), f.h.lifecycle, svc.o.AccountID, func(ctx context.Context) error {
		return svc.withAccountWrites(ctx, func(context.Context) error { return fn() })
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestC6FailedAdmissionRetry(t *testing.T) {
	for _, scenario := range []string{"model-failure", "concurrent", "service-reopen", "lost-counter-ack", "before-counter", "changed-body"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.cfg.QuotaTurnsDay = 1
			svc, release := f.service(t, f.b.ID)
			svc.o.Model = &fakeModel{fn: func(ModelInput) string { return "invalid" }}
			body := map[string]string{"client_id": "failed-admission-0001", "text": "meal"}
			requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 502)
			if _, ok := svc.lookupIdem(body["client_id"]); ok {
				t.Fatal("test needs no stored response receipt")
			}
			if scenario == "lost-counter-ack" || scenario == "before-counter" {
				path := filepath.Join(svc.o.StateDir, "admissions.json")
				var receipt quotaReceipt
				var at string
				err := f.h.reads.QueryRow("SELECT request_hash, day, created_at FROM admissions WHERE account_id = ? AND client_id = ?", f.b.ID, body["client_id"]).Scan(&receipt.Hash, &receipt.Day, &at)
				if err != nil {
					t.Fatal(err)
				}
				receipt.At, _ = time.Parse(time.RFC3339Nano, at)
				receipts := map[string]quotaReceipt{}
				if scenario == "lost-counter-ack" {
					db, err := sql.Open("sqlite", filepath.Join(f.cfg.AccountsRoot, "accounts.sqlite"))
					if err != nil {
						t.Fatal(err)
					}
					_, err = db.Exec("DELETE FROM admissions WHERE account_id = ? AND client_id = ?", f.b.ID, body["client_id"])
					db.Close()
					if err != nil {
						t.Fatal(err)
					}
				}

				receipt.Charged = false
				if scenario == "before-counter" {
					// A new pending identity has not incremented the counter yet.
					receipt.Before = 1
					f.h.cfg.QuotaTurnsDay = 2
					body["client_id"] = "pending-admission-0002"
				}
				receipts[body["client_id"]] = receipt
				raw, _ := json.Marshal(receipts)
				f.ownerWrite(t, svc, func() error { return writeAccountFile(path, raw) })
			}
			release()
			if scenario == "service-reopen" {
				f.h.registry.closeEntry(f.b.ID)
			}
			if scenario == "changed-body" {
				body["text"] = "different meal"
			}
			var wg sync.WaitGroup
			count := 1
			if scenario == "concurrent" {
				count = 5
			}
			for i := 0; i < count; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					w := f.do("POST", "/fuel/log", f.bt, body)
					want := 502
					if scenario == "service-reopen" {
						want = 200
					}
					if scenario == "changed-body" {
						want = 409
					}
					if w.Code != want {
						t.Errorf("retry: %d %s", w.Code, w.Body)
					}
				}()
			}
			wg.Wait()
			u, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			want := 1
			if scenario == "before-counter" {
				want = 2
			}
			if err != nil || u.Turns != want {
				t.Fatalf("usage %+v: %v", u, err)
			}
		})
	}
}

func enableAccountWeb(t *testing.T, f *accountFixture) {
	t.Helper()
	f.h.cfg.WebEnabled = true
	f.h.cfg.PublicOrigin = "https://fuel.example"
	if err := f.h.openAccountWeb(); err != nil {
		t.Fatal(err)
	}
}

func browserRequest(f *accountFixture, method, path, token string, cookie *http.Cookie, csrf, origin string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if csrf != "" {
		r.Header.Set(webCSRFHeader, csrf)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	f.h.Handler().ServeHTTP(w, r)
	return w
}

func TestC6BrowserLinkFlow(t *testing.T) {
	for _, scenario := range []string{"success", "code-alone", "wrong-secret", "unconfirmed", "expired", "used", "other-account-confirm", "read-confirm", "api-confirm", "revoked-confirmation", "disabled", "origin", "restart"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAccountFixture(t)
			enableAccountWeb(t, f)
			svcA, releaseA := f.service(t, f.a.ID)
			defer releaseA()
			beforeA := accountDataSnapshot(t, svcA)
			defer func() {
				if after := accountDataSnapshot(t, svcA); after != beforeA {
					t.Fatal("browser flow changed A")
				}
			}()
			secret := strings.Repeat("ab", 32)
			start := browserRequest(f, "POST", "/fuel/session/link/start", "", nil, "", f.h.cfg.PublicOrigin, map[string]string{"browser_secret": secret})
			requireCode(t, start, 200)
			code := decode[map[string]any](t, start)["code"].(string)
			if len(code) != 8 {
				t.Fatal("invalid code length")
			}
			if scenario != "unconfirmed" {
				token := f.bt
				want := 204
				if scenario == "read-confirm" {
					token, want = f.read, 403
				}
				if scenario == "api-confirm" {
					_, plain, err := f.store.CreateToken(context.Background(), f.b.ID, "API confirmation", accounts.KindAPI, accounts.ScopeFull)
					if err != nil {
						t.Fatal(err)
					}
					token, want = plain, 403
				}
				requireCode(t, f.do("POST", "/fuel/link/confirm", token, map[string]string{"code": code}), want)
			}
			if scenario == "other-account-confirm" {
				requireCode(t, f.do("POST", "/fuel/link/confirm", f.at, map[string]string{"code": code}), 400)
			}
			if scenario == "expired" {
				_, err := f.h.webLinks.Exec("UPDATE browser_links SET expires=0")
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "revoked-confirmation" {
				if err := f.h.lifecycle.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "disabled" {
				if err := f.h.lifecycle.Disable(context.Background(), f.b.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "restart" {
				if err := f.h.webLinks.Close(); err != nil {
					t.Fatal(err)
				}
				if err := f.h.openAccountWeb(); err != nil {
					t.Fatal(err)
				}
			}
			origin := f.h.cfg.PublicOrigin
			if scenario == "origin" {
				origin = "https://attacker.example"
			}
			if scenario == "code-alone" {
				secret = ""
			}
			if scenario == "wrong-secret" {
				secret = strings.Repeat("cd", 32)
			}
			body := map[string]string{"code": code, "browser_secret": secret}
			w := browserRequest(f, "POST", "/fuel/session/link", "", nil, "", origin, body)
			want := 400
			switch scenario {
			case "success", "used", "other-account-confirm", "restart":
				want = 200
			case "disabled", "revoked-confirmation":
				want = 401
			case "origin":
				want = 403
			}
			requireCode(t, w, want)
			if want != 200 {
				if len(w.Result().Cookies()) != 0 {
					t.Fatal("failed link set cookie")
				}
				return
			}
			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatal("no cookie")
			}
			cookie := cookies[0]
			if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || !strings.HasPrefix(cookie.Value, "fuel_") {
				t.Fatal("unsafe cookie")
			}
			account, scope, tokenID, err := f.store.Resolve(context.Background(), cookie.Value)
			if err != nil || account.ID != f.b.ID || scope != "full" || !f.h.webToken(context.Background(), account.ID, tokenID) {
				t.Fatal("cookie not bound to B web token", err)
			}
			csrf := decode[map[string]any](t, w)["csrf"].(string)
			for _, tc := range []struct {
				name, method, path, token, csrf, origin string
				want                                    int
			}{
				{"read", "GET", "/fuel/account", "", "", "", 200},
				{"session", "GET", "/fuel/session", "", "", "", 200},
				{"bearer-wins", "GET", "/fuel/account", "wrong", "", "", 401},
				{"missing-csrf", "POST", "/fuel/tokens", "", "", origin, 403},
				{"wrong-origin", "POST", "/fuel/tokens", "", csrf, "https://wrong.example", 403},
				{"write", "POST", "/fuel/tokens", "", csrf, origin, 201},
			} {
				t.Run(tc.name, func(t *testing.T) {
					requireCode(t, browserRequest(f, tc.method, tc.path, tc.token, cookie, tc.csrf, tc.origin, map[string]string{"name": "browser-owned", "scope": "read"}), tc.want)
				})
			}
			if scenario == "used" {
				requireCode(t, browserRequest(f, "POST", "/fuel/session/link", "", nil, "", origin, body), 400)
			}
			requireCode(t, browserRequest(f, "DELETE", "/fuel/session", "", cookie, csrf, origin, nil), 204)
			requireCode(t, browserRequest(f, "GET", "/fuel/account", "", cookie, "", "", nil), 401)
		})
	}
}

func TestC6BrowserSessionPolicy(t *testing.T) {
	for _, scenario := range []string{"slide", "cap", "expired", "sixth", "logout-all", "cross-site"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAccountFixture(t)
			enableAccountWeb(t, f)
			link := func() (*http.Cookie, string, string) {
				secret := strings.Repeat("ab", 32)
				start := browserRequest(f, "POST", "/fuel/session/link/start", "", nil, "", f.h.cfg.PublicOrigin, map[string]string{"browser_secret": secret})
				requireCode(t, start, 200)
				code := decode[map[string]any](t, start)["code"].(string)
				requireCode(t, f.do("POST", "/fuel/link/confirm", f.bt, map[string]string{"code": code}), 204)
				w := browserRequest(f, "POST", "/fuel/session/link", "", nil, "", f.h.cfg.PublicOrigin, map[string]string{"code": code, "browser_secret": secret})
				requireCode(t, w, 200)
				cookie := w.Result().Cookies()[0]
				_, _, id, err := f.store.Resolve(context.Background(), cookie.Value)
				if err != nil {
					t.Fatal(err)
				}
				return cookie, decode[map[string]any](t, w)["csrf"].(string), id
			}
			cookie, csrf, id := link()
			now := time.Now()
			switch scenario {
			case "slide", "cap", "expired":
				created := now.Add(-20 * 24 * time.Hour)
				expires := now.Add(time.Hour)
				if scenario == "cap" {
					created = now.Add(-89 * 24 * time.Hour)
				}
				if scenario == "expired" {
					expires = now.Add(-time.Second)
				}
				if _, err := f.h.webLinks.Exec("UPDATE browser_sessions SET created=?,seen=?,expires=? WHERE token_id=?", created.Unix(), now.Add(-2*time.Hour).Unix(), expires.Unix(), id); err != nil {
					t.Fatal(err)
				}
				w := browserRequest(f, "GET", "/fuel/session", "", cookie, "", "", nil)
				if scenario == "expired" {
					requireCode(t, w, 401)
					return
				}
				requireCode(t, w, 200)
				if len(w.Result().Cookies()) != 1 {
					t.Fatal("session did not slide")
				}
				var expiry int64
				if err := f.h.webLinks.QueryRow("SELECT expires FROM browser_sessions WHERE token_id=?", id).Scan(&expiry); err != nil {
					t.Fatal(err)
				}
				if scenario == "cap" && expiry != created.Add(webSessionCap).Unix() {
					t.Fatal("session exceeded absolute cap")
				}
				if scenario == "slide" && time.Unix(expiry, 0).Sub(now) < webSessionSlide-time.Minute {
					t.Fatal("session did not renew")
				}
			case "sixth":
				for i := 0; i < 5; i++ {
					link()
				}
				requireCode(t, browserRequest(f, "GET", "/fuel/account", "", cookie, "", "", nil), 401)
			case "logout-all":
				other, _, _ := link()
				requireCode(t, browserRequest(f, "DELETE", "/fuel/session?all=1", "", cookie, csrf, f.h.cfg.PublicOrigin, nil), 204)
				requireCode(t, browserRequest(f, "GET", "/fuel/account", "", other, "", "", nil), 401)
			case "cross-site":
				for _, site := range []string{"same-site", "cross-site"} {
					r := httptest.NewRequest("GET", "/fuel/account", nil)
					r.AddCookie(cookie)
					r.Header.Set("Sec-Fetch-Site", site)
					w := httptest.NewRecorder()
					f.h.Handler().ServeHTTP(w, r)
					requireCode(t, w, 403)
				}
			}
		})
	}
}

func TestC6AtomicQuotaAdmission(t *testing.T) {
	for _, fail := range []string{"counter", "identity"} {
		t.Run(fail, func(t *testing.T) {
			f := newAccountFixture(t)
			f.h.cfg.QuotaTurnsDay = 2
			svc, release := f.service(t, f.b.ID)
			svc.o.Model = &fakeModel{fn: func(ModelInput) string { return "invalid" }}
			release()
			requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "atomic-first-001", "text": "meal"}), 502)
			db, err := sql.Open("sqlite", filepath.Join(f.cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			trigger := `CREATE TRIGGER admission_failure BEFORE INSERT ON admissions BEGIN SELECT RAISE(FAIL, 'identity failure'); END`
			if fail == "counter" {
				trigger = `CREATE TRIGGER admission_failure BEFORE UPDATE ON usage BEGIN SELECT RAISE(FAIL, 'counter failure'); END`
			}
			if _, err := db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			body := map[string]string{"client_id": "atomic-second-002", "text": "meal"}
			requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 503)
			usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || usage.Turns != 1 {
				t.Fatal("counter escaped rollback", usage, err)
			}
			var count int
			if err := db.QueryRow("SELECT count(*) FROM admissions WHERE account_id = ?", f.b.ID).Scan(&count); err != nil || count != 1 {
				t.Fatal("identity escaped rollback", count, err)
			}
			if _, err := db.Exec("DROP TRIGGER admission_failure"); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 502)
			}
			usage, err = f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || usage.Turns != 2 {
				t.Fatal("retry charged twice", usage, err)
			}
		})
	}
}

func TestC6ExportScratchCleanup(t *testing.T) {
	for _, mode := range []string{"success", "nonregular", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			s, release := f.service(t, f.b.ID)
			defer release()
			if mode == "nonregular" {
				if err := os.Symlink("missing", filepath.Join(s.photos.dir, "invalid")); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "revoked" {
				if err := f.store.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
					t.Fatal(err)
				}
			}
			want := 200
			if mode == "nonregular" {
				want = 503
			}
			if mode == "revoked" {
				want = 401
			}
			requireCode(t, f.do("GET", "/fuel/export", f.bt, nil), want)
			paths, err := filepath.Glob(filepath.Join(f.cfg.AccountsRoot, ".fuel-export-*"))
			if err != nil || len(paths) != 0 {
				t.Fatal("export scratch survived", paths, err)
			}
		})
	}
}

func TestC6HistoricalButtonOwnership(t *testing.T) {
	for _, mode := range []string{"fix", "undo", "foreign", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
			w := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "history-button-01", "text": "meal"})
			requireCode(t, w, 200)
			logged := decode[LogResponse](t, w)
			s, release := f.service(t, f.b.ID)
			uses, err := s.local.db.LoggedUses(context.Background(), "0001-01-01")
			defer release()
			if err != nil || len(uses) == 0 {
				t.Fatal(uses, err)
			}
			key := ""
			for _, use := range uses {
				if use.Name == logged.Items[0].Item {
					key = use.Key
				}
			}
			if key == "" {
				t.Fatal("missing original key")
			}
			if mode == "fix" || mode == "undo" {
				body := map[string]any{"client_id": "history-change-01", "item_id": logged.Items[0].ItemID}
				if mode == "fix" {
					body["portion_g"] = 50
				}
				requireCode(t, f.do("POST", "/fuel/"+mode, f.bt, body), 200)
				current, err := s.local.db.LoggedUses(context.Background(), "0001-01-01")
				if err != nil {
					t.Fatal(err)
				}
				for _, use := range current {
					if use.Key == key {
						t.Fatal("test key is still active")
					}
				}
			}
			tok, want := f.bt, 200
			if mode == "foreign" {
				tok, want = f.at, 404
			}
			if mode == "unknown" {
				key, want = "unknown-key", 404
			}
			requireCode(t, f.do("PUT", "/fuel/buttons/"+key, tok, map[string]any{"pin_rank": 1}), want)
		})
	}
}

func TestC6ProtocolRouteGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			calls := 0
			f := newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, enabled
				o.ProtocolProvider, o.ProtocolModel = "fake", "route-test"
				o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Missing: []string{"item"}, Choices: []turnproto.Choice{}}}}
				}, &calls)
			})
			body := map[string]string{"client_id": "protocol-gate-001", "text": "meal"}
			w := f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, w, 200)
			out := decode[LogResponse](t, w)
			if enabled {
				if calls != 1 {
					t.Fatal("protocol not called", calls)
				}
			} else if calls != 0 || len(out.Items) != 2 {
				t.Fatal("legacy route changed", calls, out)
			}
			before := append([]byte{}, w.Body.Bytes()...)
			requireCode(t, f.do("GET", "/fuel/entry/"+out.EntryID, f.bt, nil), 200)
			s, release := f.service(t, f.b.ID)
			s.o.TurnProtocolEnabled = false
			s.o.ProtocolProvider, s.o.ProtocolModel = "changed", "changed"
			release()
			w = f.do("POST", "/fuel/log", f.bt, body)
			requireCode(t, w, 200)
			if !bytes.Equal(before, w.Body.Bytes()) {
				t.Fatal("replay changed")
			}
			body["text"] = "different"
			requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 409)
			usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || usage.Turns != 1 {
				t.Fatal("replay quota", usage, err)
			}
		})
	}
}

type accountTestKeys struct{ key *rsa.PublicKey }

func (k accountTestKeys) Key(context.Context, string) (*rsa.PublicKey, error) { return k.key, nil }

func TestC6ProtocolPhotoGoalsIsolation(t *testing.T) {
	calls := 0
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer, o.TurnProtocolEnabled = true, true
		o.ProtocolProvider, o.ProtocolModel = "fake", "e2e"
		o.ProtocolTransport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
			if strings.Contains(c.Message.Text, "50 g") {
				return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Rice"), "portion_g", 50, nil)}
			}
			if len(c.Photos.Items) != 1 {
				t.Fatalf("photo context: %+v", c.Photos)
			}
			food := executorFood("Rice")
			add := executorAdd(c, food, "add")
			payload := add.Payload.(turnproto.Add)
			payload.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
			add.Payload = payload
			dish := turnproto.Dish{Name: food.Item, Kind: food.Kind, PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: food.Nutrients.DishValues()}
			return []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Lunch", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{dish}}}, add}
		}, &calls)
	})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.h.cfg.Signup = "open"
	f.h.verify = func(ctx context.Context, token, nonce string) (string, string, error) {
		return accounts.VerifyAppleIdentityToken(ctx, token, f.cfg.AppleAudience, accountTestKeys{&key.PublicKey}, time.Now(), nonce)
	}
	signIn := func(sub string) (string, string) {
		header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test"})
		claims, _ := json.Marshal(map[string]any{"iss": "https://appleid.apple.com", "aud": f.cfg.AppleAudience, "sub": sub, "nonce": "nonce", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
		input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
		sum := sha256.Sum256([]byte(input))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		w := f.do("POST", "/fuel/account/apple", "", map[string]string{"identity_token": input + "." + base64.RawURLEncoding.EncodeToString(sig), "nonce": "nonce"})
		requireCode(t, w, 200)
		out := decode[map[string]string](t, w)
		return out["account_id"], out["token"]
	}
	idA, tokenA := signIn("photo-account-a")
	_, tokenB := signIn("photo-account-b")
	goals := map[string]any{"schema": "fuel.goals/1", "tz": "Europe/Zurich", "energy": map[string]any{"mode": "fixed", "baseline_kcal": 2200}, "targets": []any{map[string]any{"metric": "kcal", "kind": "range", "value": map[string]any{"of_energy": 1}}}}
	requireCode(t, f.do("PUT", "/fuel/goals", tokenA, map[string]any{"goals": goals, "base_revision": nil}), 200)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("client_id", "photo-protocol-001")
	_ = form.WriteField("text", "Rice")
	part, err := form.CreateFormFile("image", "meal.jpg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(testJPEG(100, 100))
	_ = form.Close()
	req := httptest.NewRequest("POST", "/fuel/log", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+tokenA)
	w := httptest.NewRecorder()
	f.h.Handler().ServeHTTP(w, req)
	requireCode(t, w, 200)
	logged := decode[LogResponse](t, w)
	if logged.Status != StatusDone || len(logged.Items) != 1 || len(logged.PhotoIDs) != 1 {
		svc, release := f.service(t, idA)
		turn, err := svc.local.db.GetTurn(context.Background(), logged.EntryID)
		release()
		t.Fatalf("photo log status=%s failure=%s err=%v; protocol facade must attach Options.PendingTelegram", logged.Status, turn.Failure, err)
	}
	if macroByKey(logged.Snapshot, "kcal").Target == nil || *macroByKey(logged.Snapshot, "kcal").Target != 2200 {
		t.Fatal("embedded goals missing", macroByKey(logged.Snapshot, "kcal"))
	}
	corrected := f.do("POST", "/fuel/log", tokenA, map[string]string{"client_id": "photo-correct-002", "text": "The Rice was 50 g"})
	requireCode(t, corrected, 200)
	if decode[LogResponse](t, corrected).Status != StatusDone {
		t.Fatal(corrected.Body)
	}
	snap := f.do("GET", "/fuel/snapshot", tokenA, nil)
	requireCode(t, snap, 200)
	snapshot := decode[Snapshot](t, snap)
	if macroByKey(snapshot, "kcal").Target == nil || *macroByKey(snapshot, "kcal").Target != 2200 || macroByKey(snapshot, "kcal").Consumed != 50 {
		t.Fatalf("goals/correction: %+v", macroByKey(snapshot, "kcal"))
	}
	for _, path := range []string{"/fuel/entry/" + logged.EntryID, "/fuel/photo/" + logged.PhotoIDs[0]} {
		requireCode(t, f.do("GET", path, tokenB, nil), 404)
	}
	for _, path := range []string{"/fuel/day", "/fuel/feed", "/fuel/spreads", "/fuel/goals"} {
		w := f.do("GET", path, tokenB, nil)
		requireCode(t, w, 200)
		if strings.Contains(w.Body.String(), "Rice") || strings.Contains(w.Body.String(), logged.EntryID) || strings.Contains(w.Body.String(), "2200") {
			t.Fatalf("account leak %s: %s", path, w.Body)
		}
	}
	if calls != 2 {
		t.Fatal("model calls", calls)
	}
}

func TestC6PendingTelegramReader(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		done, terminal, work, attempts int
		kind, retry, offset            string
		foreign, want                  bool
	}{
		{name: "accepted", kind: "food", want: true},
		{name: "remembered offset", kind: "food", offset: "-10800", want: true},
		{name: "running", kind: "food", attempts: 1, want: true},
		{name: "future retry", kind: "food", retry: "2099-01-01T00:00:00Z", want: true},
		{name: "done", kind: "food", done: 1},
		{name: "terminal", kind: "food", terminal: 1},
		{name: "delivery only", kind: "food", work: 1},
		{name: "command", kind: "start"},
		{name: "foreign", kind: "food", foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
			f.h.cfg.TelegramEnabled = true
			links, err := f.h.TelegramLinks()
			if err != nil {
				t.Fatal(err)
			}
			options := f.h.TelegramOptions()
			options.Links, options.LinkCommits = links, true
			bot, err := NewTelegramAccountsBot(TelegramOptions{Token: "fake", StateDir: f.cfg.AccountsRoot}, options)
			if err != nil {
				t.Fatal(err)
			}
			defer bot.Close()
			requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]string{"schema": "fuel.goals/1", "tz": "Pacific/Auckland"}}), 200)
			id := f.b.ID
			if tc.foreign {
				id = f.a.ID
			}
			principal, _ := json.Marshal(TelegramPrincipal{AccountID: id})
			messages, _ := json.Marshal([]*tgMessage{{Date: time.Date(2026, 10, 1, 22, 0, 0, 0, time.UTC).Unix(), Text: "rice", Caption: "dinner"}})
			_, err = bot.db.Exec(`INSERT INTO telegram_jobs(job_key,principal,messages,accepted_at,done,terminal_at,work_done,attempts,kind,retry_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, "job-1", principal, messages, "2026-10-01T22:00:01Z", tc.done, tc.terminal, tc.work, tc.attempts, tc.kind, tc.retry)
			if err != nil {
				t.Fatal(err)
			}
			s, release := f.service(t, f.b.ID)
			defer release()
			if tc.offset != "" {
				f.ownerWrite(t, s, func() error { return s.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", tc.offset) })
			}
			reader := &ProtocolServiceReader{Service: s, PendingTelegram: f.h}
			out, err := reader.protocolPendingTelegram(context.Background())
			if err != nil || !out.Complete || out.Unavailable {
				t.Fatal(out, err)
			}
			if (len(out.Items) == 1) != tc.want {
				t.Fatalf("jobs %+v", out.Items)
			}
			if tc.want {
				item := out.Items[0]
				wantDate := "2026-10-02"
				if tc.offset != "" {
					wantDate = "2026-10-01"
				}
				if item.Date != wantDate || item.Text != "rice\ndinner" || item.EntryID != "telegram:job-1" || item.State == "" {
					t.Fatal(item)
				}
			}
		})
	}
}

func macroByKey(s Snapshot, key string) MacroState {
	for _, m := range s.Macros {
		if m.Key == key {
			return m
		}
	}
	return MacroState{}
}

func TestC6SnapshotGoalsHook(t *testing.T) {
	for _, mode := range []string{"absent", "set", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
			if mode != "absent" {
				w := f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]any{"schema": "fuel.goals/1", "targets": []any{map[string]any{"metric": "protein_g", "kind": "floor", "value": map[string]any{"abs": 123}}}}})
				requireCode(t, w, 200)
				if mode == "deleted" {
					revision := decode[map[string]any](t, w)["revision"]
					requireCode(t, f.do("DELETE", "/fuel/goals", f.bt, map[string]any{"base_revision": revision}), 200)
				}
			}
			w := f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "goals-snapshot-01", "text": "meal"})
			requireCode(t, w, 200)
			embedded := decode[LogResponse](t, w).Snapshot
			get := f.do("GET", "/fuel/snapshot", f.bt, nil)
			requireCode(t, get, 200)
			for _, snapshot := range []Snapshot{embedded, decode[Snapshot](t, get)} {
				protein := macroByKey(snapshot, "protein_g")
				// An account has no built-in targets: only a stored goals document sets one.
				if mode == "set" {
					if protein.Target == nil || *protein.Target != 123 {
						t.Fatal(mode, protein)
					}
				} else if protein.Target != nil {
					t.Fatal(mode, "an account without goals must have no target", protein)
				}
			}
		})
	}
}

func TestC6ProtocolAdmissionRules(t *testing.T) {
	for _, mode := range []string{"concurrent", "restart", "invalid_output", "transport_error", "revoked", "disconnect", "quota", "invalid_input", "reservation_failure"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			var f *accountFixture
			var cancel context.CancelFunc
			f = newAccountFixture(t, func(o *Options) {
				o.Consumer, o.TurnProtocolEnabled = true, true
				o.ProtocolProvider, o.ProtocolModel = "fake", "admission"
				answer := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Missing: []string{"item"}, Choices: []turnproto.Choice{}}}}
				}, &calls)
				o.ProtocolTransport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
					switch mode {
					case "invalid_output":
						calls++
						return json.RawMessage(`{"invalid":true}`), TransportUsage{}, nil
					case "transport_error":
						calls++
						return nil, TransportUsage{}, errors.New("provider failed")
					case "revoked":
						if err := f.store.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
							t.Fatal(err)
						}
					case "disconnect":
						cancel()
					}
					return answer.Call(ctx, in)
				})
			})
			f.h.cfg.QuotaTurnsDay = 1
			body := map[string]string{"client_id": "protocol-admit-01", "text": "meal"}
			var admissionDB *sql.DB
			if mode == "reservation_failure" {
				svc, release := f.service(t, f.b.ID)
				var err error
				admissionDB, err = sql.Open("sqlite", svc.o.StorePath)
				release()
				if err != nil {
					t.Fatal(err)
				}
				defer admissionDB.Close()
				if _, err := admissionDB.Exec("CREATE TRIGGER admission_failure BEFORE INSERT ON turns BEGIN SELECT RAISE(FAIL, 'reservation failed'); END"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "invalid_input" {
				body["local_time"] = "bad"
			}
			if mode == "quota" {
				if err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.b.ID, func(ctx context.Context) error {
					return f.store.AddUsage(ctx, f.b.ID, time.Now().UTC().Format("2006-01-02"), false)
				}); err != nil {
					t.Fatal(err)
				}
			}
			var results []*httptest.ResponseRecorder
			if mode == "concurrent" {
				results = make([]*httptest.ResponseRecorder, 4)
				var wg sync.WaitGroup
				for i := range results {
					wg.Add(1)
					go func(i int) { defer wg.Done(); results[i] = f.do("POST", "/fuel/log", f.bt, body) }(i)
				}
				wg.Wait()
			} else if mode == "disconnect" {
				raw, _ := json.Marshal(body)
				ctx, c := context.WithCancel(context.Background())
				cancel = c
				defer c()
				r := httptest.NewRequest("POST", "/fuel/log", bytes.NewReader(raw)).WithContext(ctx)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer "+f.bt)
				w := httptest.NewRecorder()
				f.h.Handler().ServeHTTP(w, r)
				results = append(results, w)
			} else {
				results = append(results, f.do("POST", "/fuel/log", f.bt, body))
			}
			want := 200
			switch mode {
			case "quota":
				want = 429
			case "invalid_input":
				want = 400
			case "revoked":
				want = 401
			case "reservation_failure":
				want = 503
			}
			for _, w := range results {
				requireCode(t, w, want)
			}
			if mode == "reservation_failure" {
				if _, err := admissionDB.Exec("DROP TRIGGER admission_failure"); err != nil {
					t.Fatal(err)
				}
				requireCode(t, f.do("POST", "/fuel/log", f.bt, body), 200)
			}
			if mode == "restart" {
				f.h.registry.closeEntry(f.b.ID)
			}
			if want == 200 {
				replay := f.do("POST", "/fuel/log", f.bt, body)
				requireCode(t, replay, 200)
				if !bytes.Equal(results[0].Body.Bytes(), replay.Body.Bytes()) {
					t.Fatal("changed replay")
				}
			}
			expectedCalls := 1
			if mode == "quota" || mode == "invalid_input" {
				expectedCalls = 0
			}
			if calls != expectedCalls {
				t.Fatal("transport calls", calls)
			}
			usage, err := f.store.GetUsage(context.Background(), f.b.ID, time.Now().UTC().Format("2006-01-02"))
			turns := 1
			if mode == "invalid_input" {
				turns = 0
			}
			if err != nil || usage.Turns != turns {
				t.Fatal("usage", usage, err)
			}
		})
	}
}
