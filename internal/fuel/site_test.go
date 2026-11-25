package fuel

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

func TestSitePrivacyMinimisation(t *testing.T) {
	body := siteRequest(siteTestHandler(siteTestConfig()), "GET", "/privacy").Body.String()
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"ignores email addresses supplied by Apple", true},
		{"minimal tombstone", true},
		{"anonymous tombstone", false},
		{"does not wipe their raw bytes from the disk", true},
		{"secure deletion and a truncating checkpoint before cleanup succeeds", true},
		{"an upgrade rebuilds historical pages once", true},
		{"including older admissions", true},
		{"a SHA-256 hash of the source directory, with no path", true},
		{"one-way SHA-256 hash of the Apple identifier", true},
		{"lifecycle generation", true},
		{"Redeemed invites stay used", true},
		{"new empty account only when the signup policy allows it", true},
		{"verified identity matches the tombstone hash", true},
		{"The hash stays after revocation succeeds", true},
		{"an email address if Apple supplies one", false},
		{"including its Apple subject and email", false},
		{"Deletion does not erase those records", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if strings.Contains(body, tc.text) != tc.want {
				t.Fatalf("privacy claim %q present = %v", tc.text, !tc.want)
			}
		})
	}
}

func TestSitePrivacyNewSignupAfterDeletion(t *testing.T) {
	for _, tc := range []struct {
		policy string
		invite bool
		want   int
	}{
		{"open", false, 200}, {"closed", false, 403}, {"closed", true, 403},
		{"invite", false, 403}, {"invite", true, 200},
	} {
		t.Run(tc.policy+strconv.FormatBool(tc.invite), func(t *testing.T) {
			f := newAccountFixture(t)
			ctx := context.Background()
			if err := f.h.lifecycle.BindAppleSub(ctx, f.a.ID, "privacy-identity"); err != nil {
				t.Fatal(err)
			}
			f.h.cfg.Signup = tc.policy
			f.h.verify = func(context.Context, string, string) (string, string, error) {
				return "privacy-identity", "discarded@example.test", nil
			}
			requireCode(t, f.do("DELETE", "/fuel/account", f.at, map[string]string{"authorization_code": "fresh"}), 204)
			body := map[string]string{"identity_token": "verified", "nonce": "nonce"}
			if tc.invite {
				codes, err := f.store.CreateInvites(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				body["invite_code"] = codes[0]
			}
			w := f.do("POST", "/fuel/account/apple", "", body)
			requireCode(t, w, tc.want)
			if tc.want == 200 {
				var out struct {
					AccountID string `json:"account_id"`
					Token     string `json:"token"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				if out.AccountID == "" || out.AccountID == f.a.ID || strings.Contains(w.Body.String(), "email") {
					t.Fatal("signup revived account or exposed email", w.Body)
				}
				account, _, _, err := f.store.Resolve(ctx, out.Token)
				if err != nil || account.Email != "" {
					t.Fatal(account, err)
				}
				w = f.do("GET", "/fuel/account", out.Token, nil)
				requireCode(t, w, 200)
				if strings.Contains(w.Body.String(), "email") || !strings.Contains(w.Body.String(), `"has_goals":false`) {
					t.Fatal("new account is not empty", w.Body)
				}
			}
		})
	}
}

func siteRequest(h http.Handler, method, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func siteTestHandler(c DaemonConfig) http.Handler {
	a := &AccountHandler{cfg: c}
	return a.siteHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(418) }))
}

func siteTestConfig() DaemonConfig {
	c := DefaultDaemonConfig()
	c.AccountsEnabled = true
	c.SiteContact = "owner@example.test"
	return c
}

func TestSiteRoutes(t *testing.T) {
	f := newAccountFixture(t)
	f.h.cfg.SiteContact = "owner@example.test"
	css, _ := siteFiles.ReadFile("site/style.css")
	for _, tc := range []struct {
		path, typ string
		status    int
	}{
		{"/", "text/html; charset=utf-8", 200},
		{"/privacy", "text/html; charset=utf-8", 200},
		{"/docs", "text/html; charset=utf-8", 200},
		{"/site/style.css", "text/css; charset=utf-8", 200},
		{"/site/unknown.css", "text/plain; charset=utf-8", 404},
	} {
		t.Run(tc.path, func(t *testing.T) {
			get := siteRequest(f.h.Handler(), "GET", tc.path)
			head := siteRequest(f.h.Handler(), "HEAD", tc.path)
			for _, w := range []*httptest.ResponseRecorder{get, head} {
				if w.Code != tc.status || w.Header().Get("Content-Type") != tc.typ {
					t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
				}
				for name, want := range map[string]string{"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"} {
					if w.Header().Get(name) != want {
						t.Errorf("%s: %q", name, w.Header().Get(name))
					}
				}
				if !strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "default-src 'self';") {
					t.Error("missing CSP")
				}
				if len(w.Header().Values("Set-Cookie")) != 0 {
					t.Error("page sets a cookie")
				}
			}
			if head.Body.Len() != 0 || !reflect.DeepEqual(head.Header(), get.Header()) {
				t.Errorf("HEAD differs: %v / %v", head.Header(), get.Header())
			}
			if get.Header().Get("Content-Length") != strconv.Itoa(get.Body.Len()) {
				t.Error("incorrect content length")
			}
			if get.Body.Len()+len(css) >= 30<<10 {
				t.Errorf("page and CSS exceed size limit: %d", get.Body.Len()+len(css))
			}
			if tc.path == "/site/style.css" && get.Header().Get("Cache-Control") != "public, max-age=3600" {
				t.Error("asset cache policy")
			}
		})
	}
}

func TestSitePathsAndMethods(t *testing.T) {
	for _, path := range []string{"/site", "/site/", "/site/privacy.html", "/site/shared.html", "/site/../privacy", "/site/../../config.go", "/site/%2e%2e/privacy", "/site/%252e%252e/privacy", "/site%2fstyle.css", "/site//style.css", "/site/./style.css", "/site/style.css/", "/site/%73tyle.css", "/site/%5c..%5cconfig.go"} {
		t.Run(path, func(t *testing.T) {
			for _, method := range []string{"GET", "HEAD"} {
				w := siteRequest(siteTestHandler(siteTestConfig()), method, path)
				if w.Code != 404 || w.Header().Get("Location") != "" {
					t.Fatalf("%s: %d %s", method, w.Code, w.Body)
				}
				if method == "HEAD" && w.Body.Len() != 0 {
					t.Error("HEAD body")
				}
			}
		})
	}
	for _, path := range []string{"/", "/privacy", "/docs", "/site/style.css"} {
		for _, method := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
			t.Run(method+path, func(t *testing.T) {
				w := siteRequest(siteTestHandler(siteTestConfig()), method, path)
				if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
					t.Fatalf("%d %v", w.Code, w.Header())
				}
			})
		}
	}
}

func TestSiteLegacyUnchanged(t *testing.T) {
	for _, web := range []bool{false, true} {
		t.Run(strconv.FormatBool(web), func(t *testing.T) {
			h := newLocalHarness(t, func(o *Options) { o.Web = WebOptions{Enabled: web, PublicOrigin: "https://fuel.example.test"} })
			for _, path := range []string{"/", "/privacy", "/docs", "/site/style.css", "/site/unknown.css"} {
				for _, method := range []string{"GET", "HEAD"} {
					for _, token := range []string{"", testToken} {
						r := httptest.NewRequest(method, path, nil)
						if token != "" {
							r.Header.Set("Authorization", "Bearer "+token)
						}
						original, wrapped := httptest.NewRecorder(), httptest.NewRecorder()
						h.h.ServeHTTP(original, r)
						a := &AccountHandler{cfg: DefaultDaemonConfig()}
						a.siteHandler(h.h).ServeHTTP(wrapped, r.Clone(r.Context()))
						if original.Code != wrapped.Code || original.Body.String() != wrapped.Body.String() || !reflect.DeepEqual(original.Header(), wrapped.Header()) {
							t.Fatalf("legacy changed: %s %s", method, path)
						}
						want := 401
						if token != "" {
							want = 404
						}
						if original.Code != want {
							t.Fatalf("legacy baseline %s %s: %d %s", method, path, original.Code, original.Body)
						}
					}
				}
			}
		})
	}
}

func TestSitePrivacyContactAndLog(t *testing.T) {
	for _, contact := range []string{"", " \t", "owner@example.test"} {
		t.Run(contact, func(t *testing.T) {
			c := siteTestConfig()
			c.SiteContact = contact
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			h := siteTestHandler(c)
			for _, method := range []string{"GET", "HEAD"} {
				w := siteRequest(h, method, "/privacy")
				want := 200
				if strings.TrimSpace(contact) == "" {
					want = 503
				}
				if w.Code != want {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				if want == 503 && w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
					t.Error("503 not plain text")
				}
				if method == "HEAD" && w.Body.Len() != 0 {
					t.Error("HEAD body")
				}
			}
			if strings.Contains(logs.String(), "site_contact") != (strings.TrimSpace(contact) == "") {
				t.Fatalf("log %q", logs.String())
			}
		})
	}
}

func TestSiteCredentialsAndConfiguredLimits(t *testing.T) {
	for _, credential := range []string{"", "invalid", "fuel_example"} {
		for _, path := range []string{"/", "/privacy", "/docs", "/site/style.css"} {
			t.Run(credential+path, func(t *testing.T) {
				r := httptest.NewRequest("GET", path, nil)
				if credential != "" {
					r.Header.Set("Authorization", "Bearer "+credential)
					r.Header.Set("Cookie", "fuel_session="+credential)
				}
				w := httptest.NewRecorder()
				siteTestHandler(siteTestConfig()).ServeHTTP(w, r)
				if w.Code != 200 || len(w.Header().Values("Set-Cookie")) != 0 {
					t.Fatalf("public route used credentials: %d %v", w.Code, w.Header())
				}
			})
		}
	}
	for _, tc := range []struct {
		turns, photos, slots  int
		wantTurns, wantPhotos string
	}{
		{60, 30, 4, "60 admitted turns", "30 photo turns"},
		{7, 3, 2, "7 admitted turns", "3 photo turns"},
		{0, 0, 1, "no daily turn quota", "no daily photo quota"},
	} {
		t.Run(strconv.Itoa(tc.turns), func(t *testing.T) {
			c := siteTestConfig()
			c.QuotaTurnsDay, c.QuotaPhotoTurnsDay, c.ModelSlots = tc.turns, tc.photos, tc.slots
			body := siteRequest(siteTestHandler(c), "GET", "/docs").Body.String()
			for _, want := range []string{tc.wantTurns, tc.wantPhotos, "slot count is " + strconv.Itoa(tc.slots)} {
				if !strings.Contains(body, want) {
					t.Errorf("missing configured limit %q", want)
				}
			}
		})
	}
}

func TestSiteLimiter(t *testing.T) {
	for _, path := range []string{"/", "/privacy", "/docs", "/site/style.css", "/site/missing"} {
		t.Run(path, func(t *testing.T) {
			c := siteTestConfig()
			a := &AccountHandler{cfg: c}
			// Sign-in and the site share this same limiter instance.
			r := httptest.NewRequest("POST", "/fuel/account/apple", nil)
			for i := 0; i < 30; i++ {
				if !a.public.allow(r) {
					t.Fatal("early limit")
				}
			}
			h := a.siteHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
			for _, method := range []string{"GET", "HEAD"} {
				w := siteRequest(h, method, path)
				if w.Code != 429 || w.Header().Get("Retry-After") != "60" {
					t.Fatalf("%d %v", w.Code, w.Header())
				}
				if method == "HEAD" && w.Body.Len() != 0 {
					t.Error("HEAD body")
				}
			}
			if w := siteRequest(h, "GET", "/fuel/web/"); w.Code != 204 {
				t.Fatal("site intercepted browser app")
			}
			r = httptest.NewRequest("GET", path, nil)
			r.RemoteAddr = "192.0.2.2:1234"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code == 429 {
				t.Error("different client shares limit")
			}
		})
	}
}

func TestSiteConfigAndContent(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		days    int
		bad     bool
	}{
		{true, -1, true}, {true, 0, false}, {true, 30, false}, {false, -1, false},
	} {
		t.Run(strconv.FormatBool(tc.enabled)+strconv.Itoa(tc.days), func(t *testing.T) {
			c := siteTestConfig()
			c.AccountsEnabled = tc.enabled
			c.SiteBackupDays = tc.days
			c.AccountsRoot = t.TempDir()
			c.AppleAudience, c.AppleTeamID, c.AppleKeyID, c.ApplePrivateKey = "app", "team", "key", "private"
			if err := c.ValidateAccounts(); (err != nil) != tc.bad {
				t.Fatalf("backup validation: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		raw                     string
		days                    int
		contact, operator, link string
		bad                     bool
	}{
		{days: 30},
		{raw: "site_backup_days = 14\nsite_contact = \"owner@example.test\"\nsite_operator = \"Operator\"\nsite_testflight_url = \"https://testflight.apple.com/join/abcd\"", days: 14, contact: "owner@example.test", operator: "Operator", link: "https://testflight.apple.com/join/abcd"},
		{raw: "site_backup_days = nope", bad: true},
		{raw: "site_contact = 1", bad: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			c, err := ParseDaemonConfig([]byte(tc.raw))
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if !tc.bad && (c.SiteBackupDays != tc.days || c.SiteContact != tc.contact || c.SiteOperator != tc.operator || c.SiteTestflightURL != tc.link) {
				t.Fatal("wrong config values")
			}
		})
	}
	for _, tc := range []struct {
		url  string
		link bool
	}{
		{"", false}, {"https://testflight.apple.com/join/abcd", true}, {"javascript:alert(1)", false}, {"https://evil.test/join/a", false}, {"https://testflight.apple.com.evil.test/join/a", false}, {"https://user@testflight.apple.com/join/a", false}, {"http://testflight.apple.com/join/a", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			c := siteTestConfig()
			c.SiteTestflightURL = tc.url
			body := siteRequest(siteTestHandler(c), "GET", "/").Body.String()
			if strings.Contains(body, "Join Fuel on TestFlight") != tc.link {
				t.Fatal(body)
			}
			if !tc.link && !strings.Contains(body, "personal invitation") {
				t.Fatal(body)
			}
		})
	}
	for _, tc := range []struct{ provider, base, want string }{
		{"openai", "", "OpenAI, through its API"},
		{"openai", "https://api.openai.com/v1", "OpenAI, through its API"},
		{"openai", "https://generativelanguage.googleapis.com/v1beta/openai", "Google, through its OpenAI-compatible API"},
		{"openai", "https://other.example/v1", "endpoint configured by the operator"},
		{"codex", "", "experimental Codex adapter"},
		{"other", "", "configured model provider"},
	} {
		t.Run(tc.provider+tc.base, func(t *testing.T) {
			c := siteTestConfig()
			c.ModelProvider = tc.provider
			c.ModelBaseURL = tc.base
			body := siteRequest(siteTestHandler(c), "GET", "/privacy").Body.String()
			if !strings.Contains(body, tc.want) {
				t.Fatal(body)
			}
		})
	}
	for _, tc := range []struct {
		provider, base, modelKey, whisperKey string
		enabled                              bool
	}{
		{"openai", "", "key", "", true}, {"openai", "https://other.test", "key", "", false}, {"codex", "", "key", "", false}, {"codex", "", "", "key", true}, {"openai", "", "", "", false},
	} {
		t.Run(tc.provider+tc.base+tc.whisperKey, func(t *testing.T) {
			c := siteTestConfig()
			c.ModelProvider = tc.provider
			c.ModelBaseURL = tc.base
			c.ModelKey = tc.modelKey
			c.WhisperKey = tc.whisperKey
			body := siteRequest(siteTestHandler(c), "GET", "/privacy").Body.String()
			if strings.Contains(body, "Voice audio goes to OpenAI") != tc.enabled {
				t.Fatal(body)
			}
		})
	}
	for _, days := range []int{0, 14, 30} {
		c := siteTestConfig()
		c.SiteBackupDays = days
		c.SiteOperator = "<script>operator</script>"
		c.SiteContact = "<script>contact</script>"
		w := siteRequest(siteTestHandler(c), "GET", "/privacy")
		if !strings.Contains(w.Body.String(), strconv.Itoa(days)+" days") || strings.Contains(w.Body.String(), "<script>") {
			t.Fatal(w.Body.String())
		}
	}
	c := siteTestConfig()
	c.SiteContact = strings.Repeat("x", 30<<10)
	if w := siteRequest(siteTestHandler(c), "GET", "/privacy"); w.Code != 503 {
		t.Fatal("oversized config rendered")
	}
	for _, host := range []string{"fuel.example.test", "localhost:8080", "[::1]:8080", "evil.test$(id)"} {
		r := httptest.NewRequest("GET", "/docs", nil)
		r.Host = host
		w := httptest.NewRecorder()
		siteTestHandler(siteTestConfig()).ServeHTTP(w, r)
		want := "https://" + host
		if strings.Contains(host, "$") {
			want = "https://invalid.invalid"
		}
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal("wrong request host")
		}
	}
}

func TestSiteNoExternalResources(t *testing.T) {
	resource := regexp.MustCompile(`(?:src|href)="([^"]+)"`)
	for _, path := range []string{"/", "/privacy", "/docs"} {
		t.Run(path, func(t *testing.T) {
			body := siteRequest(siteTestHandler(siteTestConfig()), "GET", path).Body.String()
			for _, m := range resource.FindAllStringSubmatch(body, -1) {
				if !strings.HasPrefix(m[1], "/") && !strings.HasPrefix(m[1], "#") {
					t.Errorf("external resource %q", m[1])
				}
			}
			for _, bad := range []string{"<script", "<iframe", "<object", "<form", " style=", " onclick="} {
				if strings.Contains(body, bad) {
					t.Errorf("unexpected active content %q", bad)
				}
			}
			for _, want := range []string{`<html lang="en">`, `name="viewport"`, `<main id="main">`, `/site/style.css`, `viewBox="0 0 32 32"`} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q", want)
				}
			}
		})
	}
	css, _ := siteFiles.ReadFile("site/style.css")
	for _, bad := range []string{"url(", "@import"} {
		if strings.Contains(string(css), bad) {
			t.Errorf("CSS resource: %s", bad)
		}
	}
	original, err := os.ReadFile("web/style.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, color := range []string{"#ffffff", "#f6f6f6", "#e2e2e2", "#111111", "#6b6b6b", "#0e0e0e", "#181818", "#2c2c2c", "#f0f0f0", "#9a9a9a"} {
		if !strings.Contains(string(css), color) || !strings.Contains(string(original), color) {
			t.Errorf("palette differs: %s", color)
		}
	}
	if !strings.Contains(string(css), "prefers-color-scheme: dark") {
		t.Error("missing dark scheme")
	}
	icon, err := os.ReadFile("web/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	path := regexp.MustCompile(`<path[^>]+>`).Find(icon)
	body := siteRequest(siteTestHandler(siteTestConfig()), "GET", "/").Body.Bytes()
	if !bytes.Contains(body, path) {
		t.Error("icon differs")
	}
}

func siteExamples(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	body := siteRequest(siteTestHandler(siteTestConfig()), "GET", "/docs").Body.String()
	blocks := regexp.MustCompile(`(?s)<code data-example="([^"]+)">(.*?)</code>`).FindAllStringSubmatch(body, -1)
	out := map[string]json.RawMessage{}
	for _, block := range blocks {
		raw := json.RawMessage(html.UnescapeString(block[2]))
		if !json.Valid(raw) {
			t.Fatalf("invalid example %s: %s", block[1], raw)
		}
		if _, exists := out[block[1]]; exists {
			t.Fatalf("duplicate example %s", block[1])
		}
		out[block[1]] = raw
	}
	return out
}

func siteStrictExample(t *testing.T, raw []byte, dst any) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		t.Fatalf("example cannot decode into %T: %v: %s", dst, err, raw)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		t.Fatalf("trailing JSON: %v", err)
	}
}

func TestSiteExamples(t *testing.T) {
	examples := siteExamples(t)
	checked := map[string]bool{}
	example := func(name string) json.RawMessage {
		t.Helper()
		raw, ok := examples[name]
		if !ok {
			t.Fatalf("missing example %s", name)
		}
		checked[name] = true
		return raw
	}
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer = true
		o.Now = func() time.Time { return time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC) }
	})
	// Map-shaped responses have no named wire type. Compare their real handler output.
	compare := func(name string, w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		var want, got map[string]json.RawMessage
		siteStrictExample(t, example(name), &want)
		siteStrictExample(t, w.Body.Bytes(), &got)
		for key, raw := range want {
			var left, right any
			if err := json.Unmarshal(raw, &left); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(got[key], &right); err != nil {
				t.Fatalf("%s.%s: %v", name, key, err)
			}
			if !reflect.DeepEqual(left, right) {
				t.Fatalf("%s.%s: want %s, got %s", name, key, raw, got[key])
			}
		}
	}
	for _, tc := range []struct {
		name, path, token string
		status            int
	}{
		{"day-response", "/fuel/day", f.at, 200},
		{"snapshot-response", "/fuel/snapshot", f.at, 200},
		{"goals-response", "/fuel/goals", f.at, 200},
		{"buttons-response", "/fuel/buttons?limit=12", f.at, 200},
		{"workouts-response", "/fuel/workouts", f.at, 200},
		{"weights-response", "/fuel/weights?days=30", f.at, 200},
		{"export-error", "/fuel/export", f.read, 403},
		{"error-response", "/fuel/day", "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) { compare(tc.name, f.do("GET", tc.path, tc.token, nil), tc.status) })
	}
	var snap Snapshot
	siteStrictExample(t, example("snapshot-response"), &snap)
	ids := map[string]string{}
	for _, tc := range []struct {
		name, method, path string
		status             int
	}{
		{"token-request", "POST", "/fuel/tokens", 201},
		{"log-request", "POST", "/fuel/log", 200},
		{"goals-request", "PUT", "/fuel/goals", 200},
		{"workout-request", "POST", "/fuel/workouts", 200},
		{"weight-request", "POST", "/fuel/weights", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := example(tc.name)
			w := f.do(tc.method, tc.path, f.at, raw)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			switch tc.name {
			case "log-request":
				var out LogResponse
				siteStrictExample(t, w.Body.Bytes(), &out)
				ids["entry"] = out.EntryID
			case "workout-request":
				var in consumerWorkoutInput
				siteStrictExample(t, raw, &in)
				var out consumerWorkoutView
				siteStrictExample(t, w.Body.Bytes(), &out)
				ids["workout"] = out.ID
			case "weight-request":
				var out consumerWeightView
				siteStrictExample(t, w.Body.Bytes(), &out)
				ids["weight"] = out.ID
			case "goals-request":
				var in struct {
					Goals json.RawMessage `json:"goals"`
					Base  *string         `json:"base_revision"`
				}
				siteStrictExample(t, raw, &in)
				doc, err := goals.Decode(in.Goals)
				if err != nil {
					t.Fatal(err)
				}
				errs, _ := goals.Validate(doc)
				if len(errs) > 0 {
					t.Fatal(errs)
				}
				if len(doc.Metrics) != 1 || len(doc.Targets) != 2 || doc.Targets[0].Period != "day" || doc.Targets[1].Period != "week" {
					t.Fatal("goals must cover day, week and custom metric")
				}
				got := f.do("GET", "/fuel/goals", f.at, nil)
				var out struct {
					Goals    goals.Doc     `json:"goals"`
					Revision string        `json:"revision"`
					Warnings []goals.Issue `json:"warnings"`
				}
				siteStrictExample(t, got.Body.Bytes(), &out)
				if !reflect.DeepEqual(doc, out.Goals) || out.Revision == "" {
					t.Fatal("goals did not round trip")
				}
			}
		})
	}
	t.Run("entry-response", func(t *testing.T) {
		var out entryResponse
		raw := example("entry-response")
		siteStrictExample(t, raw, &out)
		examples["entry-response"] = bytes.ReplaceAll(raw, []byte("ENTRY_ID"), []byte(ids["entry"]))
		compare("entry-response", f.do("GET", "/fuel/entry/"+ids["entry"], f.at, nil), 200)
	})
	t.Run("photo-fields", func(t *testing.T) {
		var fields map[string]string
		siteStrictExample(t, example("photo-fields"), &fields)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for k, v := range fields {
			if err := mw.WriteField(k, v); err != nil {
				t.Fatal(err)
			}
		}
		part, err := mw.CreateFormFile("image", "meal.jpg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write(testJPEG(16, 16)); err != nil {
			t.Fatal(err)
		}
		if err = mw.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/fuel/log", &body)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Authorization", "Bearer "+f.at)
		w := httptest.NewRecorder()
		f.h.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var out LogResponse
		siteStrictExample(t, w.Body.Bytes(), &out)
		if len(out.PhotoIDs) != 1 {
			t.Fatal("photo was not stored")
		}
	})
	t.Run("button-request", func(t *testing.T) {
		w := f.do("GET", "/fuel/buttons", f.at, nil)
		var out struct {
			Pinned    []consumerButtonView        `json:"pinned"`
			Suggested []consumerButtonView        `json:"suggested"`
			Workouts  []consumerWorkoutButtonView `json:"workouts"`
		}
		siteStrictExample(t, w.Body.Bytes(), &out)
		if len(out.Suggested) == 0 {
			t.Fatal("no logged button")
		}
		w = f.do("PUT", "/fuel/buttons/"+out.Suggested[0].Key, f.at, example("button-request"))
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	for _, kind := range []string{"workout", "weight"} {
		t.Run("delete-"+kind, func(t *testing.T) {
			compare("delete-"+kind+"-response", f.do("DELETE", "/fuel/"+kind+"s/"+ids[kind], f.at, nil), 200)
		})
	}
	t.Run("export", func(t *testing.T) {
		w := f.do("GET", "/fuel/export", f.at, nil)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		db, photos := false, false
		for _, file := range archive.File {
			db = db || file.Name == "fuel.sqlite"
			photos = photos || strings.HasPrefix(file.Name, "photos/")
		}
		if !db || !photos {
			t.Fatal("export missing database or photos")
		}
	})
	for name := range examples {
		if !checked[name] {
			t.Errorf("untested page example %s", name)
		}
	}
}
