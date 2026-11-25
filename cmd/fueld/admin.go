package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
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
	if args[0] == "create-account" {
		flags := flag.NewFlagSet("create-account", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		source := flags.String("import-state", "", "move a stopped legacy state directory")
		dry := flags.Bool("dry-run", false, "print planned moves without changing files")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected create-account arguments")
		}
		if *dry {
			return importDryRun(cfg, *source, out)
		}
		if *source != "" {
			return importAccount(ctx, cfg, *source, out)
		}
	}
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	var owner *accounts.Owner
	var lifecycle *accounts.Lifecycle
	if args[0] != "list" && args[0] != "usage" {
		owner, err = accounts.AcquireOwner(cfg.AccountsRoot)
		if err == nil {
			defer owner.Close()
			lifecycle, err = accounts.NewLifecycle(ctx, store, owner, 5*time.Second)
		}
		if err != nil && !errors.Is(err, accounts.ErrOwnerHeld) {
			return err
		}
		if owner == nil && args[0] != "disable" && args[0] != "enable" && args[0] != "bind-apple" {
			return errors.New("command requires offline account owner")
		}
	}
	transition := func(kind, id, argument string) error {
		if owner == nil {
			request, err := store.Submit(ctx, kind, id, argument)
			if err != nil {
				return err
			}
			result, err := store.Wait(ctx, request, 5*time.Second)
			if err != nil {
				return err
			}
			if result.Error != "" {
				return errors.New(result.Error)
			}
			return nil
		}
		switch kind {
		case accounts.AdminDisable:
			return lifecycle.Disable(ctx, id)
		case accounts.AdminEnable:
			return lifecycle.Enable(ctx, id)
		case accounts.AdminBindApple:
			return lifecycle.BindAppleSub(ctx, id, argument)
		}
		return accounts.ErrInvalid
	}
	emit := func(value any) error { return json.NewEncoder(out).Encode(value) }
	switch args[0] {
	case "invite":
		if len(args) != 3 || args[1] != "create" {
			return errors.New("invite create needs N")
		}
		count, err := strconv.Atoi(args[2])
		if err != nil {
			return accounts.ErrInvalid
		}
		codes, err := store.CreateInvites(ctx, count)
		if err != nil {
			return err
		}
		return emit(codes)
	case "create-account":
		flags := flag.NewFlagSet("create-account", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		source := flags.String("import-state", "", "move a stopped legacy state directory")
		flags.Bool("dry-run", false, "print planned moves")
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
		err = fuel.AccountOwnerCommit(ctx, lifecycle, account.ID, func(context.Context) error {
			if err = os.MkdirAll(filepath.Dir(dir), 0700); err == nil {
				if *source == "" {
					err = os.Mkdir(dir, 0700)
				} else {
					err = os.Rename(*source, dir)
				}
			}
			return err
		})
		if err != nil {
			_ = lifecycle.Disable(ctx, account.ID)
			return fmt.Errorf("account %s disabled after import failure: %w", account.ID, err)
		}
		var token string
		err = fuel.AccountOwnerCommit(ctx, lifecycle, account.ID, func(ctx context.Context) error {
			var err error
			_, token, err = store.CreateToken(ctx, account.ID, "admin bootstrap", accounts.KindApp, accounts.ScopeFull)
			return err
		})
		if err != nil {
			return err
		}
		return emit(map[string]any{"account_id": account.ID, "token": token})
	case "bind-apple":
		if len(args) != 3 {
			return errors.New("bind-apple needs ACCOUNT SUB")
		}
		return transition(accounts.AdminBindApple, args[1], args[2])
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
			return transition(accounts.AdminDisable, args[1], "")
		}
		return transition(accounts.AdminEnable, args[1], "")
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
	owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
	if err != nil {
		return nil, nil, err
	}
	owned := true
	defer func() {
		if owned {
			_ = owner.Close()
		}
	}()
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	lifecycle, err := accounts.NewLifecycle(context.Background(), store, owner, 5*time.Second)
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	var handler *fuel.AccountHandler
	idle, _ := time.ParseDuration(cfg.ServiceIdle)
	registry, err := fuel.NewRegistry(cfg.AccountsRoot, cfg.ServicesMaxOpen, idle, cfg.ModelSlots, func(ctx context.Context, id, dir string, slots chan struct{}) (fuel.AccountService, error) {
		state, err := lifecycle.State(ctx, id)
		if err != nil {
			return nil, err
		}
		if state.Status != accounts.StatusActive || state.CleanupPending {
			return nil, accounts.ErrUnauthorized
		}
		local := cfg
		local.StateDir, local.StorePath, local.StoreMode = dir, filepath.Join(dir, "fuel.sqlite"), "local"
		local.TargetsFile, local.StaplesFile = filepath.Join(dir, "targets.json"), filepath.Join(dir, "staples.json")
		local.StravaDir, local.Token, local.VariablesKey = "", "", ""
		local.WebEnabled, local.TelegramEnabled, local.RecalibrateEnabled = false, false, false
		local.WebInsecureTestCookie = false
		local.QuestionBackend, local.ChatBackend, local.AgentOpToken = "model", "estimator", ""
		svc, err := build(local, func(o *fuel.Options) {
			o.StartupContext = ctx
			o.DisableRemote = true
			o.AccountID = id
			o.ModelSlots = slots
			o.Consumer = true
			o.Commit = fuel.AccountCommit
			o.AdmitLog = handler.AdmitTurn
			o.PendingTelegram = handler
		})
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
	handler, err = fuel.NewAccountHandler(cfg, store, registry, keys, apple, owner)
	if err != nil {
		registry.Close()
		store.Close()
		return nil, nil, err
	}
	owned = false
	if err := fuel.ValidateAccountWriters(); err != nil {
		handler.Close()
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
	botCtx, botCancel := context.WithCancel(context.Background())
	botDone := make(chan struct{})
	if cfg.TelegramEnabled {
		bot, err := newAccountsBot(cfg, handler)
		if err != nil {
			botCancel()
			return err
		}
		go func() {
			defer close(botDone)
			defer bot.Close()
			if err := bot.Run(botCtx); err != nil && botCtx.Err() == nil {
				log.Printf("fueld: telegram: %v", err)
			}
		}()
	} else {
		close(botDone)
	}
	defer func() { botCancel(); <-botDone }()
	log.Printf("fueld: accounts enabled")
	srv := &http.Server{Addr: cfg.Listen, Handler: AccountModeHandler(handler.Handler()), ReadHeaderTimeout: 15 * time.Second, WriteTimeout: 5 * time.Minute, IdleTimeout: 120 * time.Second}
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

// importRecord is durable before an account or its directory changes.
type importRecord struct {
	Source    string `json:"source"`
	AccountID string `json:"account_id"`
}

func importSource(cfg fuel.DaemonConfig, source string) (string, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	root, err := importPhysicalPath(cfg.AccountsRoot)
	if err != nil {
		return "", err
	}
	physicalSource, err := importPhysicalPath(source)
	if err != nil {
		return "", err
	}
	for _, pair := range [][2]string{{physicalSource, root}, {root, physicalSource}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			return "", errors.New("import-state must be outside accounts_root")
		}
	}
	return source, nil
}

// Resolve existing ancestors without creating the destination.
func importPhysicalPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolved, err = importPhysicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func importDryRun(cfg fuel.DaemonConfig, source string, out io.Writer) error {
	if source == "" {
		_, err := fmt.Fprintln(out, "would create an empty account")
		return err
	}
	source, err := importSource(cfg, source)
	if err != nil {
		return err
	}
	if err := importPreflight(source, cfg.AccountsRoot); err != nil {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("import-state must be a directory")
	}
	// Open the existing inode without creating anything during a dry run.
	lock, err := os.OpenFile(filepath.Join(source, "owner.lock"), os.O_RDWR, 0)
	if err == nil {
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return accounts.ErrOwnerHeld
		}
		defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("import-state refuses symlinks")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "owner.lock" || rel == importFenceName {
			return nil
		}
		_, err = fmt.Fprintf(out, "%s -> accounts/<account-id>/%s (%d bytes)\n", path, rel, info.Size())
		return err
	})
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

const importFenceName = ".fuel-migration.json"

type importFence struct {
	importRecord
	Root    string   `json:"accounts_root"`
	Entries []string `json:"entries"`
}

// Compare the source with the nearest existing destination ancestor before writing.
func importPreflight(source, root string) error {
	var sourceStat syscall.Stat_t
	if err := syscall.Stat(source, &sourceStat); err != nil {
		return err
	}
	if sourceStat.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return errors.New("import-state must be a directory")
	}
	var accountsStat syscall.Stat_t
	if err := syscall.Stat(filepath.Join(root, "accounts"), &accountsStat); err == nil {
		if sourceStat.Dev != accountsStat.Dev {
			return errors.New("import-state and accounts_root must share a filesystem")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	path := root
	for {
		var destStat syscall.Stat_t
		err := syscall.Stat(path, &destStat)
		if err == nil {
			if sourceStat.Dev != destStat.Dev {
				return errors.New("import-state and accounts_root must share a filesystem")
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return err
		}
		path = parent
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("import-state refuses symlinks")
		}
		var stat syscall.Stat_t
		if err := syscall.Stat(path, &stat); err != nil {
			return err
		}
		if stat.Dev != sourceStat.Dev {
			return errors.New("import-state contains another filesystem")
		}
		return nil
	})
}

// Sync each new directory and its parent before moving data into it.
func createImportDirectory(path string) error {
	var missing []string
	for current := path; ; current = filepath.Dir(current) {
		if info, err := os.Stat(current); err == nil {
			if !info.IsDir() {
				return errors.New("migration destination must be a directory")
			}
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, current)
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	for _, current := range missing {
		if err := syncDirectory(current); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(current)); err != nil {
			return err
		}
	}
	return nil
}

func saveImportJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".import-record-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	err = errors.Join(err, file.Sync(), file.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func importAccount(ctx context.Context, cfg fuel.DaemonConfig, source string, out io.Writer) error {
	return importAccountSteps(ctx, cfg, source, out, func(string) error { return nil })
}

func importAccountSteps(ctx context.Context, cfg fuel.DaemonConfig, source string, out io.Writer, checkpoint func(string) error) error {
	source, err := importSource(cfg, source)
	if err != nil {
		return err
	}
	if err := importPreflight(source, cfg.AccountsRoot); err != nil {
		return err
	}
	if err := createImportDirectory(cfg.AccountsRoot); err != nil {
		return err
	}
	owner, err := accounts.AcquireOwner(cfg.AccountsRoot)
	if err != nil {
		return err
	}
	defer owner.Close()
	stateOwner, err := accounts.AcquireOwner(source)
	if err != nil {
		return err
	}
	defer stateOwner.Close()
	fencePath := filepath.Join(source, importFenceName)
	var fence importFence
	raw, err := os.ReadFile(fencePath)
	if err == nil {
		if err := json.Unmarshal(raw, &fence); err != nil {
			return err
		}
		if fence.Source != source || fence.Root != cfg.AccountsRoot {
			return errors.New("migration source or root mismatch")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		id, err := fuel.EnsureAccountID(source)
		if err != nil {
			return err
		}
		dir, _ := accounts.AccountDir(cfg.AccountsRoot, id)
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return errors.New("migration destination already exists")
		}
		fence = importFence{importRecord: importRecord{source, id}, Root: cfg.AccountsRoot}
		entries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != "owner.lock" && entry.Name() != importFenceName {
				fence.Entries = append(fence.Entries, entry.Name())
			}
		}
		if err := saveImportJSON(fencePath, fence); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(source)); err != nil {
			return err
		}
	} else {
		return err
	}
	if err := checkpoint("fence"); err != nil {
		return err
	}
	dir, err := accounts.AccountDir(cfg.AccountsRoot, fence.AccountID)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(source))
	recordPath := filepath.Join(cfg.AccountsRoot, fmt.Sprintf("import-%x.json", sum[:16]))
	if raw, err := os.ReadFile(recordPath); err == nil {
		var record importRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record != fence.importRecord {
			return errors.New("migration account id mismatch")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := saveImportJSON(recordPath, fence.importRecord); err != nil {
		return err
	}
	if err := checkpoint("record"); err != nil {
		return err
	}
	if err := createImportDirectory(dir); err != nil {
		return err
	}
	if err := syncDirectory(cfg.AccountsRoot); err != nil {
		return err
	}
	if err := checkpoint("directory"); err != nil {
		return err
	}
	for _, name := range fence.Entries {
		if name == "." || filepath.Base(name) != name || name == "owner.lock" || name == importFenceName {
			return errors.New("invalid migration entry")
		}
		from, to := filepath.Join(source, name), filepath.Join(dir, name)
		_, sourceErr := os.Lstat(from)
		_, destErr := os.Lstat(to)
		switch {
		case sourceErr == nil && errors.Is(destErr, os.ErrNotExist):
			if err := os.Rename(from, to); err != nil {
				return err
			}
		case errors.Is(sourceErr, os.ErrNotExist) && destErr == nil:
		default:
			return fmt.Errorf("migration entry %s missing or present at both paths", name)
		}
		if err := checkpoint("move:" + name); err != nil {
			return err
		}
	}
	// Repeat every sync on resume, even when all entries have already moved.
	for _, path := range []string{source, dir, filepath.Dir(source), filepath.Dir(dir)} {
		if err := syncDirectory(path); err != nil {
			return err
		}
		if err := checkpoint("sync:" + path); err != nil {
			return err
		}
	}
	raw, err = os.ReadFile(filepath.Join(dir, "account-id"))
	if err != nil || strings.TrimSpace(string(raw)) != fence.AccountID {
		return errors.New("migration destination identity mismatch")
	}
	if err := checkpoint("synced"); err != nil {
		return err
	}
	// Publish only after the files and both directory entries are durable.
	store, err := accounts.Open(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	lifecycle, err := accounts.NewLifecycle(ctx, store, owner, 5*time.Second)
	if err != nil {
		return err
	}
	databaseURL := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))}
	databaseURL.RawQuery = url.Values{"_pragma": {"foreign_keys(ON)", "busy_timeout(5000)", "synchronous(FULL)"}}.Encode()
	db, err := sql.Open("sqlite", databaseURL.String())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fuel_admin_imports(source TEXT PRIMARY KEY, account_id TEXT NOT NULL UNIQUE)`); err != nil {
		return err
	}
	var recordedID string
	err = tx.QueryRowContext(ctx, "SELECT account_id FROM fuel_admin_imports WHERE source = ?", source).Scan(&recordedID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO accounts(id, created_at, status, email) VALUES (?, ?, ?, '')", fence.AccountID, time.Now().UTC().Format(time.RFC3339Nano), accounts.StatusActive); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO fuel_admin_imports(source, account_id) VALUES (?, ?)", source, fence.AccountID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if recordedID != fence.AccountID {
		return errors.New("migration identity mismatch")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := checkpoint("account"); err != nil {
		return err
	}
	return fuel.AccountOwnerCommit(ctx, lifecycle, fence.AccountID, func(ctx context.Context) error {
		account, err := store.GetAccount(ctx, fence.AccountID)
		if err != nil {
			return err
		}
		if account.Status != accounts.StatusActive || account.AppleSub != "" {
			return errors.New("migration account is no longer unbound and active")
		}
		_, token, err := store.CreateToken(ctx, fence.AccountID, "admin import", accounts.KindApp, accounts.ScopeFull)
		if err != nil {
			return err
		}
		if err := checkpoint("token"); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]string{"account_id": fence.AccountID, "token": token})
	})
}
