package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel"
	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

func adminConfig(t *testing.T) fuel.DaemonConfig {
	t.Helper()
	cfg := fuel.DefaultDaemonConfig()
	cfg.AccountsEnabled = true
	cfg.AccountsRoot = t.TempDir()
	cfg.AppleAudience, cfg.AppleTeamID, cfg.AppleKeyID = "app.fuel", "team", "key"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ApplePrivateKey = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	cfg.ModelKey = "test-model-key"
	return cfg
}

func TestC6AdminCommands(t *testing.T) {
	for _, importState := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "import"}[importState], func(t *testing.T) {
			cfg := adminConfig(t)
			var out bytes.Buffer
			args := []string{"create-account"}
			source := ""
			if importState {
				source = filepath.Join(t.TempDir(), "legacy")
				if err := os.Mkdir(source, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(source, "journal.jsonl"), []byte("legacy-data"), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--import-state", source)
			}
			if err := runAdmin(context.Background(), cfg, args, &out); err != nil {
				t.Fatal(err)
			}
			var created struct {
				ID    string `json:"account_id"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal(out.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			account, scope, _, err := store.Resolve(context.Background(), created.Token)
			if err != nil || scope != "full" || account.ID != created.ID {
				t.Fatalf("bootstrap %v", err)
			}
			dir, err := accounts.AccountDir(cfg.AccountsRoot, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if importState {
				raw, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
				if err != nil || string(raw) != "legacy-data" {
					t.Fatalf("import: %s %v", raw, err)
				}
				if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("source not moved: %v", err)
				}
			}
			for _, tc := range []struct {
				name string
				args []string
				bad  bool
			}{
				{"bind", []string{"bind-apple", created.ID, "subject"}, false},
				{"binding conflict", []string{"bind-apple", created.ID, "other"}, true},
				{"list", []string{"list"}, false},
				{"usage", []string{"usage", created.ID, "2026-11-25"}, false},
				{"usage all", []string{"usage"}, false},
				{"disable", []string{"disable", created.ID}, false},
				{"enable", []string{"enable", created.ID}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					out.Reset()
					err := runAdmin(context.Background(), cfg, tc.args, &out)
					if (err != nil) != tc.bad {
						t.Fatal(err)
					}
					if tc.name == "disable" {
						if _, _, _, err := store.Resolve(context.Background(), created.Token); err == nil {
							t.Fatal("disabled token accepted")
						}
					}
					if tc.name == "enable" {
						if _, _, _, err := store.Resolve(context.Background(), created.Token); err != nil {
							t.Fatal(err)
						}
					}
					if tc.name == "list" && !strings.Contains(out.String(), created.ID) {
						t.Fatal("missing account")
					}
					if tc.name == "usage" && !strings.Contains(out.String(), `"turns":0`) {
						t.Fatal(out.String())
					}
				})
			}
		})
	}
}

func TestC6AdminValidation(t *testing.T) {
	cfg := adminConfig(t)
	for _, args := range [][]string{nil, {"unknown"}, {"create-account", "unexpected"}, {"create-account", "--import-state", "/no-such-fuel-test-directory"}, {"create-account", "--import-state", cfg.AccountsRoot}, {"bind-apple"}, {"list", "extra"}, {"disable"}, {"enable"}, {"usage", "missing-account"}, {"usage", "a", "day", "extra"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out bytes.Buffer
			if err := runAdmin(context.Background(), cfg, args, &out); err == nil {
				t.Fatal("accepted invalid admin input")
			}
		})
	}
	cfg.AccountsEnabled = false
	if err := runAdmin(context.Background(), cfg, []string{"list"}, &bytes.Buffer{}); err == nil {
		t.Fatal("admin enabled implicitly")
	}
}

type adminNoOutbound struct{ t *testing.T }

func (tr adminNoOutbound) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.t.Errorf("outbound request: %s", r.URL)
	return nil, errors.New("outbound forbidden")
}

func TestC6AccountDaemonWiring(t *testing.T) {
	cfg := adminConfig(t)
	cfg.Token = "legacy-token"
	cfg.VariablesKey = "legacy-vars-key"
	cfg.StravaDir = filepath.Join(t.TempDir(), "private-strava")
	cfg.TelegramEnabled = true
	cfg.TelegramToken = "bot-secret"
	cfg.WebEnabled = true
	cfg.PublicOrigin = "https://fuel.example"
	cfg.ChatBackend = "agent"
	cfg.AgentOpToken = "agent-secret"
	cfg.QuestionBackend = "agent"
	cfg.RecalibrateEnabled = true
	var out bytes.Buffer
	if err := runAdmin(context.Background(), cfg, []string{"create-account"}, &out); err != nil {
		t.Fatal(err)
	}
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	http.DefaultTransport = adminNoOutbound{t}
	defer func() { http.DefaultTransport = original }()
	h, store, err := buildAccounts(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer h.Close()
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/fuel/day", created.Token, 200}, {"GET", "/fuel/day", cfg.Token, 401},
		{"POST", "/fuel/session", "", 404}, {"POST", "/fuel/session/link", "", 404},
		{"POST", "/fuel/link/confirm", created.Token, 404}, {"GET", "/fuel/web/", "", 200},
		{"GET", "/fuel/account", "", 401},
	} {
		t.Run(tc.method+tc.path+tc.token[:min(4, len(tc.token))], func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			req.AddCookie(&http.Cookie{Name: "__Host-fuel_session", Value: created.Token})
			w := httptest.NewRecorder()
			h.Handler().ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if len(w.Result().Cookies()) != 0 {
				t.Fatal("issued web cookie")
			}
		})
	}
}

func TestC6AccountStartupValidation(t *testing.T) {
	for _, name := range []string{"private key", "model key", "idle"} {
		t.Run(name, func(t *testing.T) {
			cfg := adminConfig(t)
			switch name {
			case "private key":
				cfg.ApplePrivateKey = "not a key"
			case "model key":
				cfg.ModelKey = ""
			case "idle":
				cfg.ServiceIdle = (-time.Minute).String()
			}
			h, store, err := buildAccounts(cfg)
			if err == nil {
				h.Close()
				store.Close()
				t.Fatal("accepted invalid startup config")
			}
		})
	}
}

func TestC6AdminUsageAcrossStatuses(t *testing.T) {
	for _, status := range []string{"active", "disabled", "deleted"} {
		t.Run(status, func(t *testing.T) {
			cfg := adminConfig(t)
			store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			account, err := store.CreateAccount(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.AddUsage(context.Background(), account.ID, "2026-11-25", true); err != nil {
				t.Fatal(err)
			}
			switch status {
			case "disabled":
				err = store.Disable(context.Background(), account.ID)
			case "deleted":
				err = store.Delete(context.Background(), account.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := runAdmin(context.Background(), cfg, []string{"usage", account.ID, "2026-11-25"}, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), `"turns":1`) || !strings.Contains(out.String(), `"photo_turns":1`) {
				t.Fatal(out.String())
			}
			for _, day := range []string{"wrong", "2026-02-30"} {
				if err := runAdmin(context.Background(), cfg, []string{"usage", account.ID, day}, &out); err == nil {
					t.Fatal("invalid day accepted")
				}
			}
		})
	}
}
