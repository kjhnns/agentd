package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
				if err := refuseMigratedState(source); err == nil {
					t.Fatal("source lacks migration fence")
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
	bot, err := newAccountsBot(cfg, h)
	if err != nil || bot == nil {
		h.Close()
		store.Close()
		t.Fatalf("account Telegram startup: %v", err)
	}
	defer store.Close()
	defer h.Close()
	defer bot.Close()
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/fuel/day", created.Token, 200}, {"GET", "/fuel/day", cfg.Token, 401},
		{"POST", "/fuel/session", "", 404}, {"POST", "/fuel/session/link", "", 403},
		{"POST", "/fuel/link/confirm", created.Token, 400}, {"GET", "/fuel/web/", "", 200},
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
			owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			lifecycle, err := accounts.NewLifecycle(context.Background(), store, owner, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			switch status {
			case "disabled":
				err = lifecycle.Disable(context.Background(), account.ID)
			case "deleted":
				_, err = lifecycle.Delete(context.Background(), account.ID)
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

func TestC6AdminOnlineCoordinator(t *testing.T) {
	cfg := adminConfig(t)
	ctx := context.Background()
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	lifecycle, err := accounts.NewLifecycle(ctx, store, owner, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	account, err := store.CreateAccount(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"disable", account.ID}, {"enable", account.ID}, {"bind-apple", account.ID, "verified-sub"}} {
		t.Run(args[0], func(t *testing.T) {
			result := make(chan error, 1)
			go func() { var out bytes.Buffer; result <- runAdmin(ctx, cfg, args, &out) }()
			deadline := time.After(2 * time.Second)
			for {
				if err := lifecycle.RunPending(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-result:
					if err != nil {
						t.Fatal(err)
					}
					return
				case <-deadline:
					t.Fatal("admin request not completed")
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
	for _, args := range [][]string{{"create-account"}, {"invite", "create", "1"}} {
		if err := runAdmin(ctx, cfg, args, &bytes.Buffer{}); err == nil {
			t.Fatal("non-owner provisioned credentials")
		}
	}
	if _, err := accounts.AcquireOwner(cfg.AccountsRoot); !errors.Is(err, accounts.ErrOwnerHeld) {
		t.Fatalf("second owner: %v", err)
	}
}

func TestC6AdminInviteCreate(t *testing.T) {
	for _, tc := range []struct {
		n    string
		want int
	}{{"2", 2}, {"0", 0}, {"-1", 0}, {"bad", 0}} {
		t.Run(tc.n, func(t *testing.T) {
			cfg := adminConfig(t)
			var out bytes.Buffer
			err := runAdmin(context.Background(), cfg, []string{"invite", "create", tc.n}, &out)
			if tc.want == 0 {
				if err == nil {
					t.Fatal("invalid invite count accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var codes []string
			if err := json.Unmarshal(out.Bytes(), &codes); err != nil || len(codes) != tc.want {
				t.Fatal("invite response", err)
			}
			store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for i, code := range codes {
				if len(code) != 12 {
					t.Fatal("code length")
				}
				if _, err := store.SignInAppleWithInvite(context.Background(), fmt.Sprint(i), "", code); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestC6ImportLockAndDryRun(t *testing.T) {
	for _, locked := range []bool{false, true} {
		for _, dry := range []bool{false, true} {
			t.Run(fmt.Sprintf("locked=%v/dry=%v", locked, dry), func(t *testing.T) {
				cfg := adminConfig(t)
				source := t.TempDir()
				if err := os.WriteFile(filepath.Join(source, "journal.jsonl"), []byte("legacy-data"), 0600); err != nil {
					t.Fatal(err)
				}
				id, err := fuel.EnsureAccountID(source)
				if err != nil {
					t.Fatal(err)
				}
				if locked {
					owner, err := accounts.AcquireOwner(source)
					if err != nil {
						t.Fatal(err)
					}
					defer owner.Close()
				}
				before, err := os.ReadDir(source)
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"create-account", "--import-state", source}
				if dry {
					args = append(args, "--dry-run")
				}
				var out bytes.Buffer
				err = runAdmin(context.Background(), cfg, args, &out)
				if locked {
					if !errors.Is(err, accounts.ErrOwnerHeld) {
						t.Fatalf("lock bypass: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if dry {
					after, err := os.ReadDir(source)
					if err != nil || len(after) != len(before) {
						t.Fatal("dry run changed source", err)
					}
					root, err := os.ReadDir(cfg.AccountsRoot)
					if err != nil || len(root) != 0 {
						t.Fatal("dry run changed account root", err)
					}
					if !strings.Contains(out.String(), "11 bytes") {
						t.Fatal("missing sizes", out.String())
					}
					return
				}
				var result struct {
					ID string `json:"account_id"`
				}
				if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.ID != id {
					t.Fatal("legacy id lost", err)
				}
				out.Reset()
				if err := runAdmin(context.Background(), cfg, args, &out); err != nil {
					t.Fatal("cannot resume moved source", err)
				}
			})
		}
	}
}

func TestC6ImportCrashBoundaries(t *testing.T) {
	for _, step := range []string{"record", "account", "move", "token"} {
		t.Run(step, func(t *testing.T) {
			cfg := adminConfig(t)
			source := t.TempDir()
			id, err := fuel.EnsureAccountID(source)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "private"), []byte("health"), 0600); err != nil {
				t.Fatal(err)
			}
			dir, _ := accounts.AccountDir(cfg.AccountsRoot, id)
			sum := sha256.Sum256([]byte(source))
			recordPath := filepath.Join(cfg.AccountsRoot, fmt.Sprintf("import-%x.json", sum[:16]))
			raw, _ := json.Marshal(importRecord{Source: source, AccountID: id})
			if err := os.WriteFile(recordPath, raw, 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			args := []string{"create-account", "--import-state", source}
			if step == "account" {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := runAdmin(context.Background(), cfg, args, &out); err == nil {
					t.Fatal("expected destination conflict")
				}
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			}
			if step == "move" {
				store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				store.Close()
				db, err := sql.Open("sqlite", filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`CREATE TRIGGER stop_import_token BEFORE INSERT ON tokens BEGIN SELECT RAISE(FAIL,'crash before token'); END`); err != nil {
					t.Fatal(err)
				}
				if err := runAdmin(context.Background(), cfg, args, &out); err == nil {
					t.Fatal("expected token failure")
				}
				if _, err := os.Stat(filepath.Join(dir, "private")); err != nil {
					t.Fatal("move did not precede token", err)
				}
				if _, err := db.Exec("DROP TRIGGER stop_import_token"); err != nil {
					t.Fatal(err)
				}
			}
			if step == "token" {
				if err := runAdmin(context.Background(), cfg, args, &out); err != nil {
					t.Fatal(err)
				}
				out.Reset()
			}
			if err := runAdmin(context.Background(), cfg, args, &out); err != nil {
				t.Fatal(err)
			}
			var result struct {
				ID    string `json:"account_id"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.ID != id {
				t.Fatal("resume changed identity", err, out.String())
			}
			raw, err = os.ReadFile(filepath.Join(dir, "private"))
			if err != nil || string(raw) != "health" {
				t.Fatal("lost data", err)
			}
			store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			list, err := store.ListAccounts(context.Background())
			if err != nil || len(list) != 1 {
				t.Fatal("duplicate import accounts", err)
			}
			if _, _, _, err := store.Resolve(context.Background(), result.Token); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestC6DaemonStateOwnership(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			cfg := adminConfig(t)
			cfg.AccountsEnabled = enabled
			cfg.StateDir = t.TempDir()
			owner, err := acquireDaemonState(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			id, err := os.ReadFile(filepath.Join(cfg.StateDir, "account-id"))
			if err != nil {
				t.Fatal(err)
			}
			if second, err := acquireDaemonState(cfg); !errors.Is(err, accounts.ErrOwnerHeld) {
				if second != nil {
					second.Close()
				}
				t.Fatal("second daemon acquired state", err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, err := acquireDaemonState(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			after, err := os.ReadFile(filepath.Join(cfg.StateDir, "account-id"))
			if err != nil || !bytes.Equal(id, after) {
				t.Fatal("restart changed identity", err)
			}
		})
	}
}

func TestC6AccountStartupOwnerGate(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprint(held), func(t *testing.T) {
			cfg := adminConfig(t)
			if held {
				owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
			}
			h, store, err := buildAccounts(cfg)
			if held {
				if err == nil {
					h.Close()
					store.Close()
					t.Fatal("second owner admitted")
				}
				if !errors.Is(err, accounts.ErrOwnerHeld) {
					t.Fatal("did not enforce root ownership", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			h.Close()
			store.Close()
			owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
			if err != nil {
				t.Fatal("shutdown leaked owner lock", err)
			}
			owner.Close()
		})
	}
}

func TestC6ImportFenceRecovery(t *testing.T) {
	steps := []string{"fence", "record", "directory", "move:account-id", "move:private", "move:photos", "sync-source", "sync-destination", "sync-source-parent", "sync-destination-parent", "synced", "account", "token"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			cfg := adminConfig(t)
			source := t.TempDir()
			id, err := fuel.EnsureAccountID(source)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := accounts.AcquireOwner(source)
			if err != nil {
				t.Fatal(err)
			}
			lock.Close()
			inode, err := os.Stat(filepath.Join(source, "owner.lock"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "private"), []byte("health"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(source, "photos"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "photos", "image"), []byte("photo"), 0600); err != nil {
				t.Fatal(err)
			}
			dir, _ := accounts.AccountDir(cfg.AccountsRoot, id)
			target := step
			switch step {
			case "sync-source":
				target = "sync:" + source
			case "sync-destination":
				target = "sync:" + dir
			case "sync-source-parent":
				target = "sync:" + filepath.Dir(source)
			case "sync-destination-parent":
				target = "sync:" + filepath.Dir(dir)
			}
			crash := errors.New("injected crash")
			err = importAccountSteps(context.Background(), cfg, source, &bytes.Buffer{}, func(at string) error {
				if at == target {
					return crash
				}
				return nil
			})
			if !errors.Is(err, crash) {
				t.Fatalf("checkpoint not reached: %v", err)
			}
			for _, enabled := range []bool{false, true} {
				startup := cfg
				startup.StateDir, startup.AccountsEnabled = source, enabled
				if owner, err := acquireDaemonState(startup); err == nil {
					owner.Close()
					t.Fatalf("startup passed fence, accounts=%v", enabled)
				}
			}
			after, err := os.Stat(filepath.Join(source, "owner.lock"))
			if err != nil || !os.SameFile(inode, after) {
				t.Fatal("source lock replaced", err)
			}
			if step != "account" && step != "token" {
				h, store, err := buildAccounts(cfg)
				if err != nil {
					t.Fatal(err)
				}
				list, err := store.ListAccounts(context.Background())
				if err != nil || len(list) != 0 {
					t.Fatal("pending account published", list, err)
				}
				if _, release, err := h.TelegramOptions().Registry.Acquire(context.Background(), id); err == nil {
					release()
					t.Fatal("pending Service opened")
				}
				if err := store.BindAppleSub(context.Background(), id, "subject"); err == nil {
					t.Fatal("pending account bound")
				}
				h.Close()
				store.Close()
			}
			for retry := 0; retry < 2; retry++ {
				var out bytes.Buffer
				if err := importAccount(context.Background(), cfg, source, &out); err != nil {
					t.Fatal("resume", err)
				}
				var result map[string]string
				if err := json.Unmarshal(out.Bytes(), &result); err != nil || result["account_id"] != id {
					t.Fatal("identity changed", err, out.String())
				}
			}
			for name, want := range map[string]string{"private": "health", "photos/image": "photo"} {
				raw, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(raw) != want {
					t.Fatal("lost data", name, err)
				}
			}
			if err := refuseMigratedState(source); err == nil {
				t.Fatal("completed import lost fence")
			}
		})
	}
}

func TestC6ImportFilesystemPreflight(t *testing.T) {
	for _, dry := range []bool{false, true} {
		t.Run(fmt.Sprint(dry), func(t *testing.T) {
			cfg := adminConfig(t)
			source := t.TempDir()
			cfg.AccountsRoot = "/proc/fuel-import-must-not-create"
			var src, dest syscall.Stat_t
			if err := syscall.Stat(source, &src); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Stat("/proc", &dest); err != nil {
				t.Skip("proc filesystem unavailable")
			}
			if src.Dev == dest.Dev {
				t.Skip("needs a distinct read-only filesystem")
			}
			args := []string{"create-account", "--import-state", source}
			if dry {
				args = append(args, "--dry-run")
			}
			err := runAdmin(context.Background(), cfg, args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "share a filesystem") {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(source)
			if err != nil || len(entries) != 0 {
				t.Fatal("preflight created source files", err)
			}
			if _, err := os.Stat(cfg.AccountsRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("preflight created root", err)
			}
		})
	}
}

func TestC6ImportPaths(t *testing.T) {
	for _, mode := range []string{"new-root", "source-symlink", "root-alias-inside-source"} {
		t.Run(mode, func(t *testing.T) {
			cfg := adminConfig(t)
			source := t.TempDir()
			switch mode {
			case "new-root":
				cfg.AccountsRoot = filepath.Join(cfg.AccountsRoot, "new", "nested")
			case "source-symlink":
				alias := filepath.Join(t.TempDir(), "source")
				if err := os.Symlink(source, alias); err != nil {
					t.Fatal(err)
				}
				source = alias
			case "root-alias-inside-source":
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(source, alias); err != nil {
					t.Fatal(err)
				}
				cfg.AccountsRoot = filepath.Join(alias, "accounts-root")
			}
			var dry bytes.Buffer
			err := importDryRun(cfg, source, &dry)
			if (err == nil) != (mode == "new-root") {
				t.Fatalf("dry run: %v", err)
			}
			err = importAccount(context.Background(), cfg, source, &bytes.Buffer{})
			if (err == nil) != (mode == "new-root") {
				t.Fatalf("import: %v", err)
			}
		})
	}
}

func TestC6AccountsOffLeavesDatabaseUntouched(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			cfg := adminConfig(t)
			cfg.AccountsEnabled = false
			cfg.StoreMode, cfg.StateDir, cfg.Token = "local", t.TempDir(), "legacy-token"
			path := filepath.Join(cfg.AccountsRoot, "accounts.sqlite")
			var before []byte
			if existing {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("CREATE TABLE sentinel(value TEXT); PRAGMA user_version = 2"); err != nil {
					t.Fatal(err)
				}
				db.Close()
				before, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := buildAccounts(cfg); err == nil {
				t.Fatal("constructed account service while disabled")
			}
			if err := runAdmin(context.Background(), cfg, []string{"list"}, &bytes.Buffer{}); err == nil {
				t.Fatal("account admin enabled implicitly")
			}
			svc, err := build(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
			svc.Close()
			after, err := os.ReadFile(path)
			if existing {
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("legacy mode changed accounts database", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("legacy mode created accounts database", err)
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("legacy mode opened accounts sidecar", suffix, err)
				}
			}
		})
	}
}

func TestC6ImportedAccountDeletion(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprint(reopen), func(t *testing.T) {
			cfg := adminConfig(t)
			ctx := context.Background()
			source := t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "food"), []byte("private food"), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := importAccount(ctx, cfg, source, &out); err != nil {
				t.Fatal(err)
			}
			var result struct {
				ID    string `json:"account_id"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			path := filepath.Join(cfg.AccountsRoot, "accounts.sqlite")
			store, err := accounts.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			l, err := accounts.NewLifecycle(ctx, store, owner, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.Delete(ctx, result.ID); err != nil {
				t.Fatal(err)
			}
			dir, _ := accounts.AccountDir(cfg.AccountsRoot, result.ID)
			if err := l.Cleanup(ctx, result.ID, func(context.Context) error { return os.RemoveAll(dir) }); err != nil {
				t.Fatal(err)
			}
			if reopen {
				store.Close()
				store, err = accounts.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
			}
			hash := sha256.Sum256([]byte(result.Token))
			for _, suffix := range []string{"", "-wal"} {
				raw, err := os.ReadFile(path + suffix)
				if suffix == "-wal" && errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil || bytes.Contains(raw, []byte(source)) || bytes.Contains(raw, hash[:]) {
					t.Fatal("private import data remains in accounts file", suffix, err)
				}
			}
			sum := sha256.Sum256([]byte(source))
			for _, artifact := range []string{filepath.Join(source, importFenceName), filepath.Join(cfg.AccountsRoot, fmt.Sprintf("import-%x.json", sum[:16]))} {
				raw, err := os.ReadFile(artifact)
				if err != nil {
					t.Fatal(err)
				}
				for _, forbidden := range []string{source, cfg.AccountsRoot, "entries", "private food", `"food"`} {
					if bytes.Contains(raw, []byte(forbidden)) {
						t.Fatalf("private import data in %s: %s", artifact, raw)
					}
				}
				var record map[string]string
				if err := json.Unmarshal(raw, &record); err != nil || len(record) != 3 || record["source_hash"] != fmt.Sprintf("%x", sum[:]) || record["account_id"] != result.ID || record["state"] != "complete" {
					t.Fatalf("invalid fence %s: %v", raw, err)
				}
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("imported account files remain", err)
			}
		})
	}
}
