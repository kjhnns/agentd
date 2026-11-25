package main

import (
	"context"
	"github.com/kjhnns/agentd/internal/fuel"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestHandlerServesOnlyFuelAndRecoversPanics(t *testing.T) {
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fuel/boom" {
			panic("boom")
		}
		w.WriteHeader(204)
	}))
	for path, want := range map[string]int{"/fuel/snapshot": 204, "/sessions": 404, "/": 404, "/watch/ping": 404, "/fuel/boom": 500, "/fuel": 404, "/fuelx": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Fatalf("%s: %d want %d", path, rec.Code, want)
		}
		if want >= 400 && !strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatalf("%s: body %s", path, rec.Body)
		}
	}
	// The server keeps serving after a panic.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/fuel/x", nil))
	if rec.Code != 204 {
		t.Fatal("not serving after a panic")
	}
}

func TestBuildLocalWithoutVariablesCredential(t *testing.T) {
	cfg := fuel.DefaultDaemonConfig()
	cfg.StoreMode = "local"
	cfg.StateDir = t.TempDir()
	cfg.TargetsFile = filepath.Join(cfg.StateDir, "targets.json")
	cfg.StaplesFile = filepath.Join(cfg.StateDir, "staples.json")
	cfg.StravaDir = filepath.Join(cfg.StateDir, "strava")
	cfg.Token = "local-test-token-0123456789"
	cfg.ModelKey = "test-model-key"
	cfg.VariablesKey = ""
	svc, err := build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if err := svc.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestBuildProtocolTransport(t *testing.T) {
	for _, base := range []string{"", "https://model.example/v1"} {
		t.Run(base, func(t *testing.T) {
			cfg := fuel.DefaultDaemonConfig()
			cfg.StoreMode, cfg.StateDir, cfg.Token, cfg.ModelKey = "local", t.TempDir(), "token", "model-key"
			cfg.ModelBaseURL, cfg.ModelEffort, cfg.TurnProtocolEnabled = base, "low", true
			svc, err := build(cfg, func(o *fuel.Options) {
				o.Consumer, o.DisableRemote = true, true
				transport, ok := o.ProtocolTransport.(*fuel.OpenAITransport)
				if !ok || transport.Key != "model-key" || transport.BaseURL != base || transport.Model != cfg.Model || o.ProtocolEffort != "low" {
					t.Fatalf("protocol transport: %+v", o.ProtocolTransport)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			if err := svc.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBuildConsumerSwitches(t *testing.T) {
	for _, tc := range []struct {
		name               string
		consumer, protocol bool
		mode               string
	}{
		{"both off", false, false, "local"},
		{"consumer only", true, false, "local"},
		{"both on", true, true, "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fuel.DefaultDaemonConfig()
			cfg.StateDir = t.TempDir()
			cfg.StoreMode, cfg.Token, cfg.ModelKey = tc.mode, "test-token", "test-key"
			cfg.ConsumerEnabled, cfg.TurnProtocolEnabled = tc.consumer, tc.protocol
			cfg.ExportVariables = false
			svc, err := build(cfg, func(o *fuel.Options) {
				if o.Consumer != tc.consumer || o.TurnProtocolEnabled != tc.protocol || (o.ProtocolTransport != nil) != tc.protocol {
					t.Fatal("incorrect switch wiring")
				}
				o.DisableRemote = true
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			if err := svc.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
			svc.Start(context.Background())
			svc.Stop()
			call := func(method, path, body string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer test-token")
				req.Header.Set("Content-Type", "application/json")
				svc.Handler().ServeHTTP(rec, req)
				return rec
			}
			rec := call("GET", "/fuel/goals", "")
			want := 404
			if tc.consumer {
				want = 200
			}
			if rec.Code != want {
				t.Fatalf("goals route %d: %s", rec.Code, rec.Body)
			}
			if !tc.consumer {
				return
			}
			rec = call("PUT", "/fuel/goals", `{"goals":{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":123}}]},"base_revision":null}`)
			if rec.Code != 200 {
				t.Fatalf("goals write %d: %s", rec.Code, rec.Body)
			}
			rec = call("GET", "/fuel/snapshot", "")
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"target":123`) {
				t.Fatalf("goals did not drive snapshot: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// The public website paths reach the handler only in account mode.
func TestSitePathsReachTheHandlerOnlyInAccountMode(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	for _, tc := range []struct {
		path            string
		legacy, account int
	}{
		{"/", http.StatusNotFound, http.StatusTeapot},
		{"/privacy", http.StatusNotFound, http.StatusTeapot},
		{"/docs", http.StatusNotFound, http.StatusTeapot},
		{"/site/style.css", http.StatusNotFound, http.StatusTeapot},
		{"/fuel/day", http.StatusTeapot, http.StatusTeapot},
		{"/other", http.StatusNotFound, http.StatusNotFound},
		{"/privacy/x", http.StatusNotFound, http.StatusNotFound},
	} {
		for name, h := range map[string]http.Handler{"legacy": Handler(inner), "account": AccountModeHandler(inner)} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			want := tc.legacy
			if name == "account" {
				want = tc.account
			}
			if rec.Code != want {
				t.Errorf("%s %s: status %d, want %d", name, tc.path, rec.Code, want)
			}
		}
	}
}
