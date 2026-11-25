package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func schemaFixture(t *testing.T, version int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fuel.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, migration := range migrations[:version] {
		if _, err = db.Exec(migration); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatal(err)
	}
	return path
}

func turnStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fuel.sqlite")
	s, err := Open(path, WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func reopenTurnStore(t *testing.T, s *Store, path string) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := Open(path, WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { next.Close() })
	return next
}

func admission(id string) TurnAdmission {
	return TurnAdmission{ID: id, ClientID: "client-" + id, RequestHash: "hash-" + id, Backend: "provider/model", Profile: "minimum/1", At: testTime, Metadata: json.RawMessage(`{"token_id":"token","generation":1}`)}
}

func mustAdmit(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, replay, err := s.AdmitTurn(context.Background(), admission(id)); err != nil || replay {
		t.Fatalf("admit: replay=%t %v", replay, err)
	}
}

func testPlan(id string) Plan {
	return Plan{ID: id, Version: "v1", Label: "Lunch", Items: json.RawMessage(`[ {"name":"nuts","custom":{"x_nuts_g":20,"x_new":null},"sugar_g":null} ]`), Metadata: json.RawMessage(`{"source_message":"later","additional_serving":true}`), Consumable: true, CreatedAt: testTime}
}

func TestTurnAdmissionReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	for _, state := range []TurnState{TurnAccepted, TurnCommitted, TurnFailed} {
		t.Run(string(state), func(t *testing.T) {
			s, path := turnStore(t)
			in := admission("turn")
			in.Events = []LocalEvent{{Stream: "feed", Data: json.RawMessage(`{"seq":1,"id":"f1","at":"2026-11-08T11:00:00Z","role":"user","text":"meal"}`)}}
			first, replay, err := s.AdmitTurn(ctx, in)
			if err != nil || replay || first.State != TurnAccepted {
				t.Fatalf("first %+v %t %v", first, replay, err)
			}
			s = reopenTurnStore(t, s, path)
			accepted, err := s.ListAcceptedTurns(ctx)
			if err != nil || len(accepted) != 1 {
				t.Fatalf("accepted %+v %v", accepted, err)
			}
			switch state {
			case TurnCommitted:
				_, err = s.CommitTurn(ctx, in.ID, TurnCommit{At: testTime, Outcome: json.RawMessage(`{"clarification":"choose a meal","written":[]}`)})
			case TurnFailed:
				_, err = s.FailTurn(ctx, in.ID, testTime, json.RawMessage(`{"error":"interrupted"}`))
			}
			if err != nil {
				t.Fatal(err)
			}
			s = reopenTurnStore(t, s, path)
			in.ID = "new-id"
			in.Backend = "changed"
			in.Profile = "changed"
			got, replay, err := s.AdmitTurn(ctx, in)
			if err != nil || !replay || got.ID != first.ID || got.State != state || got.Backend != first.Backend || got.Profile != first.Profile || !bytes.Equal(got.Metadata, first.Metadata) {
				t.Fatalf("replay %+v %t %v", got, replay, err)
			}
			if state == TurnCommitted && (got.Receipt == nil || !strings.Contains(string(got.Receipt.Outcome), "clarification")) {
				t.Fatalf("receipt %+v", got)
			}
			if state == TurnFailed && string(got.Failure) != `{"error":"interrupted"}` {
				t.Fatalf("failure %+v", got)
			}
			if count(t, s, "feed") != 1 || count(t, s, "local_events") != 1 {
				t.Fatal("admission replay duplicated feed")
			}
			in.RequestHash = "different"
			if _, _, err = s.AdmitTurn(ctx, in); !errors.Is(err, ErrConflict) {
				t.Fatalf("conflict %v", err)
			}
			if count(t, s, "turns") != 1 {
				t.Fatal("conflict inserted turn")
			}
			if state != TurnAccepted {
				pending, err := s.ListAcceptedTurns(ctx)
				if err != nil || len(pending) != 0 {
					t.Fatalf("pending %+v %v", pending, err)
				}
			}
		})
	}
}

func TestTurnConcurrentAdmission(t *testing.T) {
	ctx := context.Background()
	for _, sameHash := range []bool{true, false} {
		t.Run(fmt.Sprint(sameHash), func(t *testing.T) {
			s, path := turnStore(t)
			other, err := Open(path, WithConsumerSchema())
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			type result struct {
				replay bool
				err    error
			}
			ch := make(chan result, 2)
			start := make(chan struct{})
			for i, db := range []*Store{s, other} {
				go func(i int, db *Store) {
					<-start
					in := admission("turn")
					if i == 1 {
						in.ID = "other"
						if !sameHash {
							in.RequestHash = "other"
						}
					}
					_, replay, err := db.AdmitTurn(ctx, in)
					ch <- result{replay, err}
				}(i, db)
			}
			close(start)
			created, replays, conflicts := 0, 0, 0
			for i := 0; i < 2; i++ {
				r := <-ch
				switch {
				case errors.Is(r.err, ErrConflict):
					conflicts++
				case r.err != nil:
					t.Fatal(r.err)
				case r.replay:
					replays++
				default:
					created++
				}
			}
			if created != 1 || (sameHash && replays != 1) || (!sameHash && conflicts != 1) {
				t.Fatalf("created=%d replay=%d conflict=%d", created, replays, conflicts)
			}
		})
	}
}

func turnCommitFixture() TurnCommit {
	journal := json.RawMessage(`{"t":"txn","at":"2026-11-08T11:00:00Z","entry":{"id":"entry"},"ops":[{"op_id":"op","entry_id":"entry","item_id":"item","date":"2026-11-08","state":"done","created_at":"2026-11-08T11:00:00Z"}],"spread":{"spread_id":"dish","created_at":"2026-11-08T11:00:00Z","entry_id":"entry","dishes":[]}}`)
	raw := `{ "op_id":"op", "item_id":"item", "kcal":123, "sugar_g":null, "custom":{"x_nuts_g":20}, "future":{"n":null} }`
	return TurnCommit{At: testTime.Add(time.Second), Metrics: []MetricDefinition{{ID: "x_nuts_g", Unit: "g", Describe: "Nuts", FirstSeen: testTime}}, Operations: []TurnOperation{
		{Rows: &TurnRows{Events: []LocalEvent{{Stream: "journal", Data: journal}}, Values: []LocalValue{{ID: "op", Variable: "Food", Date: "2026-11-08", At: testTime, OpID: "op", Own: true, Food: true, Raw: raw}}, Export: true}},
		{Plan: consumerPtr(testPlan("new"))},
		{Consume: &PlanSelection{ID: "old", Version: "v1"}},
	}, Outcome: json.RawMessage(`{ "written":["op"], "plan":"new", "consumed":"old", "reply":{"text":"saved"} }`)}
}

func TestTurnCommitRollbackEveryWrite(t *testing.T) {
	ctx := context.Background()
	// Triggers fail individual SQL writes, including the legacy projection writes.
	for _, step := range []struct{ table, event string }{
		{"metric_registry", "INSERT"}, {"local_events", "INSERT"}, {"journal", "INSERT"}, {"spreads", "INSERT"}, {"operations", "INSERT"},
		{"local_values", "INSERT"}, {"food_rows", "INSERT"}, {"export_objects", "INSERT"}, {"export_outbox", "INSERT"}, {"store_metadata", "INSERT"},
		{"plans", "INSERT"}, {"plans", "UPDATE"}, {"turn_receipts", "INSERT"}, {"turns", "UPDATE"},
	} {
		t.Run(step.table+step.event, func(t *testing.T) {
			s, path := turnStore(t)
			mustAdmit(t, s, "turn")
			if err := s.CreatePlan(ctx, testPlan("old")); err != nil {
				t.Fatal(err)
			}
			query := fmt.Sprintf(`CREATE TRIGGER injected BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'injected failure'); END`, step.event, step.table)
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CommitTurn(ctx, "turn", turnCommitFixture()); err == nil || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("failure %v", err)
			}
			s = reopenTurnStore(t, s, path)
			tr, err := s.GetTurn(ctx, "turn")
			if err != nil || tr.State != TurnAccepted || tr.Receipt != nil {
				t.Fatalf("turn %+v %v", tr, err)
			}
			for _, table := range []string{"metric_registry", "local_events", "journal", "spreads", "operations", "local_values", "food_rows", "export_objects", "export_outbox", "turn_receipts", "store_metadata"} {
				if n := count(t, s, table); n != 0 {
					t.Fatalf("partial %s: %d", table, n)
				}
			}
			old, err := s.GetPlan(ctx, "old")
			if err != nil || old.ConsumedAt != nil || count(t, s, "plans") != 1 {
				t.Fatalf("partial plan %+v %v", old, err)
			}
			if _, err = s.db.Exec(`DROP TRIGGER injected`); err != nil {
				t.Fatal(err)
			}
			if _, err = s.CommitTurn(ctx, "turn", turnCommitFixture()); err != nil {
				t.Fatal(err)
			}
			s = reopenTurnStore(t, s, path)
			receipt, err := s.GetTurnReceipt(ctx, "turn")
			if err != nil || !bytes.Equal(receipt.Outcome, turnCommitFixture().Outcome) {
				t.Fatalf("receipt %+v %v", receipt, err)
			}
			replay, err := s.CommitTurn(ctx, "turn", TurnCommit{})
			if err != nil || !reflect.DeepEqual(receipt, replay) {
				t.Fatalf("commit replay %+v %v", replay, err)
			}
			for _, table := range []string{"metric_registry", "local_events", "journal", "spreads", "operations", "local_values", "food_rows", "export_objects", "export_outbox", "turn_receipts", "store_metadata"} {
				if n := count(t, s, table); n != 1 {
					t.Fatalf("committed %s: %d", table, n)
				}
			}
			old, err = s.GetPlan(ctx, "old")
			if err != nil || old.ConsumedAt == nil || old.ConsumedBy != "turn" {
				t.Fatalf("consumed %+v %v", old, err)
			}
			vals, err := s.LocalValues(ctx, "")
			if err != nil || len(vals) != 1 || vals[0].Raw != turnCommitFixture().Operations[0].Rows.Values[0].Raw {
				t.Fatalf("local bytes %+v %v", vals, err)
			}
			var dataType string
			var data []byte
			if err = s.db.QueryRow(`SELECT typeof(data),data FROM food_rows`).Scan(&dataType, &data); err != nil || dataType != "blob" || string(data) != vals[0].Raw {
				t.Fatalf("food bytes %s %s %v", dataType, data, err)
			}
		})
	}
}

func TestTurnProjectionRestartAndRollback(t *testing.T) {
	ctx := context.Background()
	for _, step := range []struct{ table, event string }{{"local_events", "INSERT"}, {"feed", "INSERT"}, {"store_metadata", "INSERT"}, {"turn_receipts", "UPDATE"}} {
		t.Run(step.table, func(t *testing.T) {
			s, path := turnStore(t)
			mustAdmit(t, s, "turn")
			if _, err := s.CommitTurn(ctx, "turn", TurnCommit{At: testTime, Outcome: json.RawMessage(`{"written":[]}`)}); err != nil {
				t.Fatal(err)
			}
			s = reopenTurnStore(t, s, path)
			events := []LocalEvent{{Stream: "feed", Data: json.RawMessage(`{"seq":1,"id":"f1","at":"2026-11-08T11:00:00Z","role":"fuel","text":"Nothing logged."}`)}}
			query := fmt.Sprintf(`CREATE TRIGGER injected BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'injected failure'); END`, step.event, step.table)
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			if err := s.CompleteTurnProjection(ctx, "turn", events, testTime); err == nil {
				t.Fatal("injection ignored")
			}
			s = reopenTurnStore(t, s, path)
			pending, err := s.PendingTurnProjections(ctx)
			if err != nil || len(pending) != 1 || count(t, s, "feed") != 0 || count(t, s, "local_events") != 0 {
				t.Fatalf("partial projection %+v %v", pending, err)
			}
			if _, err = s.db.Exec(`DROP TRIGGER injected`); err != nil {
				t.Fatal(err)
			}
			if err = s.CompleteTurnProjection(ctx, "turn", events, testTime); err != nil {
				t.Fatal(err)
			}
			s = reopenTurnStore(t, s, path)
			if err = s.CompleteTurnProjection(ctx, "turn", events, time.Time{}); err != nil {
				t.Fatal(err)
			}
			pending, err = s.PendingTurnProjections(ctx)
			if err != nil || len(pending) != 0 || count(t, s, "feed") != 1 || count(t, s, "local_events") != 1 {
				t.Fatalf("projection replay %+v %v", pending, err)
			}
		})
	}
}

func TestConsumerOffPreservesDatabaseAndAllNewAccessors(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{6, 7, 8} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := schemaFixture(t, version)
			// Normalize the WAL mode before comparing the unchanged database bytes.
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, readOnly := range []bool{false, true} {
				if readOnly {
					s, err = OpenReadOnly(path)
				} else {
					s, err = Open(path)
				}
				if err != nil {
					t.Fatal(err)
				}
				calls := []struct {
					name string
					call func() error
				}{
					{"AdmitTurn", func() error { _, _, err := s.AdmitTurn(ctx, admission("t")); return err }},
					{"GetTurn", func() error { _, err := s.GetTurn(ctx, "t"); return err }},
					{"ListAcceptedTurns", func() error { _, err := s.ListAcceptedTurns(ctx); return err }},
					{"CommitTurn", func() error { _, err := s.CommitTurn(ctx, "t", turnCommitFixture()); return err }},
					{"FailTurn", func() error { _, err := s.FailTurn(ctx, "t", testTime, json.RawMessage(`{}`)); return err }},
					{"GetTurnReceipt", func() error { _, err := s.GetTurnReceipt(ctx, "t"); return err }},
					{"PendingTurnProjections", func() error { _, err := s.PendingTurnProjections(ctx); return err }},
					{"CompleteTurnProjection", func() error { return s.CompleteTurnProjection(ctx, "t", nil, testTime) }},
					{"CreatePlan", func() error { return s.CreatePlan(ctx, testPlan("p")) }},
					{"GetPlan", func() error { _, err := s.GetPlan(ctx, "p"); return err }},
					{"ListPlans", func() error { _, err := s.ListPlans(ctx); return err }},
					{"SelectPlan", func() error { _, err := s.SelectPlan(ctx, ""); return err }},
					{"ConsumePlan", func() error { _, err := s.ConsumePlan(ctx, PlanSelection{"p", "v1"}, testTime); return err }},
					{"RegisterMetric", func() error { _, err := s.RegisterMetric(ctx, MetricDefinition{}); return err }},
					{"ListMetricDefinitions", func() error { _, err := s.ListMetricDefinitions(ctx); return err }},
				}
				for _, call := range calls {
					t.Run(fmt.Sprintf("%s/readonly=%t", call.name, readOnly), func(t *testing.T) {
						if err := call.call(); err != ErrConsumerSchema {
							t.Fatalf("got %v", err)
						}
					})
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("off changed schema %d: %v", version, err)
			}
		})
	}
}

func TestTurnStateAndInputRules(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(*TurnAdmission)
	}{
		{"id", func(a *TurnAdmission) { a.ID = "" }}, {"client", func(a *TurnAdmission) { a.ClientID = "" }},
		{"hash", func(a *TurnAdmission) { a.RequestHash = "" }}, {"backend", func(a *TurnAdmission) { a.Backend = "" }},
		{"profile", func(a *TurnAdmission) { a.Profile = "" }}, {"time", func(a *TurnAdmission) { a.At = time.Time{} }},
		{"metadata", func(a *TurnAdmission) { a.Metadata = json.RawMessage(`{`) }},
		{"event", func(a *TurnAdmission) { a.Events = []LocalEvent{{Stream: "feed", Data: json.RawMessage(`{}`)}} }},
	} {
		t.Run("admit/"+tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			a := admission("t")
			tc.change(&a)
			if _, _, err := s.AdmitTurn(ctx, a); err == nil {
				t.Fatal("invalid admission accepted")
			}
			if count(t, s, "turns") != 0 || count(t, s, "local_events") != 0 {
				t.Fatal("partial admission")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*TurnCommit)
	}{
		{"time", func(c *TurnCommit) { c.At = time.Time{} }}, {"earlier", func(c *TurnCommit) { c.At = testTime.Add(-time.Second) }},
		{"receipt", func(c *TurnCommit) { c.Outcome = json.RawMessage(`{`) }},
		{"empty action", func(c *TurnCommit) { c.Operations = []TurnOperation{{}} }},
		{"two actions", func(c *TurnCommit) {
			c.Operations = []TurnOperation{{Rows: &TurnRows{}, Plan: consumerPtr(testPlan("p"))}}
		}},
		{"missing plan", func(c *TurnCommit) { c.Operations = []TurnOperation{{Consume: &PlanSelection{"absent", "v1"}}} }},
		{"bad row", func(c *TurnCommit) { c.Operations = []TurnOperation{{Rows: &TurnRows{Values: []LocalValue{{}}}}} }},
		{"revision", func(c *TurnCommit) { c.Checks = []MetadataCheck{{Key: "revision", Value: consumerPtr("different")}} }},
		{"missing revision", func(c *TurnCommit) { c.Checks = []MetadataCheck{{Key: "absent", Value: consumerPtr("1")}} }},
		{"present revision", func(c *TurnCommit) { c.Checks = []MetadataCheck{{Key: "revision"}} }},
	} {
		t.Run("commit/"+tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			mustAdmit(t, s, "t")
			if err := s.SetLocalMeta(ctx, "revision", "1"); err != nil {
				t.Fatal(err)
			}
			c := TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`)}
			tc.change(&c)
			if _, err := s.CommitTurn(ctx, "t", c); err == nil {
				t.Fatal("invalid commit accepted")
			}
			tr, err := s.GetTurn(ctx, "t")
			if err != nil || tr.State != TurnAccepted {
				t.Fatalf("partial commit %+v %v", tr, err)
			}
		})
	}
	for _, state := range []TurnState{TurnAccepted, TurnFailed, TurnCommitted} {
		t.Run("transition/"+string(state), func(t *testing.T) {
			s, path := turnStore(t)
			mustAdmit(t, s, "t")
			c := TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`), Checks: []MetadataCheck{{Key: "absent"}}}
			if state == TurnCommitted {
				if _, err := s.CommitTurn(ctx, "t", c); err != nil {
					t.Fatal(err)
				}
			}
			if state == TurnFailed {
				if _, err := s.FailTurn(ctx, "t", testTime, json.RawMessage(`{"error":1}`)); err != nil {
					t.Fatal(err)
				}
			}
			s = reopenTurnStore(t, s, path)
			_, err := s.FailTurn(ctx, "t", testTime, json.RawMessage(`{"error":2}`))
			var stateErr *TurnStateError
			if (state == TurnCommitted) != errors.As(err, &stateErr) {
				t.Fatalf("fail transition %v", err)
			}
			if state != TurnCommitted && err != nil {
				t.Fatal(err)
			}
			_, err = s.CommitTurn(ctx, "t", c)
			if (state != TurnCommitted) != errors.As(err, &stateErr) {
				t.Fatalf("commit transition %v", err)
			}
			if state == TurnFailed {
				tr, err := s.GetTurn(ctx, "t")
				if err != nil || string(tr.Failure) != `{"error":1}` {
					t.Fatalf("failure replaced %+v %v", tr, err)
				}
			}
		})
	}
}

func TestTurnCancellationRollsBack(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			s, _ := turnStore(t)
			mustAdmit(t, s, "t")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cancelled {
				cancel()
			}
			_, err := s.CommitTurn(ctx, "t", TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`)})
			if cancelled && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			if !cancelled && err != nil {
				t.Fatal(err)
			}
			tr, err := s.GetTurn(context.Background(), "t")
			if err != nil || (tr.State == TurnAccepted) != cancelled {
				t.Fatalf("state %+v %v", tr, err)
			}
		})
	}
}

func TestPlanConsumptionRacesWithTurnCommit(t *testing.T) {
	ctx := context.Background()
	for _, twoHandles := range []bool{false, true} {
		t.Run(fmt.Sprint(twoHandles), func(t *testing.T) {
			s, path := turnStore(t)
			other := s
			if twoHandles {
				var err error
				other, err = Open(path, WithConsumerSchema())
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
			}
			if err := s.CreatePlan(ctx, testPlan("p")); err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, s, "one")
			mustAdmit(t, s, "two")
			var wg sync.WaitGroup
			results := make(chan error, 2)
			for i, db := range []*Store{s, other} {
				wg.Add(1)
				go func(i int, db *Store) {
					defer wg.Done()
					id := []string{"one", "two"}[i]
					c := TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`), Operations: []TurnOperation{{Consume: &PlanSelection{"p", "v1"}}, {Plan: consumerPtr(testPlan(id))}}}
					_, err := db.CommitTurn(ctx, id, c)
					results <- err
				}(i, db)
			}
			wg.Wait()
			close(results)
			success, consumed := 0, 0
			for err := range results {
				var ce *PlanConsumedError
				if err == nil {
					success++
				} else if errors.As(err, &ce) {
					consumed++
				} else {
					t.Fatal(err)
				}
			}
			if success != 1 || consumed != 1 || count(t, s, "plans") != 2 || count(t, s, "turn_receipts") != 1 {
				t.Fatalf("race %d %d", success, consumed)
			}
		})
	}
}

func TestConsumerCommitFailureDiscardsConnection(t *testing.T) {
	ctx := context.Background()
	for _, action := range []string{"admit", "commit", "fail", "plan", "consume", "metric", "projection"} {
		t.Run(action, func(t *testing.T) {
			s, path := turnStore(t)
			mustAdmit(t, s, "t")
			if err := s.CreatePlan(ctx, testPlan("p")); err != nil {
				t.Fatal(err)
			}
			if action == "projection" {
				if _, err := s.CommitTurn(ctx, "t", TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec(`CREATE TABLE commit_probe(id TEXT REFERENCES turns(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
				t.Fatal(err)
			}
			table, event := "turns", "UPDATE"
			switch action {
			case "admit":
				event = "INSERT"
			case "plan":
				table, event = "plans", "INSERT"
			case "consume":
				table = "plans"
			case "metric":
				table, event = "metric_registry", "INSERT"
			case "projection":
				table = "turn_receipts"
			}
			if _, err := s.db.Exec(fmt.Sprintf(`CREATE TRIGGER injected AFTER %s ON %s BEGIN INSERT INTO commit_probe VALUES('missing'); END`, event, table)); err != nil {
				t.Fatal(err)
			}
			var err error
			switch action {
			case "admit":
				_, _, err = s.AdmitTurn(ctx, admission("new"))
			case "commit":
				_, err = s.CommitTurn(ctx, "t", TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`), Operations: []TurnOperation{{Plan: consumerPtr(testPlan("new"))}}})
			case "fail":
				_, err = s.FailTurn(ctx, "t", testTime, json.RawMessage(`{}`))
			case "plan":
				err = s.CreatePlan(ctx, testPlan("new"))
			case "consume":
				_, err = s.ConsumePlan(ctx, PlanSelection{"p", "v1"}, testTime)
			case "metric":
				_, err = s.RegisterMetric(ctx, MetricDefinition{"x_nuts_g", "g", "Nuts", testTime})
			case "projection":
				err = s.CompleteTurnProjection(ctx, "t", nil, testTime)
			}
			if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
				t.Fatalf("expected commit failure: %v", err)
			}
			// Read on this handle before reopening to detect a leaked transaction.
			if n := count(t, s, "commit_probe"); n != 0 {
				t.Fatalf("uncommitted data exposed: %d", n)
			}
			if count(t, s, "turns") != 1 || count(t, s, "plans") != 1 || count(t, s, "metric_registry") != 0 {
				t.Fatal("failed commit kept writes")
			}
			tr, err := s.GetTurn(ctx, "t")
			if err != nil {
				t.Fatal(err)
			}
			want := TurnAccepted
			if action == "projection" {
				want = TurnCommitted
			}
			if tr.State != want || (tr.Receipt != nil && tr.Receipt.ProjectedAt != nil) {
				t.Fatalf("state changed %+v", tr)
			}
			p, err := s.GetPlan(ctx, "p")
			if err != nil || p.ConsumedAt != nil {
				t.Fatalf("consumption leaked %+v %v", p, err)
			}
			s = reopenTurnStore(t, s, path)
			if err = s.IntegrityCheck(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
