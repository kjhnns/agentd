package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func projectionValue(id string) LocalValue {
	return LocalValue{ID: id, Variable: "Food", Date: "2026-11-08", At: testTime, OpID: "op", Own: true, Food: true, Raw: `{"item":"rice","op_id":"op","kcal":100}`}
}

func commitProjection(t *testing.T, s *Store, values []LocalValue, events []LocalEvent) error {
	t.Helper()
	_, err := s.CommitTurn(context.Background(), "turn", TurnCommit{At: testTime, Outcome: json.RawMessage(`{"ok":true}`), Operations: []TurnOperation{{Rows: &TurnRows{Values: values, Events: events, Export: true}}}})
	return err
}

func assertProjectionRollback(t *testing.T, s *Store, err error, table string, counts map[string]int) {
	t.Helper()
	var conflict *ProjectionConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, ErrConflict) || conflict.Table != table {
		t.Fatalf("error = %v, want %s ProjectionConflictError", err, table)
	}
	turn, e := s.GetTurn(context.Background(), "turn")
	if e != nil || turn.State != TurnAccepted || turn.Receipt != nil {
		t.Fatalf("turn after rollback = %+v, %v", turn, e)
	}
	for table, want := range counts {
		var n int
		if e := s.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); e != nil || n != want {
			t.Errorf("%s count = %d, %v; want %d", table, n, e, want)
		}
	}
}

func TestTurnFoodProjectionConflicts(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*LocalValue)
	}{
		{"review a and b with different payloads", func(v *LocalValue) { v.Raw = `{"item":"beans","op_id":"op","kcal":200}` }},
		{"a and b with identical payloads", func(v *LocalValue) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			mustAdmit(t, s, "turn")
			a, b := projectionValue("a"), projectionValue("b")
			tt.edit(&b)
			err := commitProjection(t, s, []LocalValue{a, b}, nil)
			assertProjectionRollback(t, s, err, "food_rows", map[string]int{"local_values": 0, "food_rows": 0, "export_objects": 0, "export_outbox": 0, "turn_receipts": 0})
		})
	}
}

func TestTurnLocalValueReplay(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*LocalValue)
		fail bool
	}{
		{"same value", func(v *LocalValue) {}, false},
		{"JSON whitespace", func(v *LocalValue) { v.Raw = `{ "kcal":100, "op_id":"op", "item":"rice" }` }, false},
		{"payload", func(v *LocalValue) { v.Raw = `{"item":"beans"}` }, true},
		{"variable", func(v *LocalValue) { v.Variable = "Other" }, true},
		{"date", func(v *LocalValue) { v.Date = "2026-11-09" }, true},
		{"timestamp", func(v *LocalValue) { v.At = v.At.Add(time.Second) }, true},
		{"op identity", func(v *LocalValue) { v.OpID = "other" }, true},
		{"remote identity", func(v *LocalValue) { v.RemoteID = "other" }, true},
		{"ownership", func(v *LocalValue) { v.Own = false }, true},
		{"food flag", func(v *LocalValue) { v.Food = false }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			v := projectionValue("a")
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{v}, true); err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, s, "turn")
			tt.edit(&v)
			err := commitProjection(t, s, []LocalValue{v}, nil)
			if tt.fail {
				assertProjectionRollback(t, s, err, "local_values", map[string]int{"local_values": 1, "food_rows": 1, "export_outbox": 1})
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTurnExistingFoodProjection(t *testing.T) {
	for _, tt := range []struct {
		name, sql string
		fail      bool
	}{
		{"same", `SELECT 1`, false},
		{"missing projection repaired", `DELETE FROM food_rows`, false},
		{"changed payload", `UPDATE food_rows SET data=cast('{"item":"beans"}' AS BLOB)`, true},
		{"changed date", `UPDATE food_rows SET record_date='2026-11-09'`, true},
		{"changed timestamp", `UPDATE food_rows SET created_at='2026-11-09T00:00:00Z'`, true},
		{"changed op", `UPDATE food_rows SET op_id='other'`, true},
		{"changed id", `UPDATE food_rows SET id='other'`, true},
		{"remote bound after export", `UPDATE food_rows SET variables_value_id='remote'`, false},
		{"tombstoned value", `UPDATE local_values SET deleted=1`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			v := projectionValue("a")
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{v}, false); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(tt.sql); err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, s, "turn")
			err := commitProjection(t, s, []LocalValue{v}, nil)
			if tt.fail {
				table := "food_rows"
				if tt.name == "tombstoned value" {
					table = "local_values"
				}
				assertProjectionRollback(t, s, err, table, map[string]int{"local_values": 1, "food_rows": 1, "export_outbox": 0})
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTurnLegacyProjectionConflicts(t *testing.T) {
	feed := `{"seq":10,"id":"f","entry_id":"e","at":"2026-11-08T11:00:00Z","text":"rice"}`
	op := `{"op_id":"o","entry_id":"e","item_id":"i","date":"2026-11-08","state":"pending","created_at":"2026-11-08T11:00:00Z"}`
	record := `{"op_id":"r","record_id":"r1","type":"weight","var":"Weight","kind":"original","record_date":"2026-11-08","state":"pending","at":"2026-11-08T11:00:00Z"}`
	spread := `{"t":"spread","at":"2026-11-08T11:00:00Z","spread":{"spread_id":"s","created_at":"2026-11-08T11:00:00Z","title":"rice","dishes":[]}}`
	journal := `{"t":"note","at":"2026-11-08T11:00:00Z"}`
	for _, tt := range []struct {
		name, kind, key, old, incoming, table string
		fail                                  bool
	}{
		{"feed same", "feed", "", feed, feed, "feed", false},
		{"feed changed", "feed", "", feed, `{"seq":10,"id":"f","at":"2026-11-08T11:00:00Z","text":"beans"}`, "feed", true},
		{"journal same", "journal", "local:1", journal, journal, "journal", false},
		{"journal changed", "journal", "local:1", journal, `{"t":"other","at":"2026-11-08T11:00:00Z"}`, "journal", true},
		{"spread same", "journal", "seed", spread, spread, "spreads", false},
		{"spread changed", "journal", "seed", spread, `{"t":"spread","at":"2026-11-08T11:00:00Z","spread":{"spread_id":"s","created_at":"2026-11-08T11:00:00Z","title":"beans","dishes":[]}}`, "spreads", true},
		{"operation state update", "operation", "", op, `{"op_id":"o","entry_id":"e","item_id":"i","date":"2026-11-08","state":"done","created_at":"2026-11-08T11:00:00Z"}`, "operations", false},
		{"operation identity changed", "operation", "", op, `{"op_id":"o","entry_id":"e","item_id":"other","date":"2026-11-08","state":"done","created_at":"2026-11-08T11:00:00Z"}`, "operations", true},
		{"record state update", "records", "", record, `{"op_id":"r","record_id":"r1","type":"weight","var":"Weight","kind":"original","record_date":"2026-11-08","state":"done","at":"2026-11-08T11:00:00Z","value_id":"remote"}`, "records", false},
		{"record identity changed", "records", "", record, `{"op_id":"r","record_id":"other","type":"weight","var":"Weight","kind":"original","record_date":"2026-11-08","state":"done","at":"2026-11-08T11:00:00Z"}`, "records", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			if err := s.MirrorLegacy(context.Background(), tt.kind, tt.key, json.RawMessage(tt.old)); err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, s, "turn")
			err := commitProjection(t, s, []LocalValue{projectionValue("a")}, []LocalEvent{{Stream: tt.kind, Data: json.RawMessage(tt.incoming)}})
			if tt.fail {
				assertProjectionRollback(t, s, err, tt.table, map[string]int{"local_events": 0, "local_values": 0, "food_rows": 0})
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTurnProjectionChecksStayGated(t *testing.T) {
	for _, consumer := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy handle", true: "consumer handle"}[consumer], func(t *testing.T) {
			s, path := turnStore(t)
			if !consumer {
				s.Close()
				var err error
				s, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			// CommitLocal retains its legacy behavior even on consumer handles.
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{projectionValue("a"), projectionValue("b")}, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTurnConflictsAcrossOperations(t *testing.T) {
	for _, kind := range []string{"food", "plan", "journal operation"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := turnStore(t)
			mustAdmit(t, s, "turn")
			plan := testPlan("plan")
			ops := []TurnOperation{{Rows: &TurnRows{Values: []LocalValue{projectionValue("a")}, Export: true}}, {Plan: &plan}}
			table := "food_rows"
			switch kind {
			case "food":
				ops = append(ops, TurnOperation{Rows: &TurnRows{Values: []LocalValue{projectionValue("b")}}})
			case "plan":
				ops = append(ops, TurnOperation{Plan: &plan})
				table = "plans"
			case "journal operation":
				for _, item := range []string{"first", "second"} {
					raw := `{"t":"txn","at":"2026-11-08T11:00:00Z","ops":[{"op_id":"o","entry_id":"e","item_id":"` + item + `","date":"2026-11-08","state":"pending","created_at":"2026-11-08T11:00:00Z"}]}`
					ops = append(ops, TurnOperation{Rows: &TurnRows{Events: []LocalEvent{{Stream: "journal", Data: json.RawMessage(raw)}}}})
				}
				table = "operations"
			}
			_, err := s.CommitTurn(context.Background(), "turn", TurnCommit{At: testTime, Outcome: json.RawMessage(`{}`), Operations: ops, Metrics: []MetricDefinition{{ID: "x_nuts", Unit: "g", Describe: "Nuts", FirstSeen: testTime}}})
			assertProjectionRollback(t, s, err, table, map[string]int{"local_values": 0, "food_rows": 0, "local_events": 0, "journal": 0, "operations": 0, "plans": 0, "metric_registry": 0, "export_outbox": 0, "turn_receipts": 0})
		})
	}
}

func TestTurnExportReplay(t *testing.T) {
	for _, state := range []string{"pending", "uncertain", "done", "conflict"} {
		t.Run(state, func(t *testing.T) {
			s, _ := turnStore(t)
			v := projectionValue("a")
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{v}, true); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE export_outbox SET state=?,attempts=3`, state); err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, s, "turn")
			if err := commitProjection(t, s, []LocalValue{v}, nil); err != nil {
				t.Fatal(err)
			}
			var got string
			var attempts, count int
			if err := s.db.QueryRow(`SELECT state,attempts,count(*) FROM export_outbox`).Scan(&got, &attempts, &count); err != nil || got != state || attempts != 3 || count != 1 {
				t.Fatalf("export replay = %s/%d/%d, %v", got, attempts, count, err)
			}
		})
	}
}

func TestTurnOperationStateProjection(t *testing.T) {
	for _, tt := range []struct {
		name, state, value string
		seed, fail         bool
	}{
		{"terminal replay", "done", "remote", true, false},
		{"terminal state conflict", "failed", "remote", true, true},
		{"terminal alias conflict", "done", "other", true, true},
		{"missing operation", "done", "remote", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			if tt.seed {
				raw := json.RawMessage(`{"op_id":"o","entry_id":"e","item_id":"i","date":"2026-11-08","state":"done","created_at":"2026-11-08T11:00:00Z","last_try":"2026-11-08T11:00:00Z","done_at":"2026-11-08T11:00:00Z","value_id":"remote"}`)
				if err := s.MirrorLegacy(context.Background(), "operation", "", raw); err != nil {
					t.Fatal(err)
				}
			}
			mustAdmit(t, s, "turn")
			raw := `{"t":"state","op_id":"o","state":"` + tt.state + `","value_id":"` + tt.value + `","at":"2026-11-08T11:00:00Z"}`
			err := commitProjection(t, s, nil, []LocalEvent{{Stream: "journal", Data: json.RawMessage(raw)}})
			if tt.fail {
				assertProjectionRollback(t, s, err, "operations", map[string]int{"journal": 0, "local_events": 0})
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProjectionJSONComparison(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		equal      bool
	}{
		{"whitespace and order", `{"a":1,"b":2}`, `{ "b":2, "a":1 }`, true},
		{"number precision", `{"n":9007199254740992}`, `{"n":9007199254740993}`, false},
		{"missing versus null", `{}`, `{"n":null}`, false},
		{"array order", `[1,2]`, `[2,1]`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectionJSONEqual([]byte(tt.a), []byte(tt.b)); got != tt.equal {
				t.Fatalf("equal = %v", got)
			}
		})
	}
}

func TestTurnFeedProjectionBoundaries(t *testing.T) {
	for _, boundary := range []string{"admission", "completion"} {
		t.Run(boundary, func(t *testing.T) {
			s, _ := turnStore(t)
			ctx := context.Background()
			old := json.RawMessage(`{"id":"f","at":"2026-11-08T11:00:00Z","text":"original"}`)
			if err := s.MirrorLegacy(ctx, "feed", "", old); err != nil {
				t.Fatal(err)
			}
			events := []LocalEvent{{Stream: "feed", Data: json.RawMessage(`{"id":"f","at":"2026-11-08T11:00:00Z","text":"different"}`)}}
			var err error
			if boundary == "admission" {
				in := admission("turn")
				in.Events = events
				_, _, err = s.AdmitTurn(ctx, in)
			} else {
				mustAdmit(t, s, "turn")
				if err := commitProjection(t, s, nil, nil); err != nil {
					t.Fatal(err)
				}
				err = s.CompleteTurnProjection(ctx, "turn", events, testTime)
			}
			var conflict *ProjectionConflictError
			if !errors.As(err, &conflict) || conflict.Table != "feed" {
				t.Fatalf("error = %v", err)
			}
			var count int
			if err := s.db.QueryRow(`SELECT count(*) FROM local_events`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("events = %d, %v", count, err)
			}
			if boundary == "admission" {
				if err := s.db.QueryRow(`SELECT count(*) FROM turns`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("turns = %d, %v", count, err)
				}
			} else {
				r, err := s.GetTurnReceipt(ctx, "turn")
				if err != nil || r.ProjectedAt != nil {
					t.Fatalf("receipt = %+v, %v", r, err)
				}
			}
		})
	}
}
