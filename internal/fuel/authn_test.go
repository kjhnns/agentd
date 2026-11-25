package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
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
	f := newAccountFixture(t)
	svc, release := f.service(t, f.b.ID)
	defer release()
	h := struct{ svc *Service }{svc}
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
			lease, err := f.h.lifecycle.Begin(r.Context(), f.b.ID, f.bid)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			p := Principal{tc.account, "token-id", tc.scope}
			ctx := context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease: lease, lifecycle: f.h.lifecycle, principal: Principal{f.b.ID, f.bid, "full"}})
			r = r.WithContext(ctx)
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

func accountDisabledRoute(pattern string) bool {
	switch pattern {
	case "POST /fuel/spreads", "POST /fuel/recalibration/revert", "POST /fuel/calibration/run", "POST /fuel/calibration/accept",
		"POST /fuel/steps", "POST /fuel/record", "POST /fuel/record/void", "GET /fuel/record/{id}", "GET /fuel/records":
		return true
	}
	return false
}

func TestC6TokenlessLeases(t *testing.T) {
	for _, kind := range []string{"owner", "telegram", "app", "", "api"} {
		for _, transition := range []string{"none", "disable", "disable-enable", "delete"} {
			t.Run(kind+"/"+transition, func(t *testing.T) {
				f := newAccountFixture(t)
				state, err := f.h.lifecycle.State(context.Background(), f.b.ID)
				if err != nil {
					t.Fatal(err)
				}
				lease, err := f.h.lifecycle.BeginPrincipal(context.Background(), f.b.ID, kind, state.Generation)
				if kind != "owner" && kind != "telegram" {
					if err == nil {
						lease.Done()
						t.Fatal("untrusted principal accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Done()
				transitionDone := make(chan error, 1)
				if transition != "none" {
					go func() {
						if transition == "delete" {
							_, err := f.h.lifecycle.Delete(context.Background(), f.b.ID)
							transitionDone <- err
						} else {
							transitionDone <- f.h.lifecycle.Disable(context.Background(), f.b.ID)
						}
					}()
					select {
					case <-lease.Context().Done():
					case <-time.After(time.Second):
						t.Fatal("transition did not cancel lease")
					}
				}
				wrote := false
				err = lease.Commit(func(context.Context) error { wrote = true; return nil })
				if (err == nil) != (transition == "none") || wrote != (transition == "none") {
					t.Fatalf("commit: %v, wrote=%v", err, wrote)
				}
				if transition != "none" {
					if err := <-transitionDone; err != nil {
						t.Fatal(err)
					}
					if transition == "disable-enable" {
						if err := f.h.lifecycle.Enable(context.Background(), f.b.ID); err != nil {
							t.Fatal(err)
						}
					}
					late, err := f.h.lifecycle.BeginPrincipal(context.Background(), f.b.ID, kind, state.Generation)
					if err == nil {
						late.Done()
						t.Fatal("old generation admitted")
					}
				}
			})
		}
	}
}

func TestC6AccountProfileRouteTable(t *testing.T) {
	// Telegram goals use POST /fuel/log and the existing goals save path.
	// The bot command adapter registers no additional HTTP route.
	f := newAccountFixture(t, func(o *Options) {
		o.Consumer = true
		o.Recal.Enabled = true
		o.Chat.Backend = "agent"
		o.Question.Backend = "agent"
		o.Web.Enabled = true
	})
	svc, release := f.service(t, f.b.ID)
	defer release()
	if svc.recal != nil || svc.web != nil || svc.recalOn() || svc.chatAgentOn() || svc.questionAgentOn() {
		t.Fatal("owner subsystem enabled")
	}
	if svc.local.remote != nil || svc.local.export {
		t.Fatal("remote writer enabled")
	}
	var got []string
	for _, pattern := range serviceRegistrations(t) {
		if accountDisabledRoute(pattern) {
			method, path, _ := strings.Cut(pattern, " ")
			t.Run(pattern, func(t *testing.T) {
				requireCode(t, f.do(method, strings.ReplaceAll(path, "{id}", "missing"), f.bt, map[string]any{}), 404)
			})
			continue
		}
		if pattern != "GET /fuel/account" {
			got = append(got, pattern)
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), "consumer_routes.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			t.Fatal("dynamic consumer route")
		}
		pattern, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, pattern)
		return true
	})
	want := strings.Split(strings.TrimSpace(`
/fuel/
GET /fuel/spreads
GET /fuel/spread/{id}
POST /fuel/spread/{id}/tap
POST /fuel/spread/{id}/apply
POST /fuel/log
POST /fuel/undo
POST /fuel/fraction
POST /fuel/fix
GET /fuel/entry/{id}
GET /fuel/feed
GET /fuel/photo/{id}
GET /fuel/snapshot
GET /fuel/gauges.png
GET /fuel/recent
GET /fuel/frequent
POST /fuel/relog
GET /fuel/day
GET /fuel/admin/store-status
GET /fuel/week
POST /fuel/items
POST /fuel/move
POST /fuel/preview
POST /fuel/turn/{turn_id}/revert
GET /fuel/goals
PUT /fuel/goals
DELETE /fuel/goals
GET /fuel/buttons
PUT /fuel/buttons/{key}
POST /fuel/buttons/{key}/log
POST /fuel/workout-buttons
DELETE /fuel/workout-buttons/{id}
POST /fuel/workouts
GET /fuel/workouts
DELETE /fuel/workouts/{id}
POST /fuel/weights
GET /fuel/weights
DELETE /fuel/weights/{id}`), "\n")
	sort.Strings(want)
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("route table:\n%v\nwant:\n%v", got, want)
	}
	for _, path := range []string{"recal.jsonl", "calibration.json", "steps.json", "coach-events.jsonl", "web-sessions.json"} {
		if _, err := os.Stat(filepath.Join(svc.o.StateDir, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owner file %s: %v", path, err)
		}
	}
}

func TestC6AccountPendingRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, chat, state, want string
	}{
		{"question", "", agentPending, agentFallback},
		{"chat", chatAgent, agentPending, agentFailed},
		{"finished question", "", agentDone, agentDone},
		{"finished chat", chatAgent, agentDone, agentDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountFixture(t)
			svc, release := f.service(t, f.b.ID)
			defer release()
			entry := Entry{ID: "en_recovery", Chat: tc.chat, Agent: tc.state, CreatedAt: svc.o.Now()}
			f.ownerWrite(t, svc, func() error {
				return svc.journal.Append(journalRec{T: "txn", Entry: &entry})
			})
			f.ownerWrite(t, svc, func() error {
				svc.materializeFeed(context.Background(), 0)
				return nil
			})
			got, ok := svc.journal.Entry(entry.ID)
			if !ok || got.Agent != tc.want {
				t.Fatalf("recovered state %q, want %q", got.Agent, tc.want)
			}
			if !svc.feed.HasKey("u:" + entry.ID) {
				t.Fatal("recovery did not materialize the feed")
			}
		})
	}
}

func TestC6StoreWriterGuards(t *testing.T) {
	for _, name := range []string{"journal", "journal-context", "idem", "idem-final", "feed", "photo", "photo-index", "photo-remove", "photo-prune", "consumer"} {
		t.Run(name, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
			svc, release := f.service(t, f.b.ID)
			defer release()
			var photo string
			f.ownerWrite(t, svc, func() error { var err error; photo, err = svc.photos.save([]byte("private")); return err })
			before := accountDataSnapshot(t, svc)
			write := func() error {
				switch name {
				case "journal":
					return svc.journal.Append(journalRec{T: "txn", Entry: &Entry{ID: "en_guard"}})
				case "journal-context":
					return svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Entry: &Entry{ID: "en_guard"}})
				case "idem":
					return svc.idem.Put(idemRec{ClientID: "guard-idem-0001"})
				case "idem-final":
					_, ok := svc.idem.PutIfNoResponse(idemRec{ClientID: "guard-idem-0001"})
					if !ok {
						return accounts.ErrUnauthorized
					}
					return nil
				case "feed":
					_, err := svc.feed.Append(FeedItem{Key: "guard-feed"})
					return err
				case "photo":
					_, err := svc.photos.save([]byte("new"))
					return err
				case "photo-index":
					return svc.photos.appendIdx(photoMeta{ID: "ph_new"})
				case "photo-remove":
					svc.photos.remove([]string{photo})
					return nil
				case "photo-prune":
					svc.photos.prune(-time.Hour)
					return nil
				case "consumer":
					return svc.consumerWrite(context.Background(), func() error { return svc.local.db.SetLocalMeta(context.Background(), "guard-key", "value") })
				}
				panic("unlisted writer")
			}
			err := write()
			if name != "photo-remove" && name != "photo-prune" && err == nil {
				t.Fatal("writer accepted no guard")
			}
			if after := accountDataSnapshot(t, svc); before != after {
				t.Fatal("unguarded write changed account")
			}
			f.ownerWrite(t, svc, write)
			if after := accountDataSnapshot(t, svc); before == after {
				t.Fatal("guarded control wrote nothing")
			}
		})
	}
}

// Inventory every exported SQL entry point, including the unreachable writers.
// A new entry point must be classified before account startup can be approved.
func TestC6SQLWriterInventory(t *testing.T) {
	classes := map[string]string{}
	for class, names := range map[string]string{
		"account phase":                  "CommitLocal SetLocalMeta RegisterMetric UpsertButton UpsertWorkoutButton UpsertWorkout UpsertWeight DeleteWorkoutButton DeleteWorkout DeleteWeight ConsumerTransact",
		"consumer transaction":           "ConsumerTransaction.SetLocalMeta ConsumerTransaction.RegisterMetric ConsumerTransaction.UpsertWorkout ConsumerTransaction.UpsertWeight",
		"consumer transaction read":      "ConsumerTransaction.LocalMeta ConsumerTransaction.ListMetricDefinitions ConsumerTransaction.ListWorkoutButtons",
		"startup owner":                  "Close",
		"export commit guard":            "Backup",
		"disabled remote or shadow":      "ImportLocal BeginLocalExport UncertainLocalExport RejectLocalExport ConflictLocalExport FailLocalExport AckLocalExport RecordExportAttempt InsertRowWithOutbox UpsertImportedRow MarkExportDone PutIdem RemoveUnconfirmedShadowRow PutShadowRow MirrorLegacy NoteShadowWrite Import",
		"protocol commit guard":          "AdmitTurn CommitTurn FailTurn CompleteTurnProjection",
		"not wired into account profile": "CreatePlan ConsumePlan DeleteButton",
		"read":                           "GetTurn ListAcceptedTurns GetTurnReceipt PendingTurnProjections ListButtons ListWorkoutButtons ListWorkouts WorkoutsOfDate ListWeights NewestWeight PendingExports ListMetricDefinitions ListRows GetIdem LocalEvents LocalValues LocalMeta LocalExports LocalExportMayRetry LocalStatus Status RowCounts GetPlan ListPlans SelectPlan LoggedUses IntegrityCheck HasLoggedButtonKey",
	} {
		for _, name := range strings.Fields(names) {
			classes[name] = class
		}
	}
	paths, err := filepath.Glob("sqlstore/*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() {
				continue
			}
			recv, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			typ, ok := recv.X.(*ast.Ident)
			if !ok || (typ.Name != "Store" && typ.Name != "ConsumerTransaction") {
				continue
			}
			name := fn.Name.Name
			if typ.Name == "ConsumerTransaction" {
				name = typ.Name + "." + name
			}
			if classes[name] == "" {
				t.Errorf("unlisted SQL entry point %s in %s", name, path)
			}
			seen[name] = true
		}
	}
	for name := range classes {
		if !seen[name] {
			t.Errorf("stale writer inventory entry %s", name)
		}
	}
}

func consumerRegistrations(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "consumer_routes.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			t.Fatal("dynamic consumer route")
		}
		pattern, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatal(err)
		}
		patterns = append(patterns, pattern)
		return true
	})
	sort.Strings(patterns)
	return patterns
}

func TestC6SQLWriterCallSites(t *testing.T) {
	allowed := map[string]string{
		// Both ingress adapters retain the account job lease and quota admission.
		"RunProtocolTurn": "runHTTPProtocol telegramSaveGoals",
		// execute clears goals mode under withLink after a committed save receipt.
		"FinishTelegramGoals": "execute",
		"Backup":              "export protocolSnapshot",
		// The goal safety record is written only through protocolWriteGoalSafety, whose callers hold the account write guard (rememberGoalSafety in e.guarded; protocolEnsureGoalSafety and the weights route inside guarded write routes). protocolReadGoalSafety never writes.
		// The goals turn functions and the client offset write of Execute and executeGoals run inside the executor guard (e.guarded), which is the account write guard.
		"ConsumerTransact": "consumerPutGoals consumerDeleteGoals consumerPostWorkout consumerPostWeight applyGoalsReceipt rememberGoalSafety rememberGoalDocument protocolEnsureGoalSafetyStore",
		"CommitLocal":      "initLocal projectProtocolFailure goalsTurnResponse", // projectProtocolFailure commits inside the executor guard
		// Safety facts and calendar offsets use the account write guard.
		"SetLocalMeta":   "initLocal importOnce localSync consumerRemember consumerWriteGoals consumerDeleteGoals goalContext applyGoalsReceipt rememberGoalSafety protocolRememberOffset protocolWriteGoalSafety",
		"RegisterMetric": "consumerWriteGoals", "UpsertButton": "consumerPutButton",
		"UpsertWorkoutButton": "consumerPostWorkoutButton", "UpsertWorkout": "consumerPostWorkout",
		"UpsertWeight": "consumerPostWeight", "DeleteWorkoutButton": "consumerDeleteWorkoutButton",
		"DeleteWorkout": "consumerDeleteWorkout", "DeleteWeight": "consumerDeleteWeight",
	}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				callers, tracked := allowed[sel.Sel.Name]
				if !tracked {
					return true
				}
				for _, caller := range strings.Fields(callers) {
					if caller == fn.Name.Name {
						return true
					}
				}
				t.Errorf("unreviewed SQL writer call: %s calls %s in %s", fn.Name, sel.Sel, path)
				return true
			})
		}
	}
}

func TestC6FileWriterCallSites(t *testing.T) {
	// Every caller either runs in an account phase or belongs to the disabled owner profile.
	allowed := map[string]string{
		"feed.Append":          "projectProtocolFailure appendEntryFeed appendMutationFeed appendUserFeed failureNotice recalCoachLine",
		"idem.Put":             "projectProtocolFailure applySpread chatAccept finishCorrect finishMoveEntry finishUndoEntry handleItems handleLog handleMutation handleRelog handleButtonLog",
		"idem.PutIfNoResponse": "storeFinalOnce",
		"journal.Append":       "Start chatFinish chatSweep compensate failOp markDone postOp questionFinish questionSweep reconcileOp repairMoves",
		"journal.AppendCtx":    "projectProtocolFailure applySpread chatAccept finishCorrect finishMoveEntry finishUndoEntry handleItems handleLog handleMutation handleRelog handleButtonLog handleSpreadCreate recalApplyItem turnItems turnMove turnRelog",
		"photos.save":          "chatAccept handleLog runHTTPProtocol", "photos.remove": "chatAccept handleLog runHTTPProtocol", "photos.prune": "Start loop withAccountWrites",
		"photos.appendIdx": "",
	}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				store, ok := sel.X.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				key := store.Sel.Name + "." + sel.Sel.Name
				callers, tracked := allowed[key]
				if !tracked {
					return true
				}
				for _, caller := range strings.Fields(callers) {
					if caller == fn.Name.Name {
						return true
					}
				}
				t.Errorf("unreviewed writer call: %s calls %s in %s", fn.Name, key, path)
				return true
			})
		}
	}
}

func TestC6OwnerContextCannotOutliveCommit(t *testing.T) {
	f := newAccountFixture(t)
	var expired context.Context
	err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.b.ID, func(ctx context.Context) error { expired = ctx; return nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{context.Background(), expired} {
		wrote := false
		if err := AccountCommit(ctx, func(context.Context) error { wrote = true; return nil }); err == nil || wrote {
			t.Fatal("expired or absent owner guard accepted")
		}
		_, err := New(Options{AccountID: f.b.ID, StartupContext: ctx})
		if !errors.Is(err, accounts.ErrUnauthorized) {
			t.Fatal("unguarded initialization", err)
		}
	}
	for _, kind := range []string{"owner", "telegram"} {
		if lease, err := f.h.lifecycle.Begin(context.Background(), f.b.ID, "principal:"+kind); err == nil {
			lease.Done()
			t.Fatal("token API accepted principal sentinel")
		}
	}
	if lease, err := f.h.lifecycle.BeginPrincipal(context.Background(), f.b.ID, "telegram", 0); err == nil {
		lease.Done()
		t.Fatal("Telegram accepted without stored generation")
	}
}

func TestC6LocalWriterInventory(t *testing.T) {
	inventory := map[string]string{
		"Journal":    "apply write Append AppendCtx Ident Close Entry Item Op ItemOps Revision NonTerminal DoneRowsFor Entries Ops FailedEntries anyFailedOriginalLocked PairUndo OriginalFailed Fraction Fractions Spread Spreads",
		"Idem":       "Get Put PutIfNoResponse Close",
		"Feed":       "index Append Page HasKey HasEntry HasNotice Close",
		"photoStore": "save appendIdx path prune remove",
	}
	guarded := map[string]bool{"Journal.AppendCtx": true, "Idem.Put": true, "Idem.PutIfNoResponse": true, "Feed.Append": true,
		"photoStore.save": true, "photoStore.appendIdx": true, "photoStore.prune": true, "photoStore.remove": true}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			ptr, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			typ, ok := ptr.X.(*ast.Ident)
			if !ok {
				continue
			}
			methods, tracked := inventory[typ.Name]
			if !tracked {
				continue
			}
			found := false
			for _, name := range strings.Fields(methods) {
				found = found || name == fn.Name.Name
			}
			if !found {
				t.Errorf("unlisted local store entry point %s.%s", typ.Name, fn.Name)
			}
			if guarded[typ.Name+"."+fn.Name.Name] {
				hasGuard := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if ok && sel.Sel.Name == "guard" {
						hasGuard = true
					}
					return true
				})
				if !hasGuard {
					t.Errorf("writer lost its guard: %s.%s", typ.Name, fn.Name)
				}
			}
		}
	}
}

func TestC6ForwardedHeaderLines(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{"203.0.113.123", "198.51.100.9"}, "198.51.100.9"},
		{[]string{"203.0.113.123", "198.51.100.9, 192.0.2.2"}, "198.51.100.9"},
		{[]string{"203.0.113.123", "invalid"}, "192.0.2.1"},
	} {
		t.Run(strings.Join(tc.lines, "/"), func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", nil)
			r.RemoteAddr = "192.0.2.1:1234"
			for _, line := range tc.lines {
				r.Header.Add("X-Forwarded-For", line)
			}
			if got := proxyClientIP(r, []string{"192.0.2.0/24"}); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestC6TelegramCommitBarrier(t *testing.T) {
	for _, mode := range []string{"http", "valid", "stale", "missing-check"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			err := AccountOwnerCommit(context.Background(), f.h.lifecycle, f.b.ID, func(ctx context.Context) error {
				request := ctx.Value(accountLeaseKey{}).(*requestLease)
				if mode != "http" {
					p := TelegramPrincipal{AccountID: f.b.ID, Kind: ViaTelegram, Scope: accounts.ScopeFull, UserID: 12, Generation: request.lease.Generation()}
					ctx = context.WithValue(ctx, telegramPrincipalKey{}, p)
				}
				if mode != "missing-check" {
					ctx = context.WithValue(ctx, telegramLinkCheckKey{}, func(context.Context) error {
						if mode == "stale" {
							return accounts.ErrUnauthorized
						}
						return nil
					})
				}
				called := false
				err := withinAccountCommit(ctx, request, func(context.Context) error { called = true; return nil })
				want := mode == "http" || mode == "valid"
				if called != want || (err == nil) != want {
					t.Fatalf("called=%v err=%v", called, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestC6TelegramLinksAdapter(t *testing.T) {
	for _, mode := range []string{"linked", "unlinked", "disabled", "missing-transaction"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			ctx := context.Background()
			if mode == "missing-transaction" {
				if _, err := f.h.TelegramLinks(); err != nil {
					t.Fatal(err)
				}
				adapter := &accountTelegramLinks{lifecycle: f.h.lifecycle}
				if _, err := adapter.ExecuteTelegramCommand(ctx, TelegramCommand{}); !errors.Is(err, ErrTelegramLinkTransactions) {
					t.Fatal(err)
				}
				return
			}
			code, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.RedeemTelegramCode(ctx, code, 12); err != nil {
				t.Fatal(err)
			}
			if mode == "unlinked" {
				if err := f.store.UnlinkTelegram(ctx, f.b.ID, 12); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "disabled" {
				if err := f.h.lifecycle.Disable(ctx, f.b.ID); err != nil {
					t.Fatal(err)
				}
			}
			adapter := &accountTelegramLinks{lifecycle: f.h.lifecycle}
			link, err := adapter.ResolveTelegramLink(ctx, 12)
			if mode == "linked" {
				if err != nil || link.AccountID != f.b.ID || link.Version == "" {
					t.Fatal(link, err)
				}
			} else if !errors.Is(err, accounts.ErrUnauthorized) {
				t.Fatal(link, err)
			}
		})
	}
}

func TestC6LegacyStartupSkipsProtocolEntries(t *testing.T) {
	for _, chat := range []string{"", protocolChat} {
		t.Run("chat="+chat, func(t *testing.T) {
			h := newLocalHarness(t)
			now := h.clk.Now()
			entry := Entry{ID: "startup-entry", ClientID: "startup-client-001", Date: now.Format("2006-01-02"), EatenAt: now, CreatedAt: now, Intent: "question", UserText: "meal plan", ModelText: "Plan saved.", Chat: chat, ReqHash: "hash"}
			if err := h.svc.journal.Append(journalRec{T: "txn", At: now, Entry: &entry}); err != nil {
				t.Fatal(err)
			}
			h.restart()
			h.svc.Stop()
			record, _ := h.svc.lookupIdem(entry.ClientID)
			final := len(record.Response) != 0
			if final != (chat == "") {
				t.Fatalf("chat=%q finalized=%v", chat, final)
			}
			if h.svc.feed.HasKey("r:"+entry.ID) != (chat == "") {
				t.Fatal("unexpected legacy reply")
			}
		})
	}
}

// Export creates the backup and archive under the same account commit.
func TestC6ExportFileWriterInventory(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "account_routes.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var export *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "export" {
			export = fn
		}
	}
	if export == nil {
		t.Fatal("missing export")
	}
	var guard *ast.FuncLit
	ast.Inspect(export, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := call.Fun.(*ast.Ident)
		if ok && fn.Name == "AccountCommit" {
			guard, _ = call.Args[1].(*ast.FuncLit)
		}
		return true
	})
	if guard == nil {
		t.Fatal("export has no commit guard")
	}
	writers := map[string]bool{"MkdirTemp": false, "CreateTemp": false, "Backup": false, "NewWriter": false, "zipAccountFile": false}
	ast.Inspect(export, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			name = fn.Sel.Name
		}
		if _, tracked := writers[name]; tracked {
			if call.Pos() < guard.Pos() || call.End() > guard.End() {
				t.Errorf("export writer %s outside commit", name)
			}
			writers[name] = true
		}
		return true
	})
	for name, seen := range writers {
		if !seen {
			t.Errorf("stale export writer inventory %s", name)
		}
	}
}

func TestC6TelegramCommandReceipts(t *testing.T) {
	for _, mode := range []string{"start", "replay", "unlink", "stale"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			ctx := context.Background()
			links, err := f.h.TelegramLinks()
			if err != nil {
				t.Fatal(err)
			}
			code, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
			if err != nil {
				t.Fatal(err)
			}
			start := TelegramCommand{UpdateID: 1, UserID: 12, Name: "start", Code: code}
			result, err := links.ExecuteTelegramCommand(ctx, start)
			if err != nil || result != "linked" {
				t.Fatal(result, err)
			}
			old, err := links.ResolveTelegramLink(ctx, 12)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "replay" {
				start.Code = "expired-code"
				result, err = links.ExecuteTelegramCommand(ctx, start)
				if err != nil || result != "linked" {
					t.Fatal(result, err)
				}
			}
			if mode == "stale" {
				next, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := links.ExecuteTelegramCommand(ctx, TelegramCommand{UpdateID: 2, UserID: 12, Name: "start", Code: next}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "unlink" || mode == "stale" {
				result, err = links.ExecuteTelegramCommand(ctx, TelegramCommand{UpdateID: 3, UserID: 12, Name: "unlink", Link: old})
				want := "unlinked"
				if mode == "stale" {
					want = "stale"
				}
				if err != nil || result != want {
					t.Fatal(result, err)
				}
			}
			_, err = links.ResolveTelegramLink(ctx, 12)
			if (err == nil) != (mode != "unlink") {
				t.Fatal(err)
			}
		})
	}
}
