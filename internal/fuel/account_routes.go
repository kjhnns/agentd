package fuel

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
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
}

func NewAccountHandler(cfg DaemonConfig, store *accounts.Store, registry *Registry, keys accounts.KeySource, apple accounts.AppleRevoker) (*AccountHandler, error) {
	if err := cfg.ValidateAccounts(); err != nil {
		return nil, err
	}
	if !cfg.AccountsEnabled || store == nil || registry == nil || keys == nil {
		return nil, accounts.ErrInvalid
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(cfg.AccountsRoot, "accounts.sqlite"))}
	q := url.Values{"mode": {"ro"}, "_pragma": {"query_only(ON)", "busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	reads, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	reads.SetMaxOpenConns(2)
	a := &AccountHandler{cfg: cfg, store: store, registry: registry, keys: keys, apple: apple, reads: reads}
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
	register("GET /fuel/account", a.account)
	register("DELETE /fuel/account", a.deleteAccount)
	register("GET /fuel/tokens", a.tokens)
	register("POST /fuel/tokens", a.createToken)
	register("DELETE /fuel/tokens/{id}", a.deleteToken)
	register("POST /fuel/link", a.link)
	register("GET /fuel/export", a.export)
	register("/fuel/", a.dispatch)
	a.handler = a.authenticate(mux)
	return a, nil
}

func (a *AccountHandler) Handler() http.Handler { return a.handler }
func (a *AccountHandler) Close()                { a.registry.Close(); a.appleWorkers.Wait(); _ = a.reads.Close() }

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
	sub, email, err := a.verify(r.Context(), in.IdentityToken, in.Nonce)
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
	if !known {
		allowed := a.cfg.Signup == "open"
		if a.cfg.Signup == "invite" {
			allowed, err = consumeInvite(a.cfg.InviteCodesFile, in.InviteCode)
			if err != nil {
				accountError(w, err)
				return
			}
		}
		if !allowed {
			writeErr(w, errf(403, "signup_closed", false, "signup is closed"))
			return
		}
	}
	account, err := a.store.SignInApple(r.Context(), sub, email)
	if err != nil {
		accountError(w, err)
		return
	}
	_, token, err := a.store.CreateToken(r.Context(), account.ID, in.DeviceName, accounts.KindApp, accounts.ScopeFull)
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"account_id": account.ID, "token": token})
}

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
	var linked bool
	if err := a.reads.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM telegram_links WHERE account_id = ?)", p.AccountID).Scan(&linked); err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"account_id": account.ID, "created_at": account.CreatedAt, "status": account.Status, "has_goals": hasGoals, "telegram_linked": linked})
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
	// LIFECYCLE SEAM: replace admission and teardown with the shared accounts lease.
	// Delete marks credentials first; Remove drains requests before files disappear.
	if err := a.store.Delete(r.Context(), p.AccountID); err != nil {
		accountError(w, err)
		return
	}
	// DeleteWithApple reuses the durable obligation and never resurrects credentials.
	a.appleWorkers.Add(1)
	go func() {
		defer a.appleWorkers.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = a.store.DeleteWithApple(ctx, p.AccountID, in.Code, a.apple)
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 135*time.Second)
	defer cancel()
	if err := a.registry.Remove(ctx, p.AccountID); err != nil {
		accountError(w, err)
		return
	}
	dir, _ := accounts.AccountDir(a.cfg.AccountsRoot, p.AccountID)
	if err := os.RemoveAll(dir); err != nil {
		accountError(w, err)
		return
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
	t, plain, err := a.store.CreateToken(r.Context(), p.AccountID, in.Name, accounts.KindAPI, in.Scope)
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
	if err := a.store.RevokeToken(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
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
	code, err := a.store.CreateLinkCode(r.Context(), p.AccountID, in.Purpose)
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
		accountError(w, err)
		return
	}
	defer release()
	account, _, token, err := a.store.Resolve(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil || account.ID != p.AccountID || token != p.TokenID {
		accountError(w, accounts.ErrUnauthorized)
		return
	}

	s, ok := svc.(*Service)
	if !ok || s.local == nil {
		accountError(w, errors.New("no local store"))
		return
	}
	temp, err := os.MkdirTemp(a.cfg.AccountsRoot, ".fuel-export-")
	if err != nil {
		accountError(w, err)
		return
	}
	defer os.RemoveAll(temp)

	s.stateMu.RLock()
	s.photos.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			s.photos.mu.Unlock()
			s.stateMu.RUnlock()
			locked = false
		}
	}
	defer unlock()
	backup := filepath.Join(temp, "fuel.sqlite")
	if err := s.local.db.Backup(r.Context(), backup); err != nil {
		accountError(w, err)
		return
	}
	file, err := os.CreateTemp(temp, "export-*.zip")
	if err != nil {
		accountError(w, err)
		return
	}
	defer file.Close()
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
	unlock()
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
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
	if err != nil {
		accountError(w, accounts.ErrNotFound)
		return
	}
	w.Header().Set("Content-Security-Policy", webCSP)
	http.ServeContent(w, r, name, time.Time{}, strings.NewReader(string(raw)))
}
