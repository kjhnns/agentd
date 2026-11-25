package accounts

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// AppleClient exchanges fresh authorization codes and revokes refresh tokens.
// Configure fields before concurrent use. Refresh tokens never leave Revoke.
type AppleClient struct {
	TeamID     string
	KeyID      string
	ClientID   string
	PrivateKey *ecdsa.PrivateKey
	Transport  http.RoundTripper
	Now        func() time.Time
	Keys       KeySource
	keysOnce   sync.Once
	httpKeys   *HTTPKeySource
}

// ParseApplePrivateKey accepts Apple's PKCS#8 PEM or an SEC1 EC PEM.
func ParseApplePrivateKey(data []byte) (*ecdsa.PrivateKey, error) {
	block, rest := pem.Decode(data)
	if block == nil || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, ErrInvalid
	}
	var key *ecdsa.PrivateKey
	var err error
	switch block.Type {
	case "PRIVATE KEY":
		var parsed any
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = parsed.(*ecdsa.PrivateKey)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, ErrInvalid
	}
	if err != nil || !validApplePrivateKey(key) {
		return nil, ErrInvalid
	}
	return key, nil
}

func validApplePrivateKey(key *ecdsa.PrivateKey) bool {
	if key == nil || key.Curve != elliptic.P256() || key.D == nil || key.X == nil || key.Y == nil ||
		key.D.Sign() <= 0 || key.D.Cmp(elliptic.P256().Params().N) >= 0 || !key.Curve.IsOnCurve(key.X, key.Y) {
		return false
	}
	x, y := key.Curve.ScalarBaseMult(key.D.Bytes())
	return x.Cmp(key.X) == 0 && y.Cmp(key.Y) == 0
}

// ClientSecret creates an ES256 JWT valid for five minutes.
func (c *AppleClient) ClientSecret(now time.Time) (string, error) {
	if c.TeamID == "" || c.KeyID == "" || c.ClientID == "" || !validApplePrivateKey(c.PrivateKey) {
		return "", ErrInvalid
	}
	header, err := jwtJSON(map[string]any{"alg": "ES256", "kid": c.KeyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := jwtJSON(map[string]any{
		"iss": c.TeamID, "sub": c.ClientID, "aud": appleIssuer,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	input := header + "." + claims
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, c.PrivateKey, digest[:])
	if err != nil {
		return "", err
	}
	var signature [64]byte
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(signature[:]), nil
}

func jwtJSON(value any) (string, error) {
	b, err := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(b), err
}

// Revoke verifies the exchange identity without an expected account subject.
// Account deletion must use RevokeForSubject.
func (c *AppleClient) Revoke(ctx context.Context, code string) error {
	return c.revoke(ctx, code, "", "")
}

// RevokeForSubject verifies the exchange belongs to the account being deleted.
func (c *AppleClient) RevokeForSubject(ctx context.Context, code, expectedSub string) error {
	if expectedSub == "" {
		return ErrInvalid
	}
	return c.revoke(ctx, code, expectedSub, "")
}

// RevokeForSubjectHash matches a fresh identity to a completed deletion.
func (c *AppleClient) RevokeForSubjectHash(ctx context.Context, code, expectedHash string) error {
	if len(expectedHash) != 64 {
		return ErrInvalid
	}
	return c.revoke(ctx, code, "", expectedHash)
}

func (c *AppleClient) revoke(ctx context.Context, code, expectedSub, expectedHash string) error {
	if code == "" {
		return ErrInvalid
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	secret, err := c.ClientSecret(now)
	if err != nil {
		return err
	}
	form := url.Values{"client_id": {c.ClientID}, "client_secret": {secret}, "grant_type": {"authorization_code"}, "code": {code}}
	resp, err := c.post(ctx, "/auth/token", form)
	if err != nil {
		return err
	}
	var tokens struct {
		RefreshToken  string `json:"refresh_token"`
		IdentityToken string `json:"id_token"`
		Error         string `json:"error"`
	}
	err = readAppleJSON(resp.Body, &tokens)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if tokens.Error != "" || tokens.RefreshToken == "" {
		return errors.New("accounts: Apple code exchange failed")
	}
	keys := c.Keys
	if keys == nil {
		c.keysOnce.Do(func() { c.httpKeys = NewHTTPKeySource(c.Transport) })
		keys = c.httpKeys
	}
	now = time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	sub, _, err := VerifyAppleIdentityToken(ctx, tokens.IdentityToken, c.ClientID, keys, now)
	if err != nil || (expectedSub != "" && sub != expectedSub) || (expectedHash != "" && subjectHash(sub) != expectedHash) {
		return ErrAppleIdentity
	}
	form = url.Values{"client_id": {c.ClientID}, "client_secret": {secret}, "token": {tokens.RefreshToken}, "token_type_hint": {"refresh_token"}}
	resp, err = c.post(ctx, "/auth/revoke", form)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Apple's successful revocation response has no required body.
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return errors.New("accounts: Apple revocation response failed")
	}
	return nil
}

func (c *AppleClient) post(ctx context.Context, path string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, appleIssuer+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errors.New("accounts: invalid Apple request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := appleHTTPClient(c.Transport).Do(req)
	if err != nil {
		return nil, errors.New("accounts: Apple request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, errors.New("accounts: Apple request rejected")
	}
	return resp, nil
}
