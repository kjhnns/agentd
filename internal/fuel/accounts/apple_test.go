package accounts

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type keySourceFunc func(context.Context, string) (*rsa.PublicKey, error)

func (f keySourceFunc) Key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	return f(ctx, kid)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func rsaKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func signIdentity(t *testing.T, key *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	h, err := jwtJSON(header)
	if err != nil {
		t.Fatal(err)
	}
	p, err := jwtJSON(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := h + "." + p
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestVerifyAppleIdentityToken(t *testing.T) {
	key := rsaKey(t)
	keys := keySourceFunc(func(_ context.Context, kid string) (*rsa.PublicKey, error) {
		if kid != "known" {
			return nil, errors.New("unknown key")
		}
		return &key.PublicKey, nil
	})
	for _, tc := range []struct {
		name   string
		change func(map[string]any, map[string]any)
		nonce  []string
		mutate func(string) string
		ok     bool
	}{
		{name: "valid", ok: true},
		{name: "nonce", nonce: []string{"expected"}, ok: true},
		{name: "nonce mismatch", nonce: []string{"wrong"}},
		{name: "empty expected nonce", nonce: []string{""}},
		{name: "multiple nonces", nonce: []string{"expected", "expected"}},
		{name: "nonce missing", nonce: []string{"expected"}, change: func(_, c map[string]any) { delete(c, "nonce") }},
		{name: "wrong issuer", change: func(_, c map[string]any) { c["iss"] = "https://attacker.test" }},
		{name: "wrong audience", change: func(_, c map[string]any) { c["aud"] = "other.app" }},
		{name: "array audience", change: func(_, c map[string]any) { c["aud"] = []string{"fuel.app"} }},
		{name: "expired", change: func(_, c map[string]any) { c["exp"] = testNow.Add(-time.Second).Unix() }},
		{name: "expiry boundary", change: func(_, c map[string]any) { c["exp"] = testNow.Unix() }},
		{name: "before expiry", ok: true, change: func(_, c map[string]any) { c["exp"] = testNow.Add(time.Second).Unix() }},
		{name: "expiry missing", change: func(_, c map[string]any) { delete(c, "exp") }},
		{name: "expiry string", change: func(_, c map[string]any) { c["exp"] = "9999999999" }},
		{name: "future iat", change: func(_, c map[string]any) { c["iat"] = testNow.Add(5*time.Minute + time.Second).Unix() }},
		{name: "iat boundary", ok: true, change: func(_, c map[string]any) { c["iat"] = testNow.Add(5 * time.Minute).Unix() }},
		{name: "iat missing", change: func(_, c map[string]any) { delete(c, "iat") }},
		{name: "iat null", change: func(_, c map[string]any) { c["iat"] = nil }},
		{name: "empty sub", change: func(_, c map[string]any) { c["sub"] = "" }},
		{name: "email missing", ok: true, change: func(_, c map[string]any) { delete(c, "email") }},
		{name: "wrong algorithm", change: func(h, _ map[string]any) { h["alg"] = "HS256" }},
		{name: "none algorithm", change: func(h, _ map[string]any) { h["alg"] = "none" }},
		{name: "unknown kid", change: func(h, _ map[string]any) { h["kid"] = "unknown" }},
		{name: "missing kid", change: func(h, _ map[string]any) { delete(h, "kid") }},
		{name: "critical extension", change: func(h, _ map[string]any) { h["crit"] = []string{"unknown"} }},
		{name: "tampered payload", mutate: func(token string) string {
			parts := strings.Split(token, ".")
			data, _ := base64.RawURLEncoding.DecodeString(parts[1])
			parts[1] = base64.RawURLEncoding.EncodeToString([]byte(strings.ReplaceAll(string(data), "subject", "attacker")))
			return strings.Join(parts, ".")
		}},
		{name: "tampered signature", mutate: func(token string) string {
			parts := strings.Split(token, ".")
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			sig[0] ^= 1
			parts[2] = base64.RawURLEncoding.EncodeToString(sig)
			return strings.Join(parts, ".")
		}},
		{name: "invalid signature encoding", mutate: func(token string) string { return token + "!" }},
		{name: "invalid header encoding", mutate: func(token string) string { return "!" + token }},
		{name: "missing segment", mutate: func(string) string { return "one.two" }},
		{name: "extra segment", mutate: func(token string) string { return token + ".four" }},
		{name: "oversized", mutate: func(string) string { return strings.Repeat("a", 65537) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := map[string]any{"alg": "RS256", "kid": "known"}
			claims := map[string]any{
				"iss": appleIssuer, "aud": "fuel.app", "sub": "subject", "email": "apple@example.test",
				"exp": testNow.Add(time.Hour).Unix(), "iat": testNow.Unix(), "nonce": "expected",
			}
			if tc.change != nil {
				tc.change(header, claims)
			}
			token := signIdentity(t, key, header, claims)
			if tc.mutate != nil {
				token = tc.mutate(token)
			}
			sub, email, err := VerifyAppleIdentityToken(context.Background(), token, "fuel.app", keys, testNow, tc.nonce...)
			if tc.ok {
				wantEmail, _ := claims["email"].(string)
				if err != nil || sub != "subject" || email != wantEmail {
					t.Fatalf("verify = %q, %q, %v", sub, email, err)
				}
			} else if err != ErrAppleIdentity || sub != "" || email != "" {
				t.Fatalf("verify = %q, %q, %v", sub, email, err)
			}
		})
	}
}

func TestVerifyKeySourceFailures(t *testing.T) {
	key := rsaKey(t)
	token := signIdentity(t, key, map[string]any{"alg": "RS256", "kid": "known"}, map[string]any{
		"iss": appleIssuer, "aud": "fuel.app", "sub": "subject", "iat": testNow.Unix(), "exp": testNow.Add(time.Hour).Unix(),
	})
	for _, tc := range []struct {
		name     string
		keys     KeySource
		audience string
	}{
		{"nil source", nil, "fuel.app"},
		{"source error", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return nil, errors.New("secret error") }), "fuel.app"},
		{"nil key", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return nil, nil }), "fuel.app"},
		{"empty key", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &rsa.PublicKey{}, nil }), "fuel.app"},
		{"weak key", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) {
			return &rsa.PublicKey{N: big.NewInt(15), E: 3}, nil
		}), "fuel.app"},
		{"even exponent", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &rsa.PublicKey{N: key.N, E: 4}, nil }), "fuel.app"},
		{"empty audience", keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &key.PublicKey, nil }), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := VerifyAppleIdentityToken(context.Background(), token, tc.audience, tc.keys, testNow); err != ErrAppleIdentity {
				t.Fatalf("verify = %v", err)
			}
		})
	}
}

func jwk(key *rsa.PublicKey, kid string) map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func jwksBody(t *testing.T, keys ...map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHTTPKeySourceCache(t *testing.T) {
	key := rsaKey(t)
	now := testNow
	calls := 0
	body := jwksBody(t, jwk(&key.PublicKey, "first"))
	source := NewHTTPKeySource(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.String() != appleIssuer+"/auth/keys" {
			t.Errorf("request = %s %s", req.Method, req.URL)
		}
		return response(http.StatusOK, body), nil
	}))
	source.now = func() time.Time { return now }
	for _, tc := range []struct {
		name, kid string
		age       time.Duration
		rotate    bool
		calls     int
		ok        bool
	}{
		{"initial", "first", 0, false, 1, true},
		{"cached", "first", time.Hour, false, 1, true},
		{"before expiry", "first", 24*time.Hour - time.Nanosecond, false, 1, true},
		{"at expiry", "first", 24 * time.Hour, false, 2, true},
		{"rotation", "second", 25 * time.Hour, true, 3, true},
		{"new cached", "second", 26 * time.Hour, false, 3, true},
		{"unknown refresh once", "unknown", 26 * time.Hour, false, 4, false},
		{"empty kid", "", 26 * time.Hour, false, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = testNow.Add(tc.age)
			if tc.rotate {
				body = jwksBody(t, jwk(&key.PublicKey, "second"))
			}
			got, err := source.Key(context.Background(), tc.kid)
			if (err == nil) != tc.ok || calls != tc.calls {
				t.Fatalf("key = %v, calls = %d, want %d", err, calls, tc.calls)
			}
			if tc.ok {
				if got.N.Cmp(key.N) != 0 || got.E != key.E {
					t.Fatal("wrong public key")
				}
				// A caller cannot mutate the cached public key.
				got.N.SetInt64(0)
			}
		})
	}
}

func TestHTTPKeySourceFailures(t *testing.T) {
	key := rsaKey(t)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		change func(map[string]any)
		fail   bool
	}{
		{name: "valid", status: 200},
		{name: "optional alg and use", status: 200, change: func(k map[string]any) { delete(k, "alg"); delete(k, "use") }},
		{name: "status", status: 503, fail: true},
		{name: "redirect", status: 302, fail: true},
		{name: "malformed JSON", status: 200, body: "{", fail: true},
		{name: "trailing JSON", status: 200, body: "{} {}", fail: true},
		{name: "empty keys", status: 200, body: `{"keys":[]}`, fail: true},
		{name: "oversized body", status: 200, body: strings.Repeat(" ", 1024*1024+1), fail: true},
		{name: "not RSA", status: 200, change: func(k map[string]any) { k["kty"] = "EC" }, fail: true},
		{name: "bad alg", status: 200, change: func(k map[string]any) { k["alg"] = "HS256" }, fail: true},
		{name: "encryption key", status: 200, change: func(k map[string]any) { k["use"] = "enc" }, fail: true},
		{name: "missing kid", status: 200, change: func(k map[string]any) { delete(k, "kid") }, fail: true},
		{name: "invalid modulus", status: 200, change: func(k map[string]any) { k["n"] = "!" }, fail: true},
		{name: "weak modulus", status: 200, change: func(k map[string]any) { k["n"] = "Dw" }, fail: true},
		{name: "empty exponent", status: 200, change: func(k map[string]any) { k["e"] = "" }, fail: true},
		{name: "even exponent", status: 200, change: func(k map[string]any) { k["e"] = "BA" }, fail: true},
		{name: "oversized exponent", status: 200, change: func(k map[string]any) { k["e"] = "AQAAAAE" }, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := jwk(&key.PublicKey, "known")
			if tc.change != nil {
				tc.change(k)
			}
			body := tc.body
			if body == "" {
				body = jwksBody(t, k)
			}
			calls := 0
			source := NewHTTPKeySource(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls++
				r := response(tc.status, body)
				r.Header.Set("Location", "https://attacker.test/keys")
				return r, nil
			}))
			_, err := source.Key(context.Background(), "known")
			if (err != nil) != tc.fail || calls != 1 {
				t.Fatalf("key = %v, calls = %d", err, calls)
			}
		})
	}
	t.Run("duplicate kid", func(t *testing.T) {
		source := NewHTTPKeySource(roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return response(200, jwksBody(t, jwk(&key.PublicKey, "known"), jwk(&key.PublicKey, "known"))), nil
		}))
		if _, err := source.Key(context.Background(), "known"); err == nil {
			t.Fatal("duplicate kid accepted")
		}
	})
}

func TestHTTPKeySourceConcurrentAndFailedRefresh(t *testing.T) {
	key := rsaKey(t)
	body := jwksBody(t, jwk(&key.PublicKey, "known"))
	calls := 0
	fail := false
	source := NewHTTPKeySource(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if fail {
			return nil, errors.New("transport failure")
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return response(200, body), nil
	}))
	source.now = func() time.Time { return testNow }
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := source.Key(context.Background(), "known"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("concurrent refresh count = %d", calls)
	}
	fail = true
	source.now = func() time.Time { return testNow.Add(time.Minute) }
	if _, err := source.Key(context.Background(), "unknown"); err == nil {
		t.Fatal("failed refresh accepted")
	}
	if _, err := source.Key(context.Background(), "known"); err != nil || calls != 2 {
		t.Fatalf("fresh known cache lost: %v, %d", err, calls)
	}
	source.now = func() time.Time { return testNow.Add(24 * time.Hour) }
	if _, err := source.Key(context.Background(), "known"); err == nil {
		t.Fatal("expired key used after failed refresh")
	}
	fail = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := source.Key(ctx, "known"); err == nil {
		t.Fatal("cancelled fetch accepted")
	}
}

func verifyClientSecret(t *testing.T, token string, key *ecdsa.PublicKey) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("secret has %d parts", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("signature length = %d, %v", len(sig), err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("invalid ES256 signature")
	}
	var header, claims map[string]any
	if err := decodeJWTPart(parts[0], &header); err != nil {
		t.Fatal(err)
	}
	if header["alg"] != "ES256" || header["kid"] != "key-id" || header["typ"] != "JWT" {
		t.Fatalf("header = %+v", header)
	}
	if err := decodeJWTPart(parts[1], &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestClientSecret(t *testing.T) {
	key := ecKey(t)
	for _, now := range []time.Time{testNow, testNow.Add(time.Hour), testNow.Add(-time.Hour)} {
		t.Run(now.Format(time.RFC3339), func(t *testing.T) {
			client := AppleClient{TeamID: "team-id", KeyID: "key-id", ClientID: "fuel.app", PrivateKey: key}
			secret, err := client.ClientSecret(now)
			if err != nil {
				t.Fatal(err)
			}
			claims := verifyClientSecret(t, secret, &key.PublicKey)
			for _, tc := range []struct {
				claim string
				want  any
			}{
				{"iss", "team-id"}, {"sub", "fuel.app"}, {"aud", appleIssuer},
				{"iat", float64(now.Unix())}, {"exp", float64(now.Add(5 * time.Minute).Unix())},
			} {
				if claims[tc.claim] != tc.want {
					t.Errorf("%s = %v, want %v", tc.claim, claims[tc.claim], tc.want)
				}
			}
		})
	}
	wrongCurve, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*AppleClient)
	}{
		{"team", func(c *AppleClient) { c.TeamID = "" }},
		{"key id", func(c *AppleClient) { c.KeyID = "" }},
		{"client id", func(c *AppleClient) { c.ClientID = "" }},
		{"nil key", func(c *AppleClient) { c.PrivateKey = nil }},
		{"wrong curve", func(c *AppleClient) { c.PrivateKey = wrongCurve }},
		{"empty key", func(c *AppleClient) { c.PrivateKey = &ecdsa.PrivateKey{} }},
		{"zero scalar", func(c *AppleClient) { k := *key; k.D = big.NewInt(0); c.PrivateKey = &k }},
		{"mismatched key", func(c *AppleClient) { k := *key; k.D = big.NewInt(1); c.PrivateKey = &k }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := AppleClient{TeamID: "team-id", KeyID: "key-id", ClientID: "fuel.app", PrivateKey: key}
			tc.change(&c)
			if secret, err := c.ClientSecret(testNow); err != ErrInvalid || secret != "" {
				t.Fatalf("secret = %q, %v", secret, err)
			}
		})
	}
}

func TestParseApplePrivateKey(t *testing.T) {
	key := ecKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sec1, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	rsaDER, err := x509.MarshalPKCS8PrivateKey(rsaKey(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind string
		der        []byte
		extra      string
		ok         bool
	}{
		{"PKCS8", "PRIVATE KEY", pkcs8, "", true},
		{"SEC1", "EC PRIVATE KEY", sec1, "", true},
		{"whitespace", "PRIVATE KEY", pkcs8, "\n  ", true},
		{"trailing data", "PRIVATE KEY", pkcs8, "secret", false},
		{"wrong PEM type", "PUBLIC KEY", pkcs8, "", false},
		{"invalid DER", "PRIVATE KEY", []byte("invalid"), "", false},
		{"RSA", "PRIVATE KEY", rsaDER, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append(pem.EncodeToMemory(&pem.Block{Type: tc.kind, Bytes: tc.der}), tc.extra...)
			got, err := ParseApplePrivateKey(data)
			if (err == nil) != tc.ok || (tc.ok && !got.Equal(key)) {
				t.Fatalf("parse = %v", err)
			}
		})
	}
	if _, err := ParseApplePrivateKey([]byte("not PEM")); err != ErrInvalid {
		t.Fatalf("non-PEM = %v", err)
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestAppleClientRevoke(t *testing.T) {
	key := ecKey(t)
	identityKey := rsaKey(t)
	identity := signIdentity(t, identityKey, map[string]any{"alg": "RS256", "kid": "known"}, map[string]any{
		"iss": appleIssuer, "aud": "fuel.app", "sub": "subject", "iat": testNow.Unix(), "exp": testNow.Add(time.Hour).Unix(),
	})
	for _, tc := range []struct {
		name           string
		exchangeStatus int
		exchangeBody   string
		revokeStatus   int
		transportError bool
		code           string
		wantCalls      int
		ok             bool
	}{
		{"success", 200, `{"refresh_token":"private-refresh","access_token":"unused"}`, 200, false, "fresh-code", 2, true},
		{"exchange rejected", 400, "sensitive-code", 200, false, "fresh-code", 1, false},
		{"exchange malformed", 200, "{", 200, false, "fresh-code", 1, false},
		{"missing refresh token", 200, `{"access_token":"unused"}`, 200, false, "fresh-code", 1, false},
		{"exchange error object", 200, `{"error":"invalid_grant","refresh_token":"private-refresh"}`, 200, false, "fresh-code", 1, false},
		{"revoke rejected", 200, `{"refresh_token":"private-refresh"}`, 503, false, "fresh-code", 2, false},
		{"exchange redirect", 302, "", 200, false, "fresh-code", 1, false},
		{"revoke redirect", 200, `{"refresh_token":"private-refresh"}`, 302, false, "fresh-code", 2, false},
		{"transport failure", 200, "", 200, true, "fresh-code", 1, false},
		{"empty code", 200, "", 200, false, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var bodies []*trackedBody
			client := AppleClient{TeamID: "team-id", KeyID: "key-id", ClientID: "fuel.app", PrivateKey: key, Now: func() time.Time { return testNow }}
			client.Keys = keySourceFunc(func(context.Context, string) (*rsa.PublicKey, error) { return &identityKey.PublicKey, nil })
			client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodPost || req.URL.Host != "appleid.apple.com" || req.URL.Scheme != "https" || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Errorf("bad request: %s %s %v", req.Method, req.URL, req.Header)
				}
				if tc.transportError {
					return nil, errors.New("sensitive-code private-refresh")
				}
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				form, err := url.ParseQuery(string(data))
				if err != nil {
					t.Fatal(err)
				}
				if form.Get("client_id") != "fuel.app" {
					t.Error("wrong client id")
				}
				claims := verifyClientSecret(t, form.Get("client_secret"), &key.PublicKey)
				if claims["iat"] != float64(testNow.Unix()) {
					t.Error("clock was not injected")
				}
				status, body := tc.exchangeStatus, tc.exchangeBody
				if strings.Contains(body, `"refresh_token"`) {
					body = strings.TrimSuffix(body, "}") + `,"id_token":"` + identity + `"}`
				}
				if calls == 1 {
					if req.URL.Path != "/auth/token" || form.Get("code") != "fresh-code" || form.Get("grant_type") != "authorization_code" || form.Get("token") != "" {
						t.Error("invalid exchange request")
					}
				} else {
					if req.URL.Path != "/auth/revoke" || form.Get("token") != "private-refresh" || form.Get("token_type_hint") != "refresh_token" || form.Get("code") != "" {
						t.Error("invalid revoke request")
					}
					status, body = tc.revokeStatus, ""
				}
				tracked := &trackedBody{Reader: strings.NewReader(body)}
				bodies = append(bodies, tracked)
				resp := response(status, "")
				resp.Body = tracked
				resp.Header.Set("Location", "https://attacker.test/steal")
				return resp, nil
			})
			err := client.Revoke(context.Background(), tc.code)
			if (err == nil) != tc.ok || calls != tc.wantCalls {
				t.Fatalf("Revoke = %v, calls = %d", err, calls)
			}
			if err != nil && (strings.Contains(err.Error(), "private-refresh") || strings.Contains(err.Error(), "sensitive-code")) {
				t.Fatalf("secret in error: %v", err)
			}
			for _, body := range bodies {
				if !body.closed {
					t.Error("response body not closed")
				}
			}
		})
	}
}
