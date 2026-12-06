package web_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/wsutil"
)

// noRedirect is a client that returns redirects instead of following them.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func send(t *testing.T, method, u, body string, set func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if set != nil {
		set(req)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// TestWebSignInAndOriginChecks (hardening item 14): sign-in is a same-origin
// POST that sets a Strict cookie; ?token= is refused everywhere; a cookie
// write or WebSocket from another origin (another local port) is refused;
// the header form is unaffected; GET interrupt is not allowed.
func TestWebSignInAndOriginChecks(t *testing.T) {
	ts, _ := newStack(t)
	self := ts.URL                // http://127.0.0.1:<port>
	other := "http://127.0.0.1:1" // a page on another local port
	host := strings.TrimPrefix(self, "http://")
	origin := func(o string) func(*http.Request) { return func(r *http.Request) { r.Header.Set("Origin", o) } }

	// "/" without a cookie redirects to /ui; an API route stays gated.
	if r := send(t, "GET", self+"/", "", nil); r.StatusCode != http.StatusFound || r.Header.Get("Location") != "/ui" {
		t.Fatalf("GET / = %d %q, want 302 /ui", r.StatusCode, r.Header.Get("Location"))
	}
	if r := send(t, "GET", self+"/sessions", "", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /sessions without auth = %d, want 401", r.StatusCode)
	}
	// ?token= is not accepted on any route.
	for _, p := range []string{"/sessions?token=tok", "/health?token=tok", "/ui?token=tok"} {
		if r := send(t, "GET", self+p, "", nil); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s = %d, want 401", p, r.StatusCode)
		}
	}
	if _, err := wsutil.Dial(wsURL(ts, "/ws?token=tok"), nil); err == nil {
		t.Fatal("WS with ?token= connected")
	}

	// Sign-in: cross-origin, missing origin and a wrong token are refused.
	form := "token=" + url.QueryEscape("tok")
	if r := send(t, "POST", self+"/ui", form, origin(other)); r.StatusCode != http.StatusForbidden || len(r.Cookies()) != 0 {
		t.Fatalf("cross-origin sign-in = %d, want 403 and no cookie", r.StatusCode)
	}
	if r := send(t, "POST", self+"/ui", form, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("sign-in without Origin = %d, want 403", r.StatusCode)
	}
	if r := send(t, "POST", self+"/ui", "token=nope", origin(self)); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
		t.Fatalf("wrong-token sign-in = %d, want 401 and no cookie", r.StatusCode)
	}
	if r := send(t, "POST", self+"/ui", "token=", origin(self)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty-token sign-in = %d, want 401", r.StatusCode)
	}

	// Good sign-in (Sec-Fetch-Site form, as a browser form post sends it).
	r := send(t, "POST", self+"/ui", form, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") })
	if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/ui" {
		t.Fatalf("sign-in = %d %q, want 303 /ui", r.StatusCode, r.Header.Get("Location"))
	}
	var ck *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == "agentd_token" {
			ck = c
		}
	}
	if ck == nil || ck.Value != "tok" || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.MaxAge <= 0 {
		t.Fatalf("cookie = %+v, want agentd_token HttpOnly Strict Path=/ with Max-Age", ck)
	}
	if r.Header.Get("X-Frame-Options") != "DENY" || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("sign-in headers: XFO=%q CC=%q", r.Header.Get("X-Frame-Options"), r.Header.Get("Cache-Control"))
	}
	jar := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "agentd_token", Value: "tok"}) }
	both := func(fs ...func(*http.Request)) func(*http.Request) {
		return func(r *http.Request) {
			for _, f := range fs {
				f(r)
			}
		}
	}

	// Cookie reads work; the page answers 200.
	if r := send(t, "GET", self+"/ui", "", jar); r.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui with cookie = %d, want 200", r.StatusCode)
	}
	if r := send(t, "GET", self+"/sessions", "", jar); r.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions with cookie = %d, want 200", r.StatusCode)
	}

	// Cookie writes: foreign or missing Origin 403, same origin passes the gate.
	if r := send(t, "POST", self+"/sessions", "{}", both(jar, origin(other))); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin cookie POST = %d, want 403", r.StatusCode)
	}
	if r := send(t, "POST", self+"/sessions", "{}", jar); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie POST without Origin = %d, want 403", r.StatusCode)
	}
	if r := send(t, "POST", self+"/sessions/nope/interrupt", "", both(jar, origin(self))); r.StatusCode != http.StatusNotFound {
		t.Fatalf("same-origin cookie POST interrupt = %d, want 404 (passed the gate)", r.StatusCode)
	}
	// GET interrupt is a write in disguise: 405 (it used to run on GET).
	if r := send(t, "GET", self+"/sessions/nope/interrupt", "", jar); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET interrupt = %d, want 405", r.StatusCode)
	}

	// WebSocket with the cookie: foreign Origin refused, own Origin accepted.
	cookieHdr := func(o string) http.Header {
		h := http.Header{"Cookie": []string{"agentd_token=tok"}}
		if o != "" {
			h.Set("Origin", o)
		}
		return h
	}
	if _, err := wsutil.Dial(wsURL(ts, "/ws"), cookieHdr(other)); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("cross-origin cookie WS: err=%v, want a 403 handshake", err)
	}
	if _, err := wsutil.Dial(wsURL(ts, "/ws"), cookieHdr("")); err == nil {
		t.Fatal("cookie WS without Origin connected")
	}
	conn, err := wsutil.Dial(wsURL(ts, "/ws"), cookieHdr("http://"+host))
	if err != nil {
		t.Fatalf("same-origin cookie WS: %v", err)
	}
	conn.Close()
	// Header bearer needs no Origin (CLI, scripts).
	conn, err = wsutil.Dial(wsURL(ts, "/ws"), bearer())
	if err != nil {
		t.Fatalf("header WS: %v", err)
	}
	conn.Close()
}
