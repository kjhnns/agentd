package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type executorCommitFault struct {
	ProtocolTurnStore
	after  bool
	unread bool
}

func (f executorCommitFault) CommitTurn(ctx context.Context, id string, c sqlstore.TurnCommit) (sqlstore.TurnReceipt, error) {
	if f.after {
		if _, err := f.ProtocolTurnStore.CommitTurn(ctx, id, c); err != nil {
			return sqlstore.TurnReceipt{}, err
		}
	}
	return sqlstore.TurnReceipt{}, errors.New("injected commit acknowledgement failure")
}
func (f executorCommitFault) GetTurn(ctx context.Context, id string) (sqlstore.Turn, error) {
	if f.unread {
		return sqlstore.Turn{}, errors.New("injected read failure")
	}
	return f.ProtocolTurnStore.GetTurn(ctx, id)
}

func TestProtocolRecoveryStates(t *testing.T) {
	for _, state := range []string{"absent", "accepted", "failed", "committed"} {
		t.Run(state, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "add")}
			}, &calls)
			id := "missing"
			if state == "committed" {
				r := executorRun(t, e, executorRequest(h, "recover-commit", "meal"))
				id = r.TurnID
			} else if state != "absent" {
				id = "recover-turn"
				_, _, err := e.Store.AdmitTurn(context.Background(), sqlstore.TurnAdmission{ID: id, ClientID: "recover-client", RequestHash: "hash", Backend: "fake", Profile: "minimum", At: h.clk.Now()})
				if err != nil {
					t.Fatal(err)
				}
				if state == "failed" {
					_, err = e.Store.FailTurn(context.Background(), id, h.clk.Now(), json.RawMessage(`{"code":"invalid_output"}`))
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			before := calls
			r, err := e.Recover(context.Background(), id)
			if state == "absent" {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || calls != before || !r.Replay {
				t.Fatalf("recovery %+v %v", r, err)
			}
			if state == "accepted" && (r.State != sqlstore.TurnFailed || r.Failure.Code != "interrupted") {
				t.Fatalf("accepted %+v", r)
			}
			if state == "committed" {
				if err = e.RebuildProtocolMemory(context.Background()); err != nil {
					t.Fatal(err)
				}
				if len(h.svc.journal.Ops()) != 1 {
					t.Fatal("replayed domain write")
				}
				text := "Logged."
				f := FeedItem{Seq: 2, ID: "f2", Role: "fuel", At: h.clk.Now(), Text: &text, EntryID: &id, PhotoIDs: []string{}, Blocks: []Block{}, Key: "reply:" + id}
				raw, _ := json.Marshal(f)
				for i := 0; i < 2; i++ {
					if err = e.Project(context.Background(), id, []sqlstore.LocalEvent{{Stream: "feed", Data: raw}}, h.clk.Now()); err != nil {
						t.Fatal(err)
					}
				}
				pending, err := h.svc.local.db.LocalEvents(context.Background(), "feed")
				if err != nil || len(pending) != 2 {
					t.Fatalf("projection %d %v", len(pending), err)
				}
			}
		})
	}
}

func TestProtocolCommitAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		after, unread bool
		state         sqlstore.TurnState
	}{
		{"rollback", false, false, sqlstore.TurnFailed}, {"committed", true, false, sqlstore.TurnCommitted}, {"unknown", true, true, sqlstore.TurnAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			base := e.Store
			e.Store = executorCommitFault{base, tc.after, tc.unread}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			result, err := e.Execute(context.Background(), executorRequest(h, "ack-client", "meal"))
			if result.State != tc.state || calls != 1 || tc.unread && err == nil {
				t.Fatalf("result %+v %v", result, err)
			}
			e.Store = base
			if tc.after {
				r, err := e.Recover(context.Background(), result.TurnID)
				if err != nil || r.State != sqlstore.TurnCommitted {
					t.Fatalf("recover %+v %v", r, err)
				}
			}
		})
	}
}

func TestProtocolExecutorAtomicSQLFailures(t *testing.T) {
	for _, table := range []string{"local_events", "local_values", "food_rows", "export_objects", "export_outbox", "journal", "operations", "turn_receipts", "turns", "plans"} {
		t.Run(table, func(t *testing.T) {
			h, e := executorHarness(t)
			db, err := sql.Open("sqlite", h.svc.o.StorePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// Discover exact legacy projection table names before installing the trigger.
			var exists int
			if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&exists); err != nil {
				t.Fatal(err)
			}
			if exists == 0 {
				t.Fatalf("missing table %s", table)
			}
			calls := 0
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{executorAdd(c, executorFood("Food"), "a"), executorAdd(c, executorFood("Other"), "b")}
				if table == "plans" {
					ops = append(ops, turnproto.Operation{OpID: "p", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Plan", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{executorFood("Planned")}}})
				}
				return ops
			}, &calls)
			e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				action := "INSERT"
				condition := ""
				if table == "local_events" {
					condition = " WHEN NEW.stream='journal'"
				}
				if table == "turns" {
					action = "UPDATE"
					condition = " WHEN NEW.state='committed'"
				}
				_, err := db.Exec("CREATE TRIGGER executor_fault BEFORE " + action + " ON " + table + condition + " BEGIN SELECT RAISE(ABORT,'executor fault'); END")
				if err != nil {
					t.Fatal(err)
				}
				return base.Call(ctx, in)
			})
			result, err := e.Execute(context.Background(), executorRequest(h, "sql-fault-client", "meal"))
			if err != nil || result.State != sqlstore.TurnFailed || calls != 1 {
				t.Fatalf("failure %+v %v", result, err)
			}
			for _, check := range []string{"local_values", "food_rows", "journal", "operations", "turn_receipts", "plans", "export_outbox"} {
				var n int
				if err = db.QueryRow("SELECT count(*) FROM " + check).Scan(&n); err != nil || n != 0 {
					t.Fatalf("rollback %s = %d: %v", check, n, err)
				}
			}
		})
	}
}

func TestProtocolExecutorDeferredCommitFailure(t *testing.T) {
	h, e := executorHarness(t)
	db, err := sql.Open("sqlite", h.svc.o.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE protocol_commit_probe(id TEXT REFERENCES turns(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TRIGGER protocol_commit_fault AFTER INSERT ON turn_receipts BEGIN INSERT INTO protocol_commit_probe VALUES('missing'); END`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
	}, &calls)
	result, err := e.Execute(context.Background(), executorRequest(h, "deferred-commit", "meal"))
	if err != nil || result.State != sqlstore.TurnFailed {
		t.Fatalf("result %+v %v", result, err)
	}
	for _, table := range []string{"food_rows", "local_values", "journal", "operations", "turn_receipts", "protocol_commit_probe"} {
		var count int
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s %d %v", table, count, err)
		}
	}
}

func TestProtocolProjectionFailure(t *testing.T) {
	for _, table := range []string{"feed", "turn_receipts"} {
		t.Run(table, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "projection-request", "meal"))
			db, err := sql.Open("sqlite", h.svc.o.StorePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			event := "INSERT"
			if table == "turn_receipts" {
				event = "UPDATE"
			}
			if _, err = db.Exec("CREATE TRIGGER protocol_projection_fault BEFORE " + event + " ON " + table + " BEGIN SELECT RAISE(ABORT,'projection fault'); END"); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(FeedItem{Seq: 2, ID: "f2", Role: "fuel", At: h.clk.Now(), EntryID: &result.TurnID, Key: "reply:" + result.TurnID})
			events := []sqlstore.LocalEvent{{Stream: "feed", Data: raw}}
			if err = e.Project(context.Background(), result.TurnID, events, h.clk.Now()); err == nil {
				t.Fatal("projection did not fail")
			}
			stored, err := e.Store.GetTurn(context.Background(), result.TurnID)
			if err != nil || stored.State != sqlstore.TurnCommitted || stored.Receipt.ProjectedAt != nil || len(h.svc.journal.Ops()) != 1 {
				t.Fatalf("committed receipt changed %+v %v", stored, err)
			}
			if _, err = db.Exec("DROP TRIGGER protocol_projection_fault"); err != nil {
				t.Fatal(err)
			}
			if err = e.Project(context.Background(), result.TurnID, events, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
