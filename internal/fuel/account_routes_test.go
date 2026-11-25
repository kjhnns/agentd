package fuel

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func newAccountFixture(t *testing.T) *accountFixture {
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
		svc, err := New(Options{AccountID: id, DisableRemote: true, ModelSlots: slots, Model: model, StateDir: dir,
			FoodVar: "Food", BodyVar: "Body", BPVar: "BP", SymptomVar: "Symptom", Now: func() time.Time { return time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC) },
			Vars: &VariablesHTTP{Base: "https://no-outbound.invalid", Client: &http.Client{Transport: failOutbound{t}}}})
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
	f.h, err = NewAccountHandler(cfg, store, registry, noAppleKeys{}, nil)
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
				err = f.store.Disable(context.Background(), a.ID)
			case "deleted":
				err = f.store.Delete(context.Background(), a.ID)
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
			f.h.cfg.InviteCodesFile = filepath.Join(f.cfg.AccountsRoot, "invites")
			if err := os.WriteFile(f.h.cfg.InviteCodesFile, []byte("INVITE\nSECOND\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.known {
				if err := f.store.BindAppleSub(context.Background(), f.a.ID, tc.sub); err != nil {
					t.Fatal(err)
				}
				if tc.disabled {
					if err := f.store.Disable(context.Background(), f.a.ID); err != nil {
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
					err := f.h.reserveTurn(w, r, Principal{f.b.ID, f.bid, "full"})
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
	seed := func(token, id string) owned {
		w := f.do("POST", "/fuel/log", token, map[string]string{"client_id": "isolation-seed-001", "text": "private meal"})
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
		w = f.do("POST", "/fuel/record", token, map[string]any{"client_id": "isolation-record-001", "type": "blood_pressure", "data": bp(128, 82)})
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
	snapshotA := func() string {
		rows, err := svcA.local.db.LocalValues(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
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
				if ownMarker != "" {
					requireCode(t, request(ownMarker), 200)
				}
			} else {
				w := f.do(method, path, f.bt, body)
				requireCode(t, w, want)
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
			if err := f.store.BindAppleSub(context.Background(), f.b.ID, "apple-sub"); err != nil {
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
