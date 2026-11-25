package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

type Principal struct{ AccountID, TokenID, Scope string }
type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	if telegram, valid := TelegramPrincipalFromContext(ctx); valid && p.AccountID == telegram.AccountID && p.TokenID == "" && p.Scope == telegram.Scope {
		return p, true
	}
	return p, ok && p.AccountID != "" && p.TokenID != "" && (p.Scope == accounts.ScopeRead || p.Scope == accounts.ScopeFull)
}

func principalAllows(p Principal, r *http.Request) bool {
	if p.Scope == accounts.ScopeFull {
		return true
	}
	if p.Scope != accounts.ScopeRead {
		return false
	}
	if r.URL.Path == "/fuel/tokens" || strings.HasPrefix(r.URL.Path, "/fuel/tokens/") || r.URL.Path == "/fuel/export" {
		return false
	}
	return r.Method == http.MethodGet || (r.Method == http.MethodPost && r.URL.Path == "/fuel/preview")
}

// publicLimiter trusts forwarded addresses only from configured proxies.
type publicLimiter struct {
	mu      sync.Mutex
	peers   map[string]publicWindow
	trusted []string
}
type publicWindow struct {
	start time.Time
	count int
}

func (l *publicLimiter) allow(r *http.Request) bool {
	host := proxyClientIP(r, l.trusted)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.peers == nil {
		l.peers = map[string]publicWindow{}
	}
	for key, w := range l.peers {
		if now.Sub(w.start) >= time.Minute {
			delete(l.peers, key)
		}
	}
	w := l.peers[host]
	if w.start.IsZero() {
		if len(l.peers) >= 4096 {
			return false
		}
		w.start = now
	}
	w.count++
	l.peers[host] = w
	return w.count <= 30
}

func accountError(w http.ResponseWriter, err error) {
	var api *apiError
	switch {
	case errors.As(err, &api):
		writeErr(w, api)
	case errors.Is(err, accounts.ErrUnauthorized), errors.Is(err, accounts.ErrInactive):
		writeErr(w, errf(401, "unauthorized", false, "missing or wrong token"))
	case errors.Is(err, accounts.ErrNotFound):
		writeErr(w, errf(404, "not_found", false, "no such object"))
	case errors.Is(err, accounts.ErrQuota):
		e := errf(429, "rate_limited", true, "daily account quota exhausted")
		e.retryAfter = 60
		writeErr(w, e)
	case errors.Is(err, accounts.ErrInvalid), errors.Is(err, accounts.ErrCode):
		writeErr(w, errf(400, "bad_input", false, "invalid input"))
	default:
		writeErr(w, errf(503, "busy", true, "account service unavailable"))
	}
}

func (a *AccountHandler) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		webRoute := r.URL.Path == "/fuel/session" || strings.HasPrefix(r.URL.Path, "/fuel/session/") || r.URL.Path == "/fuel/link/confirm"
		if webRoute && (a.web == nil || (r.Method == "POST" && r.URL.Path == "/fuel/session")) {
			writeErr(w, errf(404, "not_found", false, "no such route"))
			return
		}
		if a.web != nil {
			a.web.headers(w)
		}
		if r.URL.Path == "/fuel/web" || strings.HasPrefix(r.URL.Path, "/fuel/web/") {
			if !a.cfg.WebEnabled {
				writeErr(w, errf(404, "not_found", false, "no such route"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == "POST" && (r.URL.Path == "/fuel/account/apple" || r.URL.Path == "/fuel/session/link/start" || r.URL.Path == "/fuel/session/link") {
			if !a.public.allow(r) {
				accountError(w, accounts.ErrQuota)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		plain := a.requestToken(r)
		account, scope, tokenID, err := a.store.Resolve(r.Context(), plain)
		if err != nil {
			accountError(w, accounts.ErrUnauthorized)
			return
		}
		if r.Header.Get("Authorization") == "" {
			if !a.webToken(r.Context(), account.ID, tokenID) {
				accountError(w, accounts.ErrUnauthorized)
				return
			}
			if !a.web.csrfOK(r, plain) {
				writeErr(w, errf(403, "csrf", false, "cross-origin or unsigned request refused"))
				return
			}
		}
		p := Principal{account.ID, tokenID, scope}
		if !principalAllows(p, r) {
			writeErr(w, errf(403, "forbidden", false, "insufficient scope"))
			return
		}
		lease, err := a.lifecycle.Begin(r.Context(), account.ID, tokenID)
		if err != nil {
			accountError(w, accounts.ErrUnauthorized)
			return
		}
		defer lease.Done()
		ctx := WithPrincipal(lease.Context(), p)
		ctx = context.WithValue(ctx, accountLeaseKey{}, &requestLease{lease: lease, lifecycle: a.lifecycle, principal: p})
		if r.Header.Get("Authorization") == "" && a.web != nil {
			if err := a.renewAccountSession(ctx, p, plain, w); err != nil {
				accountError(w, err)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *AccountHandler) dispatch(w http.ResponseWriter, r *http.Request) {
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
	// Recheck after a wait for capacity or a concurrent deletion.
	account, _, token, err := a.store.Resolve(r.Context(), a.requestToken(r))
	if err != nil || account.ID != p.AccountID || token != p.TokenID {
		accountError(w, accounts.ErrUnauthorized)
		return
	}
	svc.Handler().ServeHTTP(w, r)
}

// reserveTurn adapts a validated request body to the admission hook.
// Production dispatch calls AdmitTurn after the Service replay check.
func (a *AccountHandler) reserveTurn(w http.ResponseWriter, r *http.Request, p Principal) error {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Second))
	defer http.NewResponseController(w).SetReadDeadline(time.Time{})
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeErr(w, errf(413, "too_large", false, "request body too large"))
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	photo := false
	typ, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if typ == "multipart/form-data" {
		mr := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				accountError(w, accounts.ErrInvalid)
				return err
			}
			if part.FormName() == "image" {
				photo = true
			}
			if err := part.Close(); err != nil {
				accountError(w, accounts.ErrInvalid)
				return err
			}
		}
	} else {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			accountError(w, accounts.ErrInvalid)
			return err
		}
	}
	err = a.AdmitTurn(r.Context(), photo)
	if err != nil {
		accountError(w, err)
	}
	return err
}

// A request lease pins file users until the whole request finishes.
type accountLeaseKey struct{}
type requestLease struct {
	lease     *accounts.Lease
	lifecycle *accounts.Lifecycle
	principal Principal
	kind      string
}

// AccountCommit checks the original credential and generation for each commit.
func AccountCommit(ctx context.Context, fn func(context.Context) error) error {
	request, ok := ctx.Value(accountLeaseKey{}).(*requestLease)
	if !ok {
		return accounts.ErrUnauthorized
	}
	if active, ok := ctx.Value(accountCommitKey{}).(*accountCommitState); ok && active.request == request && active.active.Load() {
		return fn(ctx)
	}
	var lease *accounts.Lease
	var err error
	if request.kind != "" {
		lease, err = request.lifecycle.BeginPrincipal(ctx, request.principal.AccountID, request.kind, request.lease.Generation())
	} else {
		lease, err = request.lifecycle.BeginGeneration(ctx, request.principal.AccountID, request.principal.TokenID, request.lease.Generation())
	}
	if err != nil {
		return accounts.ErrUnauthorized
	}
	defer lease.Done()
	return lease.Commit(func(ctx context.Context) error { return withinAccountCommit(ctx, request, fn) })
}

func proxyClientIP(r *http.Request, trusted []string) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	isTrusted := func(value string) bool {
		ip := net.ParseIP(value)
		if ip == nil {
			return false
		}
		for _, entry := range trusted {
			if configured := net.ParseIP(entry); configured != nil && configured.Equal(ip) {
				return true
			}
			if _, block, err := net.ParseCIDR(entry); err == nil && block.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !isTrusted(peer) {
		return peer
	}
	originalPeer := peer
	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(chain) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(chain[i])
		if net.ParseIP(candidate) == nil {
			return originalPeer
		}
		peer = candidate
		if !isTrusted(candidate) {
			return candidate
		}
	}
	return originalPeer
}

// AdmitTurn charges a new validated log after the Service replay check.
func (a *AccountHandler) AdmitTurn(ctx context.Context, photo bool) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return accounts.ErrUnauthorized
	}
	return AccountCommit(ctx, func(ctx context.Context) error {
		return a.admitOnce(ctx, p.AccountID, photo)
	})
}

// accountResponse maps cancelled authorization failures to the account error body.
type accountResponse struct {
	http.ResponseWriter
	ctx     context.Context
	denied  bool
	written bool
}

func (w *accountResponse) WriteHeader(status int) {
	if w.written {
		return
	}
	w.written = true
	if status >= 400 && w.ctx.Err() != nil {
		w.denied = true
		accountError(w.ResponseWriter, accounts.ErrUnauthorized)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *accountResponse) Write(p []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	if w.denied {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}
func (w *accountResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type accountCommitKey struct{}

// AccountOwnerCommit fences startup and recovery before opening account files.
func AccountOwnerCommit(ctx context.Context, lifecycle *accounts.Lifecycle, id string, fn func(context.Context) error) error {
	lease, err := lifecycle.BeginPrincipal(ctx, id, "owner", 0)
	if err != nil {
		return err
	}
	defer lease.Done()
	req := &requestLease{lease: lease, lifecycle: lifecycle, principal: Principal{AccountID: id, Scope: accounts.ScopeFull}, kind: "owner"}
	return lease.Commit(func(ctx context.Context) error {
		ctx = context.WithValue(ctx, accountLeaseKey{}, req)
		return withinAccountCommit(ctx, req, fn)
	})
}

type admissionKey struct{}
type admissionIdentity struct{ ClientID, Hash string }
type quotaReceipt struct {
	Limits  accounts.Limits
	Hash    string
	At      time.Time
	Day     string
	Photo   bool
	Before  int
	Charged bool
}

// Admission and usage share one durable transaction in the accounts database.
func (a *AccountHandler) admitOnce(ctx context.Context, id string, photo bool) error {
	identity, hasIdentity := ctx.Value(admissionKey{}).(admissionIdentity)
	limits := accounts.Limits{Turns: a.cfg.QuotaTurnsDay, PhotoTurns: a.cfg.QuotaPhotoTurnsDay}
	day := time.Now().UTC().Format("2006-01-02")
	if !hasIdentity {
		return a.store.AddUsageWithinQuota(ctx, id, day, photo, limits)
	}
	if identity.ClientID == "" || identity.Hash == "" {
		return accounts.ErrInvalid
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(a.cfg.AccountsRoot, "accounts.sqlite"))}
	u.RawQuery = url.Values{"mode": {"rw"}, "_pragma": {"foreign_keys(ON)", "busy_timeout(5000)", "synchronous(FULL)"}, "_txlock": {"immediate"}}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fuel_admissions (
 account_id TEXT NOT NULL REFERENCES accounts(id), client_id TEXT NOT NULL,
 request_hash TEXT NOT NULL, day TEXT NOT NULL, photo INTEGER NOT NULL, created_at TEXT NOT NULL,
 PRIMARY KEY(account_id, client_id))`); err != nil {
		return err
	}
	// Settle receipts from the earlier file format before using the SQL identity.
	dir, err := accounts.AccountDir(a.cfg.AccountsRoot, id)
	if err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "admissions.json")); err == nil {
		var receipts map[string]quotaReceipt
		if err := json.Unmarshal(raw, &receipts); err != nil {
			return err
		}
		for client, receipt := range receipts {
			var exists int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM fuel_admissions WHERE account_id = ? AND client_id = ?", id, client).Scan(&exists); err != nil {
				return err
			}
			if exists != 0 {
				continue
			}
			if !receipt.Charged {
				var turns int
				if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT turns FROM usage WHERE account_id = ? AND day = ?), 0)", id, receipt.Day).Scan(&turns); err != nil {
					return err
				}
				if turns == receipt.Before {
					if err := chargeAdmission(ctx, tx, id, receipt.Day, receipt.Photo, receipt.Limits); err != nil {
						return err
					}
				} else if turns != receipt.Before+1 {
					return errors.New("quota admission counter diverged")
				}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO fuel_admissions VALUES (?, ?, ?, ?, ?, ?)", id, client, receipt.Hash, receipt.Day, receipt.Photo, receipt.At.UTC().Format(time.RFC3339Nano)); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var hash string
	err = tx.QueryRowContext(ctx, "SELECT request_hash FROM fuel_admissions WHERE account_id = ? AND client_id = ?", id, identity.ClientID).Scan(&hash)
	if err == nil {
		if hash != identity.Hash {
			return errf(409, "idempotency_conflict", false, "client_id was used for a different request")
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := chargeAdmission(ctx, tx, id, day, photo, limits); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO fuel_admissions VALUES (?, ?, ?, ?, ?, ?)", id, identity.ClientID, identity.Hash, day, photo, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func chargeAdmission(ctx context.Context, tx *sql.Tx, id, day string, photo bool, limits accounts.Limits) error {
	if limits.Turns < 0 || limits.PhotoTurns < 0 {
		return accounts.ErrInvalid
	}
	var turns, photos int
	err := tx.QueryRowContext(ctx, `SELECT coalesce(u.turns, 0), coalesce(u.photo_turns, 0)
 FROM accounts a LEFT JOIN usage u ON u.account_id = a.id AND u.day = ?
 WHERE a.id = ? AND a.status = 'active'`, day, id).Scan(&turns, &photos)
	if errors.Is(err, sql.ErrNoRows) {
		return accounts.ErrInactive
	}
	if err != nil {
		return err
	}
	if (limits.Turns > 0 && turns >= limits.Turns) || (photo && limits.PhotoTurns > 0 && photos >= limits.PhotoTurns) {
		return accounts.ErrQuota
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO usage(account_id, day, turns, photo_turns) VALUES (?, ?, 1, ?)
 ON CONFLICT(account_id, day) DO UPDATE SET turns = turns + 1, photo_turns = photo_turns + excluded.photo_turns`, id, day, photo)
	return err
}

type accountCommitState struct {
	request *requestLease
	active  atomic.Bool
}

func withinAccountCommit(ctx context.Context, req *requestLease, fn func(context.Context) error) error {
	if err := CheckTelegramCommit(ctx); err != nil {
		return err
	}
	state := &accountCommitState{request: req}
	state.active.Store(true)
	defer state.active.Store(false)
	return fn(context.WithValue(ctx, accountCommitKey{}, state))
}

func writeAccountFile(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".account-write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
