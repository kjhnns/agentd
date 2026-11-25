package fuel

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rsa"
	"database/sql"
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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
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
		opts := Options{AdmitLog: func(ctx context.Context, photo bool) error { return f.h.AdmitTurn(ctx, photo) }, AccountID: id, DisableRemote: true, ModelSlots: slots, Model: model, StateDir: dir,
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
				Goals    bool `json:"has_goals"`
				Telegram bool `json:"telegram_linked"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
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
					ctx := context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease, f.h.lifecycle, p})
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
			photo, err := svc.photos.save([]byte("private photo"))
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
	f := newAccountFixture(t)
	type owned struct{ item, entry, photo, spread, record, recent string }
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
		v.photo, err = svc.photos.save([]byte(id + " private photo"))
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
		if err := svc.journal.Append(journalRec{T: "txn", Spread: &sp}); err != nil {
			t.Fatal(err)
		}
		v.spread = sp.ID
		w = f.do("POST", "/fuel/record", token, map[string]any{"client_id": fmt.Sprintf("isolation-record-%03d", seedIndex), "type": "blood_pressure", "data": bp(128, 82)})
		requireCode(t, w, 200)
		record := decode[recResp](t, w)
		if record.Record == nil {
			t.Fatalf("record missing: %s", w.Body)
		}
		v.record = record.Record.RecordID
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
		return v
	}
	a, b := seed(f.at, f.a.ID), seed(f.bt, f.b.ID)
	// Prove the foreign ids identify real objects before testing their absence in B.
	for _, pair := range [][2]string{{"entry", a.entry}, {"photo", a.photo}, {"spread", a.spread}, {"record", a.record}} {
		requireCode(t, f.do("GET", "/fuel/"+pair[0]+"/"+pair[1], f.at, nil), 200)
	}
	svcA, releaseA := f.service(t, f.a.ID)
	defer releaseA()
	snapshotA := func() string { return accountDataSnapshot(t, svcA) + accountControlSnapshot(t, f, f.a.ID) }
	before := snapshotA()
	patterns := serviceRegistrations(t)
	for _, pattern := range f.h.patterns {
		if pattern != "/fuel/" {
			patterns = append(patterns, pattern)
		}
	}
	forbidden := []string{f.a.ID, f.aid, a.item, a.entry, a.photo, a.spread, a.record, "alpha-private"}
	for index, pattern := range patterns {
		t.Run(pattern, func(t *testing.T) {
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				method, path = "GET", pattern+"not-registered"
			}
			body := map[string]any{"client_id": fmt.Sprintf("isolation-route-%03d", index)}
			foreign, missing, key, ownMarker := "", "", "", ""
			class := ""
			want := 200
			switch pattern {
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
					p := strings.ReplaceAll(path, "{id}", id)
					body["client_id"] = fmt.Sprintf("isolation-%03d-%s", index, hashOf(id)[:8])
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
				if absent.Code < 400 && pattern != "POST /fuel/move" {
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
					req = req.WithContext(WithPrincipal(req.Context(), Principal{f.b.ID, f.bid, "full"}))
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
		{"PUT", "/fuel/buttons/owned-key", map[string]any{"pin_rank": 1}},
	} {
		t.Run(route.path, func(t *testing.T) {
			before := accountDataSnapshot(t, a)
			requireCode(t, f.do(route.method, route.path, f.bt, route.body), 200)
			if after := accountDataSnapshot(t, a); before != after {
				t.Fatal("mutated foreign account store")
			}
		})
	}
	raw, _, err := consumerGoals(context.Background(), b.local.db)
	if err != nil || raw == "" {
		t.Fatal("consumer route did not use Service store", err)
	}
	metadata := f.do("GET", "/fuel/account", f.bt, nil)
	requireCode(t, metadata, 200)
	if !strings.Contains(metadata.Body.String(), `"has_goals":true`) {
		t.Fatal("account metadata ignored consumer goals", metadata.Body.String())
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
