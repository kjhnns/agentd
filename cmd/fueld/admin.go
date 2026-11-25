package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kjhnns/agentd/internal/fuel"
	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

func adminCLI(args []string, out io.Writer) error {
	config := fuel.DefaultConfigPath()
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-config" || args[i] == "--config" {
			i++
			if i == len(args) {
				return errors.New("config path required")
			}
			config = args[i]
		} else {
			rest = append(rest, args[i])
		}
	}
	cfg, err := fuel.LoadDaemonConfig(config)
	if err != nil {
		return err
	}
	return runAdmin(context.Background(), cfg, rest, out)
}

func runAdmin(ctx context.Context, cfg fuel.DaemonConfig, args []string, out io.Writer) error {
	if !cfg.AccountsEnabled {
		return errors.New("admin needs accounts_enabled")
	}
	if err := cfg.ValidateAccounts(); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("admin command required")
	}
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	emit := func(value any) error { return json.NewEncoder(out).Encode(value) }
	switch args[0] {
	case "create-account":
		flags := flag.NewFlagSet("create-account", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		source := flags.String("import-state", "", "move a stopped legacy state directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected create-account arguments")
		}
		if *source != "" {
			*source, err = filepath.Abs(*source)
			if err != nil {
				return err
			}
			info, err := os.Lstat(*source)
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("import-state must be a directory")
			}
			root := filepath.Clean(cfg.AccountsRoot)
			if rel, err := filepath.Rel(*source, root); err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
				return errors.New("import-state must not contain accounts_root")
			}
			if rel, err := filepath.Rel(root, *source); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return errors.New("import-state must be outside accounts_root")
			}
		}
		account, err := store.CreateAccount(ctx, "")
		if err != nil {
			return err
		}
		dir, _ := accounts.AccountDir(cfg.AccountsRoot, account.ID)
		if err = os.MkdirAll(filepath.Dir(dir), 0700); err == nil {
			if *source == "" {
				err = os.Mkdir(dir, 0700)
			} else {
				err = os.Rename(*source, dir)
			}
		}
		if err != nil {
			_ = store.Disable(ctx, account.ID)
			return fmt.Errorf("account %s disabled after import failure: %w", account.ID, err)
		}
		_, token, err := store.CreateToken(ctx, account.ID, "admin bootstrap", accounts.KindApp, accounts.ScopeFull)
		if err != nil {
			return err
		}
		return emit(map[string]any{"account_id": account.ID, "token": token})
	case "bind-apple":
		if len(args) != 3 {
			return errors.New("bind-apple needs ACCOUNT SUB")
		}
		return store.BindAppleSub(ctx, args[1], args[2])
	case "list":
		if len(args) != 1 {
			return errors.New("list takes no arguments")
		}
		list, err := store.ListAccounts(ctx)
		if err != nil {
			return err
		}
		return emit(list)
	case "disable", "enable":
		if len(args) != 2 {
			return errors.New("status command needs ACCOUNT")
		}
		if args[0] == "disable" {
			return store.Disable(ctx, args[1])
		}
		return store.Enable(ctx, args[1])
	case "usage":
		if len(args) > 3 {
			return errors.New("usage accepts [ACCOUNT [YYYY-MM-DD]]")
		}
		day := time.Now().UTC().Format("2006-01-02")
		if len(args) == 3 {
			day = args[2]
		}
		list, err := store.ListAccounts(ctx)
		if err != nil {
			return err
		}
		found := len(args) == 1
		for _, account := range list {
			if len(args) > 1 && account.ID != args[1] {
				continue
			}
			found = true
			usage, err := adminUsage(ctx, cfg.AccountsRoot, account.ID, day)
			if err != nil {
				return err
			}
			if err := emit(map[string]any{"account_id": account.ID, "day": day, "turns": usage.Turns, "photo_turns": usage.PhotoTurns}); err != nil {
				return err
			}
		}
		if !found {
			return accounts.ErrNotFound
		}
		return nil
	default:
		return errors.New("unknown admin command")
	}
}

// Admin usage remains visible after an account is disabled or deleted.
func adminUsage(ctx context.Context, root, id, day string) (accounts.Usage, error) {
	parsed, err := time.Parse("2006-01-02", day)
	if err != nil || parsed.Format("2006-01-02") != day {
		return accounts.Usage{}, accounts.ErrInvalid
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(root, "accounts.sqlite")), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return accounts.Usage{}, err
	}
	defer db.Close()
	var usage accounts.Usage
	err = db.QueryRowContext(ctx, "SELECT turns, photo_turns FROM usage WHERE account_id = ? AND day = ?", id, day).Scan(&usage.Turns, &usage.PhotoTurns)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return usage, err
}

func buildAccounts(cfg fuel.DaemonConfig) (*fuel.AccountHandler, *accounts.Store, error) {
	if err := cfg.ValidateAccounts(); err != nil {
		return nil, nil, err
	}
	key, err := accounts.ParseApplePrivateKey([]byte(strings.ReplaceAll(fuel.ResolveSecret(cfg.ApplePrivateKey), `\n`, "\n")))
	if err != nil {
		return nil, nil, errors.New("invalid apple_private_key")
	}
	if err := cfg.ValidateCodex(context.Background()); err != nil {
		return nil, nil, err
	}
	if cfg.ModelProvider != "codex" && fuel.ResolveSecret(cfg.ModelKey) == "" {
		return nil, nil, errors.New("model_key resolves to empty")
	}
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	idle, _ := time.ParseDuration(cfg.ServiceIdle)
	registry, err := fuel.NewRegistry(cfg.AccountsRoot, cfg.ServicesMaxOpen, idle, cfg.ModelSlots, func(ctx context.Context, id, dir string, slots chan struct{}) (fuel.AccountService, error) {
		local := cfg
		local.StateDir, local.StorePath, local.StoreMode = dir, filepath.Join(dir, "fuel.sqlite"), "local"
		local.TargetsFile, local.StaplesFile = filepath.Join(dir, "targets.json"), filepath.Join(dir, "staples.json")
		local.StravaDir, local.Token, local.VariablesKey = "", "", ""
		local.WebEnabled, local.TelegramEnabled, local.RecalibrateEnabled = false, false, false
		local.WebInsecureTestCookie = false
		local.QuestionBackend, local.ChatBackend, local.AgentOpToken = "model", "estimator", ""
		svc, err := build(local, func(o *fuel.Options) { o.DisableRemote = true; o.AccountID = id; o.ModelSlots = slots })
		if err != nil {
			return nil, err
		}
		if err := svc.Resolve(ctx); err != nil {
			svc.Close()
			return nil, err
		}
		// Start returns after hydration and owns its background cancellation.
		svc.Start(context.Background())
		return svc, nil
	})
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	keys := accounts.NewHTTPKeySource(nil)
	apple := &accounts.AppleClient{TeamID: cfg.AppleTeamID, KeyID: cfg.AppleKeyID, ClientID: cfg.AppleAudience, PrivateKey: key, Keys: keys}
	handler, err := fuel.NewAccountHandler(cfg, store, registry, keys, apple)
	if err != nil {
		registry.Close()
		store.Close()
		return nil, nil, err
	}
	return handler, store, nil
}

func runAccountDaemon(cfg fuel.DaemonConfig) error {
	handler, store, err := buildAccounts(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	defer handler.Close()
	log.Printf("fueld: accounts enabled; Telegram poller and web session routes are off (404)")
	srv := &http.Server{Addr: cfg.Listen, Handler: Handler(handler.Handler()), ReadHeaderTimeout: 15 * time.Second, WriteTimeout: 5 * time.Minute, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
	case err = <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 135*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}
