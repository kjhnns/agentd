package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"sync"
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
	switch {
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
		if r.URL.Path == "/fuel/session" || strings.HasPrefix(r.URL.Path, "/fuel/session/") || r.URL.Path == "/fuel/link/confirm" {
			writeErr(w, errf(404, "not_found", false, "no such route"))
			return
		}
		if r.URL.Path == "/fuel/web" || strings.HasPrefix(r.URL.Path, "/fuel/web/") {
			if !a.cfg.WebEnabled {
				writeErr(w, errf(404, "not_found", false, "no such route"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/fuel/account/apple" {
			if !a.public.allow(r) {
				accountError(w, accounts.ErrQuota)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			accountError(w, accounts.ErrUnauthorized)
			return
		}
		account, scope, tokenID, err := a.store.Resolve(r.Context(), strings.TrimPrefix(h, "Bearer "))
		if err != nil {
			accountError(w, accounts.ErrUnauthorized)
			return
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
		ctx = context.WithValue(ctx, accountLeaseKey{}, &requestLease{lease, a.lifecycle, p})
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
	account, _, token, err := a.store.Resolve(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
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
}

// AccountCommit checks the original credential and generation for each commit.
func AccountCommit(ctx context.Context, fn func(context.Context) error) error {
	request, ok := ctx.Value(accountLeaseKey{}).(*requestLease)
	if !ok {
		return accounts.ErrUnauthorized
	}
	lease, err := request.lifecycle.BeginGeneration(ctx, request.principal.AccountID, request.principal.TokenID, request.lease.Generation())
	if err != nil {
		return accounts.ErrUnauthorized
	}
	defer lease.Done()
	return lease.Commit(fn)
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
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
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
		return a.store.AddUsageWithinQuota(ctx, p.AccountID, time.Now().UTC().Format("2006-01-02"), photo, accounts.Limits{Turns: a.cfg.QuotaTurnsDay, PhotoTurns: a.cfg.QuotaPhotoTurnsDay})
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
