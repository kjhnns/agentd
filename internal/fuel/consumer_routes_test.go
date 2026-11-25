package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

func newConsumerHarness(t *testing.T, mut ...func(*Options)) *harness {
	t.Helper()
	return newLocalHarness(t, append([]func(*Options){func(o *Options) { o.Consumer = true }}, mut...)...)
}
func c7Request(t *testing.T, h *harness, method, path, raw string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := h.do(method, path, strings.NewReader(raw), "application/json")
	if r.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, r.Code, status, r.Body)
	}
	if status == 422 {
		var body struct {
			Error struct {
				Code      string        `json:"code"`
				Retryable bool          `json:"retryable"`
				Issues    []goals.Issue `json:"issues"`
			} `json:"error"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil || body.Error.Code == "" || len(body.Error.Issues) == 0 || body.Error.Retryable {
			t.Fatalf("missing validation issues: %s", r.Body)
		}
	}
	return r
}

var c7Routes = []struct{ method, path, body string }{
	{"GET", "/fuel/goals", ""},
	{"PUT", "/fuel/goals", `{"goals":{"schema":"fuel.goals/1"},"base_revision":null}`},
	{"DELETE", "/fuel/goals", `{"base_revision":null}`},
	{"GET", "/fuel/buttons", ""},
	{"PUT", "/fuel/buttons/test", `{"pin_rank":1}`},
	{"POST", "/fuel/buttons/test/log", `{"client_id":"button-log-test"}`},
	{"POST", "/fuel/workout-buttons", `{"label":"Run","kcal":300,"minutes":30}`},
	{"DELETE", "/fuel/workout-buttons/missing", ""},
	{"POST", "/fuel/workouts", `{"client_id":"w1","label":"Run","kcal":300,"minutes":30}`},
	{"GET", "/fuel/workouts", ""},
	{"DELETE", "/fuel/workouts/missing", ""},
	{"POST", "/fuel/weights", `{"client_id":"kg1","kg":80}`},
	{"GET", "/fuel/weights", ""},
	{"DELETE", "/fuel/weights/missing", ""},
}

func TestC7RouteTableDisabled(t *testing.T) {
	h := newLocalHarness(t)
	for _, route := range c7Routes {
		t.Run(route.method+route.path, func(t *testing.T) { c7Request(t, h, route.method, route.path, route.body, 404) })
	}
	mux := http.NewServeMux()
	h.svc.registerConsumerRoutes(mux)
	for _, route := range c7Routes {
		_, pattern := mux.Handler(httptest.NewRequest(route.method, route.path, nil))
		if pattern != "" {
			t.Fatalf("disabled registration: %s", pattern)
		}
	}
	db, err := sql.Open("sqlite", h.svc.o.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 6 {
		t.Fatalf("disabled consumer migrated schema to %d", version)
	}
	// The consumer-only file fallback must never appear.
	if _, err := os.Stat(h.opts.StateDir + "/goals.json"); !os.IsNotExist(err) {
		t.Fatal("unexpected goals file")
	}
}

func TestC7RouteAuthorizationAndSize(t *testing.T) {
	legacy := newConsumerHarness(t)
	account := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Commit = AccountCommit })
	for _, route := range c7Routes {
		t.Run(route.method+route.path, func(t *testing.T) {
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			rec := httptest.NewRecorder()
			legacy.h.ServeHTTP(rec, req)
			if rec.Code != 401 {
				t.Fatalf("unauthenticated: %d %s", rec.Code, rec.Body)
			}
			rec = account.do(route.method, route.path, account.read, json.RawMessage(route.body))
			expected := 403
			if route.method == "GET" {
				expected = 200
			}
			if rec.Code != expected {
				t.Fatalf("read scope: %d %s", rec.Code, rec.Body)
			}
			c7Request(t, legacy, route.method, route.path, strings.Repeat(" ", 64*1024+1), 413)
		})
	}
	// A full account principal can create account data through the same gate.
	rec := account.do("POST", "/fuel/weights", account.bt, json.RawMessage(`{"client_id":"full","kg":80}`))
	if rec.Code != 200 {
		t.Fatalf("full scope: %d %s", rec.Code, rec.Body)
	}
}

func TestC7ValidationTable(t *testing.T) {
	h := newConsumerHarness(t)
	cases := []struct{ method, path, body string }{
		{"PUT", "/fuel/goals", `{"goals":{"schema":"wrong"},"base_revision":null}`},
		{"PUT", "/fuel/goals", `{"goals":{"schema":"fuel.goals/1","extra":1},"base_revision":null}`},
		{"PUT", "/fuel/goals", `{"goals":null,"base_revision":null}`},
		{"PUT", "/fuel/goals", `{"goals":{"schema":"fuel.goals/1"}}`},
		{"DELETE", "/fuel/goals", `{"base_revision":5}`},
		{"DELETE", "/fuel/goals", `{}`},
		{"PUT", "/fuel/buttons/key", `{"scale":0}`},
		{"PUT", "/fuel/buttons/key", `{"scale":-1}`},
		{"PUT", "/fuel/buttons/key", `{"scale":1e999}`},
		{"PUT", "/fuel/buttons/key", `{"pin_rank":-1}`},
		{"PUT", "/fuel/buttons/key", `{"pin_rank":1.5}`},
		{"PUT", "/fuel/buttons/key", `{"hidden":"yes"}`},
		{"PUT", "/fuel/buttons/key", `{"label":1}`},
		{"POST", "/fuel/workout-buttons", `{"label":" ","kcal":1,"minutes":1}`},
		{"POST", "/fuel/workout-buttons", `{"label":"Run","minutes":1}`},
		{"POST", "/fuel/workout-buttons", `{"label":"Run","kcal":1}`},
		{"POST", "/fuel/workout-buttons", `{"label":"Run","kcal":-1,"minutes":1}`},
		{"POST", "/fuel/workout-buttons", `{"label":"Run","kcal":1,"minutes":-1}`},
		{"POST", "/fuel/workouts", `{"label":"Run","kcal":1,"minutes":1}`},
		{"POST", "/fuel/workouts", `{"client_id":"x","date":"2026-02-30","label":"Run","kcal":1,"minutes":1}`},
		{"POST", "/fuel/workouts", `{"client_id":"x","label":"Run","kcal":1,"minutes":1,"source":"other"}`},
		{"POST", "/fuel/workouts", `{"client_id":"x","label":"Run","kcal":1,"minutes":1,"source_id":" "}`},
		{"POST", "/fuel/weights", `{"kg":80}`},
		{"POST", "/fuel/weights", `{"client_id":"x"}`},
		{"POST", "/fuel/weights", `{"client_id":"x","kg":0}`},
		{"POST", "/fuel/weights", `{"client_id":"x","kg":-1}`},
		{"POST", "/fuel/weights", `{"client_id":"x","kg":80,"source":"other"}`},
		{"POST", "/fuel/weights", `{"client_id":"x","kg":80,"source_id":""}`},
		{"POST", "/fuel/weights", `{"client_id":"x","kg":80,"date":"2026-1-01"}`},
	}
	for _, path := range []string{"/fuel/buttons?limit=0", "/fuel/buttons?limit=41", "/fuel/buttons?limit=x", "/fuel/buttons?limit=1&limit=2", "/fuel/weights?days=0", "/fuel/weights?days=401", "/fuel/weights?days=x", "/fuel/workouts?date=invalid"} {
		cases = append(cases, struct{ method, path, body string }{"GET", path, ""})
	}
	for _, path := range []string{"/fuel/workouts/id", "/fuel/weights/id", "/fuel/workout-buttons/id"} {
		for _, body := range []string{`null`, `{`, `{"unknown":1}`} {
			cases = append(cases, struct{ method, path, body string }{"DELETE", path, body})
		}
	}
	for _, body := range []string{`null`, `[]`, `{`, `{} {}`, `{"unknown":1}`, `{"kg":80,"kg":81}`, `{"Kg":80}`, `{"client_id":4,"kg":80}`} {
		cases = append(cases, struct{ method, path, body string }{"POST", "/fuel/weights", body})
	}
	for _, tc := range cases {
		t.Run(tc.method+tc.path+tc.body, func(t *testing.T) { c7Request(t, h, tc.method, tc.path, tc.body, 422) })
	}
}

func TestC7ConcurrentGoalRevision(t *testing.T) {
	h := newConsumerHarness(t)
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := h.do("PUT", "/fuel/goals", strings.NewReader(`{"goals":{"schema":"fuel.goals/1"},"base_revision":null}`), "application/json")
			results <- rec.Code
		}()
	}
	wg.Wait()
	close(results)
	codes := map[int]int{}
	for code := range results {
		codes[code]++
	}
	if codes[200] != 1 || codes[409] != 1 {
		t.Fatalf("concurrent results: %v", codes)
	}
}

func TestC7BodyBoundary(t *testing.T) {
	h := newConsumerHarness(t)
	base := []byte(`{"client_id":"boundary","kg":80}`)
	for _, extra := range []int{0, 1} {
		raw := append(append([]byte{}, base...), bytes.Repeat([]byte(" "), 64*1024-len(base)+extra)...)
		want := 200
		if extra > 0 {
			want = 413
		}
		c7Request(t, h, "POST", "/fuel/weights", string(raw), want)
	}
	// Cancellation must prevent the store operation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("POST", "/fuel/weights", strings.NewReader(`{"client_id":"cancelled","kg":80}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("cancelled: %d %s", rec.Code, rec.Body)
	}
}

func TestC7AccountStoreIsolation(t *testing.T) {
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Commit = AccountCommit })
	a, b := f.at, f.bt
	request := func(token, method, path, raw string) *httptest.ResponseRecorder {
		t.Helper()
		rec := f.do(method, path, token, json.RawMessage(raw))
		if rec.Code != 200 {
			t.Fatalf("account request %s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return rec
	}
	for _, tc := range []struct{ path, body, list string }{
		{"/fuel/workouts", `{"client_id":"same","label":"Run","kcal":1,"minutes":1}`, "workouts"},
		{"/fuel/weights", `{"client_id":"same","kg":80}`, "weights"},
		{"/fuel/workout-buttons", `{"label":"Run","kcal":1,"minutes":1}`, "workouts"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			first := decode[map[string]any](t, request(a, "POST", tc.path, tc.body))
			second := decode[map[string]any](t, request(b, "POST", tc.path, tc.body))
			// A successful own-object delete in B cannot alter A's same client identity.
			request(b, "DELETE", tc.path+"/"+second["id"].(string), "")
			listPath := tc.path
			if tc.path == "/fuel/workout-buttons" {
				listPath = "/fuel/buttons"
			}
			aa := decode[map[string]json.RawMessage](t, request(a, "GET", listPath, ""))
			bb := decode[map[string]json.RawMessage](t, request(b, "GET", listPath, ""))
			var rowsA, rowsB []map[string]any
			json.Unmarshal(aa[tc.list], &rowsA)
			json.Unmarshal(bb[tc.list], &rowsB)
			if len(rowsA) != 1 || rowsA[0]["id"] != first["id"] || len(rowsB) != 0 {
				t.Fatalf("account isolation: A=%v B=%v", rowsA, rowsB)
			}
		})
	}
	request(a, "PUT", "/fuel/goals", `{"goals":{"schema":"fuel.goals/1","notes":"Account A"},"base_revision":null}`)
	goalsB := decode[c7GoalsResponse](t, request(b, "GET", "/fuel/goals", ""))
	if goalsB.Goals != nil {
		t.Fatal("goals crossed accounts")
	}
	request(a, "POST", "/fuel/log", `{"client_id":"button-isolation-001","text":"meal"}`)
	svc, release := f.service(t, f.a.ID)
	defer release()
	uses, err := svc.local.db.LoggedUses(context.Background(), "0001-01-01")
	if err != nil || len(uses) == 0 {
		t.Fatal("button fixture missing", err)
	}
	request(a, "PUT", "/fuel/buttons/"+uses[0].Key, `{"pin_rank":1}`)
	buttonsB := decode[c7ButtonsResponse](t, request(b, "GET", "/fuel/buttons", ""))
	if len(buttonsB.Pinned) != 0 {
		t.Fatal("preferences crossed accounts")
	}
}

func TestC7ConsumerWriterLeases(t *testing.T) {
	for _, route := range c7Routes {
		if route.method == "GET" {
			continue
		}
		t.Run(route.method+route.path, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Commit = AccountCommit })
			svc, release := f.service(t, f.b.ID)
			defer release()
			path, body := route.path, route.body
			create := func(path, body string) map[string]any {
				t.Helper()
				w := f.do("POST", path, f.bt, json.RawMessage(body))
				requireCode(t, w, 200)
				return decode[map[string]any](t, w)
			}
			switch {
			case route.method == "DELETE" && path == "/fuel/goals":
				w := f.do("PUT", path, f.bt, json.RawMessage(`{"goals":{"schema":"fuel.goals/1"},"base_revision":null}`))
				requireCode(t, w, 200)
				revision := decode[map[string]any](t, w)["revision"].(string)
				body = `{"base_revision":"` + revision + `"}`
			case route.method == "DELETE":
				base := strings.TrimSuffix(path, "/missing")
				input := `{"client_id":"lease-control","label":"Run","kcal":100,"minutes":10}`
				if base == "/fuel/weights" {
					input = `{"client_id":"lease-control","kg":80}`
				} else if base == "/fuel/workout-buttons" {
					input = `{"label":"Run","kcal":100,"minutes":10}`
				}
				path = base + "/" + create(base, input)["id"].(string)
			case (route.method == "PUT" || route.method == "POST") && strings.HasPrefix(path, "/fuel/buttons/"):
				create("/fuel/log", `{"client_id":"lease-button-control","text":"meal"}`)
				uses, err := svc.local.db.LoggedUses(context.Background(), "0001-01-01")
				if err != nil || len(uses) == 0 {
					t.Fatal("button fixture missing", err)
				}
				path = "/fuel/buttons/" + uses[0].Key
				if route.method == "POST" {
					path += "/log"
				}
			}
			request := func() *http.Request {
				t.Helper()
				lease, err := f.h.lifecycle.Begin(context.Background(), f.b.ID, f.bid)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(lease.Done)
				p := Principal{f.b.ID, f.bid, "full"}
				ctx := context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease: lease, lifecycle: f.h.lifecycle, principal: p})
				return httptest.NewRequest(route.method, path, strings.NewReader(body)).WithContext(ctx)
			}
			before := accountDataSnapshot(t, svc)
			mux := http.NewServeMux()
			svc.registerConsumerRoutes(mux)
			w := httptest.NewRecorder()
			// A request lease alone cannot commit outside the account write phase.
			mux.ServeHTTP(w, request())
			requireCode(t, w, 401)
			if after := accountDataSnapshot(t, svc); before != after {
				t.Fatal("unguarded consumer writer changed account data")
			}
			commits := 0
			svc.o.Commit = func(ctx context.Context, fn func(context.Context) error) error {
				commits++
				lock, _ := svc.itemLocks.LoadOrStore("consumer:routes", &sync.Mutex{})
				mu := lock.(*sync.Mutex)
				if !mu.TryLock() {
					t.Fatal("consumer writer took domain lock before lifecycle commit")
				}
				mu.Unlock()
				return AccountCommit(ctx, fn)
			}
			w = httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, request())
			requireCode(t, w, 200)
			if commits == 0 {
				t.Fatal("consumer writer bypassed consumerWrite")
			}
			if after := accountDataSnapshot(t, svc); before == after {
				t.Fatal("guarded consumer control wrote nothing")
			}
			svc.o.Commit = AccountCommit
			req := request()
			if err := f.h.lifecycle.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
				t.Fatal(err)
			}
			before = accountDataSnapshot(t, svc)
			w = httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, req)
			requireCode(t, w, 401)
			if after := accountDataSnapshot(t, svc); before != after {
				t.Fatal("revoked consumer request changed account data")
			}
		})
	}
}
