package fuel

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/goals"
)

// AccountHandler authenticates before selecting an account Service.
type AccountHandler struct {
	web          *webState
	webLinks     *sql.DB
	owner        *accounts.Owner
	lifecycle    *accounts.Lifecycle
	stop         context.CancelFunc
	done         chan struct{}
	cfg          DaemonConfig
	store        *accounts.Store
	registry     *Registry
	keys         accounts.KeySource
	apple        accounts.AppleRevoker
	reads        *sql.DB
	public       publicLimiter
	signupMu     sync.Mutex
	handler      http.Handler
	patterns     []string
	appleWorkers sync.WaitGroup
	verify       func(context.Context, string, string) (string, string, error)
	// now is the clock for the arrival instant of a request. Nil means time.Now.
	now func() time.Time
}

// arrival is the instant a request reached the account entry, before any wait.
func (a *AccountHandler) arrival() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func NewAccountHandler(cfg DaemonConfig, store *accounts.Store, registry *Registry, keys accounts.KeySource, apple accounts.AppleRevoker, owner *accounts.Owner) (*AccountHandler, error) {
	if err := cfg.ValidateAccounts(); err != nil {
		return nil, err
	}
	if !cfg.AccountsEnabled || store == nil || registry == nil || keys == nil {
		return nil, accounts.ErrInvalid
	}
	lifecycle, err := accounts.NewLifecycle(context.Background(), store, owner, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if err := store.MinimiseImportRecords(context.Background(), cfg.AccountsRoot); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))}
	q := url.Values{"mode": {"ro"}, "_pragma": {"query_only(ON)", "busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	reads, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	reads.SetMaxOpenConns(2)
	a := &AccountHandler{cfg: cfg, store: store, registry: registry, keys: keys, apple: apple, reads: reads, owner: owner, lifecycle: lifecycle, done: make(chan struct{})}
	if err := a.openAccountWeb(); err != nil {
		reads.Close()
		return nil, err
	}
	a.public.trusted = cfg.TrustedProxies
	registry.state = lifecycle.State
	registry.lifecycle = lifecycle
	if err := a.RunPending(context.Background()); err != nil {
		if a.webLinks != nil {
			a.webLinks.Close()
		}
		reads.Close()
		return nil, err
	}
	a.verify = func(ctx context.Context, token, nonce string) (string, string, error) {
		return accounts.VerifyAppleIdentityToken(ctx, token, cfg.AppleAudience, keys, time.Now(), nonce)
	}
	mux := http.NewServeMux()
	register := func(pattern string, h http.HandlerFunc) {
		a.patterns = append(a.patterns, pattern)
		mux.HandleFunc(pattern, h)
	}
	register("GET /fuel/web", a.static)
	register("GET /fuel/web/", a.static)
	register("POST /fuel/account/apple", a.signIn)
	register("POST /fuel/session/link/start", a.webLinkStart)
	register("POST /fuel/link/confirm", a.webLinkConfirm)
	register("POST /fuel/session/link", a.webLinkRedeem)
	register("GET /fuel/session", a.accountSession)
	register("DELETE /fuel/session", a.accountSession)
	register("GET /fuel/account", a.account)
	register("DELETE /fuel/account", a.deleteAccount)
	register("GET /fuel/tokens", a.tokens)
	register("POST /fuel/tokens", a.createToken)
	register("DELETE /fuel/tokens/{id}", a.deleteToken)
	register("POST /fuel/link", a.link)
	register("GET /fuel/export", a.export)
	register("/fuel/", a.dispatch)
	a.handler = a.siteHandler(a.authenticate(mux))
	ctx, cancel := context.WithCancel(context.Background())
	a.stop = cancel
	go func() {
		defer close(a.done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := a.RunPending(ctx); err != nil && ctx.Err() == nil {
					log.Printf("fueld: account lifecycle: %v", err)
				}
			}
		}
	}()
	return a, nil
}

func (a *AccountHandler) Handler() http.Handler { return a.handler }
func (a *AccountHandler) Close() {
	a.stop()
	<-a.done
	a.registry.Close()
	a.appleWorkers.Wait()
	if a.webLinks != nil {
		_ = a.webLinks.Close()
	}
	_ = a.reads.Close()
	_ = a.owner.Close()
}

// RunPending finishes durable admin requests and interrupted file cleanup.
func (a *AccountHandler) RunPending(ctx context.Context) error {
	runErr := a.lifecycle.RunPending(ctx)
	pending, err := a.lifecycle.PendingCleanups(ctx)
	if err != nil {
		return errors.Join(runErr, err)
	}
	for _, cleanup := range pending {
		err = errors.Join(err, a.finishCleanup(ctx, cleanup))
	}
	return errors.Join(runErr, err)
}

func (a *AccountHandler) finishCleanup(ctx context.Context, cleanup *accounts.Cleanup) error {
	if err := a.store.MinimiseImportRecords(ctx, a.cfg.AccountsRoot); err != nil {
		return err
	}
	if err := cleanup.Drain(ctx); err != nil {
		return err
	}
	if err := cleanup.Close(ctx, func(ctx context.Context) error { return a.registry.Remove(ctx, cleanup.AccountID) }); err != nil {
		return err
	}
	dir, err := accounts.AccountDir(a.cfg.AccountsRoot, cleanup.AccountID)
	if err != nil {
		return err
	}
	if err := cleanup.Remove(ctx, func(ctx context.Context) error {
		if a.webLinks != nil {
			tx, err := a.webLinks.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, "DELETE FROM browser_links WHERE account_id=?", cleanup.AccountID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM browser_sessions WHERE account_id=?", cleanup.AccountID); err != nil {
				return err
			}
			if err = tx.Commit(); err != nil {
				return err
			}
		}
		return os.RemoveAll(dir)
	}); err != nil {
		return err
	}
	return cleanup.Done(ctx)
}

func accountJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		accountError(w, accounts.ErrInvalid)
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		accountError(w, accounts.ErrInvalid)
		return false
	}
	return true
}

func (a *AccountHandler) signIn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IdentityToken string `json:"identity_token"`
		Nonce         string `json:"nonce"`
		InviteCode    string `json:"invite_code"`
		DeviceName    string `json:"device_name"`
	}
	if !accountJSON(w, r, &in) {
		return
	}
	if in.IdentityToken == "" || in.Nonce == "" || utf8.RuneCountInString(in.DeviceName) > 40 {
		accountError(w, accounts.ErrInvalid)
		return
	}
	sub, _, err := a.verify(r.Context(), in.IdentityToken, in.Nonce)
	if err != nil {
		accountError(w, accounts.ErrUnauthorized)
		return
	}
	a.signupMu.Lock()
	defer a.signupMu.Unlock()
	list, err := a.store.ListAccounts(r.Context())
	if err != nil {
		accountError(w, err)
		return
	}
	known := false
	for _, account := range list {
		if account.AppleSub == sub {
			known = true
			break
		}
	}
	if !known && a.cfg.Signup == "closed" {
		writeErr(w, errf(403, "signup_closed", false, "signup is closed"))
		return
	}
	var account accounts.Account
	if a.cfg.Signup == "invite" {
		account, err = a.store.SignInAppleWithInvite(r.Context(), sub, "", in.InviteCode)
	} else {
		account, err = a.store.SignInApple(r.Context(), sub, "")
	}
	if errors.Is(err, accounts.ErrInvite) {
		writeErr(w, errf(403, "signup_closed", false, "signup is closed"))
		return
	}
	if err != nil {
		accountError(w, err)
		return
	}
	var token string
	err = AccountOwnerCommit(r.Context(), a.lifecycle, account.ID, func(ctx context.Context) error {
		var err error
		_, token, err = a.store.CreateToken(ctx, account.ID, in.DeviceName, accounts.KindApp, accounts.ScopeFull)
		return err
	})
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"account_id": account.ID, "token": token})
}

// consumeInvite remains for source compatibility. Signup uses database invites.
// Invite files contain one unused code per line. Consume before creating an identity.
// A crash may burn a code, but cannot allow a consumed code to be reused.
func consumeInvite(path, code string) (bool, error) {
	if code == "" || strings.TrimSpace(code) != code {
		return false, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	lines := strings.Split(string(raw), "\n")
	found := false
	var kept []string
	for _, line := range lines {
		if strings.TrimSpace(line) == code {
			found = true
			continue
		}
		kept = append(kept, line)
	}
	if !found {
		return false, nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".fuel-invites-")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	_, err = io.WriteString(f, strings.Join(kept, "\n"))
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err == nil {
		dir, e := os.Open(filepath.Dir(path))
		if e != nil {
			err = e
		} else {
			err = errors.Join(dir.Sync(), dir.Close())
		}
	}
	return err == nil, err
}

func (a *AccountHandler) account(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	account, err := a.store.GetAccount(r.Context(), p.AccountID)
	if err != nil {
		accountError(w, err)
		return
	}
	dir, _ := accounts.AccountDir(a.cfg.AccountsRoot, p.AccountID)
	hasGoals := false
	f, err := os.Open(filepath.Join(dir, "goals.json"))
	if err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, (64<<10)+1))
		_ = f.Close()
		if readErr == nil {
			doc, decodeErr := goals.Decode(raw)
			if decodeErr == nil {
				issues, _ := goals.Validate(doc)
				hasGoals = len(issues) == 0
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		accountError(w, err)
		return
	}
	svc, release, err := a.registry.Acquire(r.Context(), p.AccountID)
	if err != nil {
		accountError(w, err)
		return
	}
	defer release()
	consumer := false
	if service, ok := svc.(*Service); ok && service.o.Consumer && service.local != nil {
		_, doc, err := consumerGoals(r.Context(), service.local.db)
		if err != nil {
			accountError(w, err)
			return
		}
		hasGoals = doc != nil
		consumer = true
	}
	var linked bool
	if err := a.reads.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM telegram_links WHERE account_id = ?)", p.AccountID).Scan(&linked); err != nil {
		accountError(w, err)
		return
	}
	// The features tell a client which screens this server supports.
	// A client hides what is absent. Account services have no records routes.
	features := []string{"accounts", "tokens", "export"}
	if a.web != nil {
		features = append(features, "web_link")
	}
	if a.cfg.TelegramEnabled {
		features = append(features, "telegram")
	}
	if consumer {
		features = append(features, "goals", "buttons", "workouts", "weights")
	}
	out := map[string]any{"account_id": account.ID, "created_at": account.CreatedAt, "status": account.Status, "has_goals": hasGoals, "telegram_linked": linked, "features": features}
	if a.cfg.TelegramEnabled && a.cfg.TelegramBotUsername != "" {
		out["telegram_bot"] = a.cfg.TelegramBotUsername
	}
	writeJSON(w, 200, out)
}

func (a *AccountHandler) deleteAccount(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	tokens, err := a.store.ListTokens(r.Context(), p.AccountID)
	if err != nil {
		accountError(w, err)
		return
	}
	app := false
	for _, t := range tokens {
		if t.ID == p.TokenID && t.Kind == accounts.KindApp {
			app = true
		}
	}
	if !app {
		writeErr(w, errf(403, "forbidden", false, "an app token is required"))
		return
	}
	var in struct {
		Code string `json:"authorization_code"`
	}
	if !accountJSON(w, r, &in) {
		return
	}
	if in.Code == "" {
		accountError(w, accounts.ErrInvalid)
		return
	}
	lease, ok := r.Context().Value(accountLeaseKey{}).(*requestLease)
	if !ok {
		accountError(w, accounts.ErrUnauthorized)
		return
	}
	account, err := a.store.GetAccount(r.Context(), p.AccountID)
	if err != nil {
		accountError(w, err)
		return
	}
	apple := accounts.WithRevocationSubject(a.apple, account.AppleSub)
	cleanup, err := lease.lease.Delete()
	if err != nil {
		accountError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 135*time.Second)
	defer cancel()
	if err := a.finishCleanup(ctx, cleanup); err != nil {
		accountError(w, err)
		return
	}
	if cleanup.AppleRevocationID != 0 {
		a.appleWorkers.Add(1)
		go func() {
			defer a.appleWorkers.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = a.store.RetryAppleRevocation(ctx, cleanup.AppleRevocationID, in.Code, apple)
		}()
	}

	w.WriteHeader(http.StatusNoContent)
}

func tokenJSON(t accounts.Token) map[string]any {
	return map[string]any{"id": t.ID, "name": t.Name, "kind": t.Kind, "scope": t.Scope, "created_at": t.CreatedAt, "last_used_at": t.LastUsedAt, "revoked_at": t.RevokedAt}
}
func (a *AccountHandler) tokens(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	tokens, err := a.store.ListTokens(r.Context(), p.AccountID)
	if err != nil {
		accountError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, tokenJSON(t))
	}
	writeJSON(w, 200, map[string]any{"tokens": out})
}
func (a *AccountHandler) createToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
	}
	if !accountJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" || (in.Scope != accounts.ScopeFull && in.Scope != accounts.ScopeRead) {
		accountError(w, accounts.ErrInvalid)
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	var t accounts.Token
	var plain string
	err := AccountCommit(r.Context(), func(ctx context.Context) (err error) {
		t, plain, err = a.store.CreateToken(ctx, p.AccountID, in.Name, accounts.KindAPI, in.Scope)
		return err
	})
	if err != nil {
		accountError(w, err)
		return
	}
	out := tokenJSON(t)
	out["token"] = plain
	writeJSON(w, 201, out)
}
func (a *AccountHandler) deleteToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	if r.PathValue("id") == p.TokenID {
		accountError(w, accounts.ErrInvalid)
		return
	}
	if err := AccountCommit(r.Context(), func(ctx context.Context) error { return a.store.RevokeToken(ctx, p.AccountID, r.PathValue("id")) }); err != nil {
		accountError(w, err)
		return
	}
	w.WriteHeader(204)
}
func (a *AccountHandler) link(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Purpose string `json:"purpose"`
	}
	if !accountJSON(w, r, &in) {
		return
	}
	// Web linking needs the two-sided browser protocol before it can be enabled.
	if in.Purpose == accounts.PurposeWeb {
		writeErr(w, errf(404, "not_found", false, "no such route"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	var code string
	err := AccountCommit(r.Context(), func(ctx context.Context) (err error) {
		code, err = a.store.CreateLinkCode(ctx, p.AccountID, in.Purpose)
		return err
	})
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"code": code, "expires_in": 600})
}

func (a *AccountHandler) export(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	svc, release, err := a.registry.Acquire(r.Context(), p.AccountID)
	if err != nil {
		if r.Context().Err() != nil {
			err = accounts.ErrUnauthorized
		}
		accountError(w, err)
		return
	}
	defer release()
	account, _, token, err := a.store.Resolve(r.Context(), a.requestToken(r))
	if err != nil || account.ID != p.AccountID || token != p.TokenID {
		accountError(w, accounts.ErrUnauthorized)
		return
	}

	s, ok := svc.(*Service)
	if !ok || s.local == nil {
		accountError(w, errors.New("no local store"))
		return
	}
	var temp string
	var file *os.File
	// Cleanup owns only these scratch files and survives cancellation or revocation.
	defer func() {
		if file != nil {
			_ = file.Close()
		}
		if temp != "" {
			_ = os.RemoveAll(temp)
		}
	}()
	err = AccountCommit(r.Context(), func(ctx context.Context) error {
		var err error
		temp, err = os.MkdirTemp(a.cfg.AccountsRoot, ".fuel-export-")
		if err != nil {
			return err
		}
		s.stateMu.RLock()
		defer s.stateMu.RUnlock()
		s.photos.mu.Lock()
		defer s.photos.mu.Unlock()
		backup := filepath.Join(temp, "fuel.sqlite")
		if err := s.local.db.Backup(ctx, backup); err != nil {
			return err
		}
		file, err = os.CreateTemp(temp, "export-*.zip")
		if err != nil {
			return err
		}
		zw := zip.NewWriter(file)
		err = zipAccountFile(zw, backup, "fuel.sqlite")
		if err == nil {
			err = filepath.WalkDir(s.photos.dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(s.photos.dir, path)
				if err != nil {
					return err
				}
				return zipAccountFile(zw, path, "photos/"+filepath.ToSlash(rel))
			})
		}
		err = errors.Join(err, zw.Close())
		if err == nil {
			_, err = file.Seek(0, io.SeekStart)
		}
		return err
	})
	if err != nil {
		accountError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="fuel-export.zip"`)
	_, _ = io.Copy(w, file)
}
func zipAccountFile(zw *zip.Writer, path, name string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("export refuses nonregular files")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return err
}

func (a *AccountHandler) static(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/fuel/web" {
		http.Redirect(w, r, "/fuel/web/", http.StatusPermanentRedirect)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/fuel/web/")
	if name == "" {
		name = "index.html"
	}
	if !fs.ValidPath(name) {
		accountError(w, accounts.ErrNotFound)
		return
	}
	raw, err := webFiles.ReadFile("web/" + name)
	if err == nil && name == "app.js" && a.web != nil {
		raw = accountWebScript(raw)
	}
	if err != nil {
		accountError(w, accounts.ErrNotFound)
		return
	}
	w.Header().Set("Content-Security-Policy", webCSP)
	http.ServeContent(w, r, name, time.Time{}, strings.NewReader(string(raw)))
}

// EnsureAccountID creates the stable legacy identity once.
func EnsureAccountID(dir string) (string, error) {
	path := filepath.Join(dir, "account-id")
	read := func() (string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		id := strings.TrimSpace(string(raw))
		if _, err := accounts.AccountDir(dir, id); err != nil {
			return "", err
		}
		return id, nil
	}
	if id, err := read(); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	var entropy [10]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	id := "ac_" + hex.EncodeToString(entropy[:])
	temp, err := os.CreateTemp(dir, ".account-id-")
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(id + "\n")
	err = errors.Join(err, temp.Sync(), temp.Close())
	if err != nil {
		return "", err
	}
	if err = os.Link(temp.Name(), path); errors.Is(err, os.ErrExist) {
		return read()
	}
	if err != nil {
		return "", err
	}
	d, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	err = errors.Join(d.Sync(), d.Close())
	return id, err
}

// TelegramOptions connects the daemon poller to this owner and registry.
func (a *AccountHandler) TelegramOptions() TelegramAccountsOptions {
	return TelegramAccountsOptions{AccountsEnabled: true, Accounts: a.store, Lifecycle: a.lifecycle, Registry: a.registry}
}
