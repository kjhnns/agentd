package accounts

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

const appleIssuer = "https://appleid.apple.com"

var ErrAppleIdentity = errors.New("accounts: invalid Apple identity token")

type KeySource interface {
	Key(context.Context, string) (*rsa.PublicKey, error)
}

// VerifyAppleIdentityToken optionally checks one expected nonce claim verbatim.
// Callers that hash a nonce before sending it to Apple supply that hash here.
func VerifyAppleIdentityToken(ctx context.Context, token, audience string, keys KeySource, now time.Time, nonce ...string) (sub, email string, err error) {
	if audience == "" || keys == nil || len(nonce) > 1 || len(token) > 64*1024 {
		return "", "", ErrAppleIdentity
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", ErrAppleIdentity
	}
	var header struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
	}
	if decodeJWTPart(parts[0], &header) != nil || header.Alg != "RS256" || header.Kid == "" || len(header.Crit) != 0 {
		return "", "", ErrAppleIdentity
	}
	key, err := keys.Key(ctx, header.Kid)
	if err != nil || key == nil || key.N == nil || key.N.BitLen() < 2048 || key.E < 3 || key.E%2 == 0 {
		return "", "", ErrAppleIdentity
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return "", "", ErrAppleIdentity
	}
	var claims struct {
		Issuer   string `json:"iss"`
		Audience string `json:"aud"`
		Subject  string `json:"sub"`
		Email    string `json:"email"`
		Expiry   *int64 `json:"exp"`
		IssuedAt *int64 `json:"iat"`
		Nonce    string `json:"nonce"`
	}
	if decodeJWTPart(parts[1], &claims) != nil || claims.Issuer != appleIssuer || claims.Audience != audience || claims.Subject == "" ||
		claims.Expiry == nil || claims.IssuedAt == nil || *claims.Expiry <= now.Unix() || *claims.IssuedAt > now.Add(5*time.Minute).Unix() {
		return "", "", ErrAppleIdentity
	}
	if len(nonce) == 1 {
		got, want := sha256.Sum256([]byte(claims.Nonce)), sha256.Sum256([]byte(nonce[0]))
		if nonce[0] == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			return "", "", ErrAppleIdentity
		}
	}
	return claims.Subject, claims.Email, nil
}

func decodeJWTPart(part string, out any) error {
	b, err := base64.RawURLEncoding.Strict().DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// HTTPKeySource caches Apple's public keys for 24 hours.
// Configure Transport before use. Concurrent lookups share each refresh.
type HTTPKeySource struct {
	Transport http.RoundTripper
	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	expires   time.Time
	now       func() time.Time
	nextFetch time.Time
	refresh   *keyRefresh
}

type keyRefresh struct {
	done chan struct{}
	keys map[string]*rsa.PublicKey
	err  error
}

func NewHTTPKeySource(transport http.RoundTripper) *HTTPKeySource {
	return &HTTPKeySource{Transport: transport}
}

func appleHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *HTTPKeySource) Key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if kid == "" {
		return nil, ErrAppleIdentity
	}
	s.mu.Lock()
	now := s.clock()
	key := s.keys[kid]
	if key != nil && now.Before(s.expires) {
		s.mu.Unlock()
		return cloneRSAKey(key), nil
	}
	refresh := s.refresh
	if refresh == nil {
		if now.Before(s.nextFetch) {
			s.mu.Unlock()
			return nil, ErrAppleIdentity
		}
		refresh = &keyRefresh{done: make(chan struct{})}
		s.refresh = refresh
		// A caller's cancellation does not cancel work shared by other callers.
		go s.refreshKeys(context.WithoutCancel(ctx), refresh)
	}
	s.mu.Unlock()
	// Bound each waiter even when the transport ignores request cancellation.
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	case <-refresh.done:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refresh.err != nil {
		return nil, refresh.err
	}
	if key = refresh.keys[kid]; key == nil {
		return nil, ErrAppleIdentity
	}
	return cloneRSAKey(key), nil
}

func (s *HTTPKeySource) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *HTTPKeySource) refreshKeys(ctx context.Context, refresh *keyRefresh) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	refresh.keys, refresh.err = s.fetch(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if refresh.err == nil {
		s.keys, s.expires = refresh.keys, now.Add(24*time.Hour)
	}
	s.nextFetch = now.Add(time.Minute)
	s.refresh = nil
	close(refresh.done)
}

func cloneRSAKey(key *rsa.PublicKey) *rsa.PublicKey {
	return &rsa.PublicKey{N: new(big.Int).Set(key.N), E: key.E}
}

func (s *HTTPKeySource) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, appleIssuer+"/auth/keys", nil)
	if err != nil {
		return nil, err
	}
	resp, err := appleHTTPClient(s.Transport).Do(req)
	if err != nil {
		return nil, errors.New("accounts: Apple keys request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("accounts: Apple keys request rejected")
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err = readAppleJSON(resp.Body, &jwks); err != nil {
		return nil, err
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, jwk := range jwks.Keys {
		if jwk.Kty != "RSA" || jwk.Kid == "" || (jwk.Alg != "" && jwk.Alg != "RS256") || (jwk.Use != "" && jwk.Use != "sig") {
			continue
		}
		n, nerr := base64.RawURLEncoding.Strict().DecodeString(jwk.N)
		e, eerr := base64.RawURLEncoding.Strict().DecodeString(jwk.E)
		if nerr != nil || eerr != nil || len(n) == 0 || len(e) == 0 || len(e) > 4 {
			return nil, ErrAppleIdentity
		}
		modulus := new(big.Int).SetBytes(n)
		exponent := new(big.Int).SetBytes(e).Int64()
		if modulus.BitLen() < 2048 || modulus.BitLen() > 8192 || exponent < 3 || exponent > 1<<31-1 || exponent%2 == 0 || keys[jwk.Kid] != nil {
			return nil, ErrAppleIdentity
		}
		keys[jwk.Kid] = &rsa.PublicKey{N: modulus, E: int(exponent)}
	}
	if len(keys) == 0 {
		return nil, ErrAppleIdentity
	}
	return keys, nil
}

func readAppleJSON(r io.Reader, out any) error {
	const maxBody = 1024 * 1024
	b, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil || len(b) > maxBody || json.Unmarshal(b, out) != nil {
		return errors.New("accounts: invalid Apple response")
	}
	return nil
}
