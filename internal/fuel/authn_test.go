package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// serviceRegistrations reads the mux registration itself. Dynamic patterns fail closed.
func serviceRegistrations(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "http.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Handler" {
			continue
		}
		ast.Inspect(fn, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				t.Fatal("unclassified dynamic mux registration")
			}
			pattern, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			patterns = append(patterns, pattern)
			return true
		})
	}
	if len(patterns) == 0 {
		t.Fatal("no mux registrations found")
	}
	sort.Strings(patterns)
	return patterns
}

func TestC6DisabledRoutesAndGate(t *testing.T) {
	patterns := serviceRegistrations(t)
	var legacy []string
	added := 0
	for _, pattern := range patterns {
		if pattern == "GET /fuel/account" {
			added++
		} else {
			legacy = append(legacy, pattern)
		}
	}
	if added != 1 {
		t.Fatal("legacy account route must be added exactly once")
	}
	sum := sha256.Sum256([]byte(strings.Join(legacy, "\n")))
	// This digest pins the route table at base commit 73ef5cc.
	const baseline = "73cb7fbeae33bd1d5fd8dbbffb36ba53eb63824b3cdff813cd09a72d9d9b8d26"
	if got := hex.EncodeToString(sum[:]); got != baseline {
		t.Fatalf("legacy route table changed: %s", got)
	}
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) {
				if explicit {
					o.AccountID = ""
					o.DisableRemote = false
					o.ModelSlots = nil
				}
			})
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
			for _, tc := range []struct {
				name, token string
				principal   bool
				want        int
			}{
				{"legacy bearer", testToken, false, 204}, {"principal cannot bypass", "", true, 401},
				{"wrong bearer", "bad", true, 401}, {"bearer plus principal", testToken, true, 204},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := httptest.NewRequest("GET", "/fuel/day", nil)
					if tc.token != "" {
						r.Header.Set("Authorization", "Bearer "+tc.token)
					}
					if tc.principal {
						r = r.WithContext(WithPrincipal(r.Context(), Principal{"ac_other", "tk_test", "full"}))
					}
					w := httptest.NewRecorder()
					h.svc.gate(next).ServeHTTP(w, r)
					if w.Code != tc.want {
						t.Fatalf("%d %s", w.Code, w.Body)
					}
				})
			}
		})
	}
}

func TestC6PrincipalGateAndScopes(t *testing.T) {
	h := newHarnessMode(t, true, func(o *Options) { o.AccountID = "ac_00000000000000000001"; o.DisableRemote = true })
	for _, tc := range []struct {
		method, path, account, scope, token string
		want                                int
	}{
		{"GET", "/fuel/day", h.svc.o.AccountID, "full", "", 204},
		{"GET", "/fuel/day", h.svc.o.AccountID, "read", "", 204},
		{"POST", "/fuel/preview", h.svc.o.AccountID, "read", "", 204},
		{"HEAD", "/fuel/day", h.svc.o.AccountID, "read", "", 403},
		{"POST", "/fuel/log", h.svc.o.AccountID, "read", "", 403},
		{"GET", "/fuel/tokens", h.svc.o.AccountID, "read", "", 403},
		{"GET", "/fuel/export", h.svc.o.AccountID, "read", "", 403},
		{"GET", "/fuel/day", "ac_other", "full", testToken, 401},
		{"GET", "/fuel/day", "", "", testToken, 401},
		{"GET", "/fuel/admin/store-status", "", "", testToken, 401},
		{"GET", "/fuel/day", h.svc.o.AccountID, "invalid", "", 401},
	} {
		t.Run(tc.method+tc.path+tc.scope+tc.account, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Authorization", "Bearer "+tc.token)
			r = r.WithContext(WithPrincipal(r.Context(), Principal{tc.account, "token-id", tc.scope}))
			w := httptest.NewRecorder()
			h.svc.gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
		})
	}
	if _, ok := PrincipalFromContext(context.Background()); ok {
		t.Fatal("empty principal accepted")
	}
}

func TestC6Config(t *testing.T) {
	base := "accounts_enabled = true\naccounts_root = \"/tmp/fuel\"\napple_audience = \"app.fuel\"\napple_team_id = \"TEAM\"\napple_key_id = \"KEY\"\napple_private_key = \"env:FUEL_TEST_KEY\"\n"
	t.Setenv("FUEL_TEST_KEY", "secret")
	for _, tc := range []struct {
		name, extra string
		bad         bool
	}{
		{"defaults", "", false}, {"all keys", "signup = \"invite\"\nquota_turns_day = 12\nquota_photo_turns_day = 8\nmodel_slots = 2\nservices_max_open = 5\nservice_idle = \"5m\"", false},
		{"relative root", "accounts_root = \"relative\"", true}, {"missing audience", "apple_audience = \"\"", true},
		{"missing team", "apple_team_id = \"\"", true}, {"missing key id", "apple_key_id = \"\"", true}, {"missing secret", "apple_private_key = \"env:MISSING_FUEL_TEST_KEY\"", true},
		{"signup", "signup = \"yes\"", true}, {"invite without file", "signup = \"invite\"", false},
		{"invite relative", "signup = \"invite\"\ninvite_codes_file = \"relative\"", true},
		{"negative quota", "quota_turns_day = -1", true}, {"negative photos", "quota_photo_turns_day = -1", true},
		{"unlimited", "quota_turns_day = 0\nquota_photo_turns_day = 0", false},
		{"slots zero", "model_slots = 0", true}, {"max zero", "services_max_open = 0", true},
		{"duration zero", "service_idle = \"0s\"", true}, {"duration invalid", "service_idle = \"no\"", true},
		{"integer type", "model_slots = \"4\"", true}, {"off ignores new validation", "accounts_enabled = false\naccounts_root = \"relative\"\nmodel_slots = 0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseDaemonConfig([]byte(base + tc.extra))
			if (err != nil) != tc.bad {
				t.Fatalf("config: %v", err)
			}
			if tc.name == "defaults" && (c.Signup != "closed" || c.QuotaTurnsDay != 60 || c.QuotaPhotoTurnsDay != 30 || c.ModelSlots != 4 || c.ServicesMaxOpen != 50 || c.ServiceIdle != "30m") {
				t.Fatalf("defaults: %+v", c)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("secret in error")
			}
		})
	}
	before := DefaultDaemonConfig()
	after, err := ParseDaemonConfig([]byte("accounts_enabled = false"))
	if err != nil {
		t.Fatal(err)
	}
	before.StorePath = after.StorePath
	if !reflect.DeepEqual(before, after) {
		t.Fatal("disabled config changed defaults")
	}
}

func TestC6PublicAddressLimiter(t *testing.T) {
	var limiter publicLimiter
	for _, tc := range []struct {
		addr        string
		count, want int
	}{{"192.0.2.1:1", 30, 30}, {"192.0.2.1:2", 2, 0}, {"192.0.2.2:1", 1, 1}} {
		allowed := 0
		for i := 0; i < tc.count; i++ {
			r := httptest.NewRequest("POST", "/fuel/account/apple", nil)
			r.RemoteAddr = tc.addr
			r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
			if limiter.allow(r) {
				allowed++
			}
		}
		if allowed != tc.want {
			t.Fatalf("%s allowed %d", tc.addr, allowed)
		}
	}
}

func TestC6TrustedProxyChain(t *testing.T) {
	for _, tc := range []struct {
		name, peer, forwarded, want string
		trusted                     []string
	}{
		{"untrusted peer", "192.0.2.1:10", "198.51.100.1", "192.0.2.1", nil},
		{"trusted address", "192.0.2.1:10", "198.51.100.1", "198.51.100.1", []string{"192.0.2.1"}},
		{"last untrusted", "192.0.2.1:10", "203.0.113.1, 198.51.100.1, 192.0.2.2", "198.51.100.1", []string{"192.0.2.0/24"}},
		{"malformed suffix", "192.0.2.1:10", "198.51.100.1, garbage", "192.0.2.1", []string{"192.0.2.1"}},
		{"IPv6", "[::1]:10", "2001:db8::2", "2001:db8::2", []string{"::1/128"}},
		{"empty header", "192.0.2.1:10", "", "192.0.2.1", []string{"192.0.2.1"}},
		{"all trusted", "192.0.2.1:10", "192.0.2.2, 192.0.2.3", "192.0.2.1", []string{"192.0.2.0/24"}},
		{"malformed through trusted hop", "192.0.2.1:10", "bad, 192.0.2.2", "192.0.2.1", []string{"192.0.2.0/24"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/fuel/account/apple", nil)
			r.RemoteAddr = tc.peer
			r.Header.Set("X-Forwarded-For", tc.forwarded)
			if got := proxyClientIP(r, tc.trusted); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		value string
		bad   bool
	}{
		{`[]`, false}, {`["192.0.2.1", "2001:db8::/32"]`, false}, {`["bad"]`, true}, {`null`, true}, {`"192.0.2.1"`, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			_, err := ParseDaemonConfig([]byte("trusted_proxies = " + tc.value))
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
		})
	}
}

func TestC6StaticDoesNotConsumeQuota(t *testing.T) {
	f := newAccountFixture(t)
	f.h.cfg.WebEnabled = true
	for _, path := range []string{"/fuel/web", "/fuel/web/", "/fuel/web/missing"} {
		for i := 0; i < 35; i++ {
			w := f.do("GET", path, "", nil)
			if w.Code == 429 {
				t.Fatal("static rate limited")
			}
		}
	}
	if len(f.h.public.peers) != 0 {
		t.Fatal("static requests consumed public rate limits")
	}
}

func TestC6LegacyStableIdentity(t *testing.T) {
	for _, mode := range []string{"off", "local"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) { o.StoreMode = mode })
			var id string
			for _, credential := range []struct {
				token  string
				status int
			}{{"", 401}, {"wrong", 401}, {testToken, 200}, {testToken, 200}} {
				r := httptest.NewRequest("GET", "/fuel/account", nil)
				r.Header.Set("Authorization", "Bearer "+credential.token)
				w := httptest.NewRecorder()
				h.svc.Handler().ServeHTTP(w, r)
				requireCode(t, w, credential.status)
				if w.Code != 200 {
					continue
				}
				var value map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil || len(value) != 1 {
					t.Fatal("legacy account response", err)
				}
				if id != "" && id != value["account_id"] {
					t.Fatal("identity changed")
				}
				id = value["account_id"]
			}
			onDisk, err := EnsureAccountID(h.svc.o.StateDir)
			if err != nil || onDisk != id {
				t.Fatal("identity not persisted", err)
			}
		})
	}
}
