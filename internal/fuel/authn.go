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

// publicLimiter uses the peer address. Forwarded headers cannot bypass its limit.
type publicLimiter struct {
	mu    sync.Mutex
	peers map[string]publicWindow
}
type publicWindow struct {
	start time.Time
	count int
}

func (l *publicLimiter) allow(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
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
			if !a.public.allow(r) {
				accountError(w, accounts.ErrQuota)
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
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

func (a *AccountHandler) dispatch(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	svc, release, err := a.registry.Acquire(r.Context(), p.AccountID)
	if err != nil {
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
	if r.Method == "POST" && r.URL.Path == "/fuel/log" {
		if err := a.reserveTurn(w, r, p); err != nil {
			return
		}
	}
	svc.Handler().ServeHTTP(w, r)
}

// reserveTurn counts admission attempts before dispatch. Quotas use UTC days.
// The turn executor can replace this boundary with receipt-aware admission.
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
	err = a.store.AddUsageWithinQuota(r.Context(), p.AccountID, time.Now().UTC().Format("2006-01-02"), photo, accounts.Limits{Turns: a.cfg.QuotaTurnsDay, PhotoTurns: a.cfg.QuotaPhotoTurnsDay})
	if err != nil {
		accountError(w, err)
	}
	return err
}
