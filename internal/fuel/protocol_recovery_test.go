package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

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

type executorProjectionReadHook struct {
	ProtocolTurnStore
	hook func()
}

func (s executorProjectionReadHook) GetTurn(ctx context.Context, id string) (sqlstore.Turn, error) {
	t, err := s.ProtocolTurnStore.GetTurn(ctx, id)
	if s.hook != nil {
		s.hook()
	}
	return t, err
}

func TestProtocolProjectionPublishesAndPreservesAdmission(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprint(rebuild), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			req := executorRequest(h, "projection-live", "meal")
			result := executorRun(t, e, req)
			out := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			response, _ := json.Marshal(out.Log)
			idem, _ := json.Marshal(idemRec{ClientID: req.ClientID, Hash: result.Receipt.Entry.ReqHash, Kind: "log", At: h.clk.Now(), EntryID: result.TurnID, Status: 200, Response: response})
			feed, _ := json.Marshal(FeedItem{At: h.clk.Now(), Role: "fuel", EntryID: &result.TurnID, Key: "r:" + result.TurnID, PhotoIDs: []string{}, Blocks: out.Log.Blocks, ShowItems: true})
			events := []sqlstore.LocalEvent{{Stream: "feed", Data: feed}, {Stream: "idem", Data: idem}}
			admitted := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			other := *e
			other.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				close(admitted)
				<-release
				return nil, TransportUsage{}, errors.New("stop after admission")
			})
			var once sync.Once
			e.Store = executorProjectionReadHook{e.Store, func() {
				once.Do(func() {
					started := make(chan struct{})
					go func() {
						close(started)
						_, err := other.Execute(context.Background(), executorRequest(h, "concurrent-admission", "another meal"))
						done <- err
					}()
					<-started
					if h.svc.feed.mu.TryLock() {
						h.svc.feed.mu.Unlock()
						t.Fatal("projection read did not exclude admission")
					}
				})
			}}
			if err := e.Project(context.Background(), result.TurnID, events, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			<-admitted
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			// A retry with different bytes must never publish events SQL did not commit.
			changed, _ := json.Marshal(idemRec{ClientID: req.ClientID, Response: json.RawMessage(`{"wrong":true}`)})
			if err := e.Project(context.Background(), result.TurnID, []sqlstore.LocalEvent{{Stream: "idem", Data: changed}}, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			if rebuild {
				if err := e.RebuildProtocolMemory(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			got, ok := h.svc.lookupIdem(req.ClientID)
			if !ok || !bytes.Equal(got.Response, response) {
				t.Fatalf("replay bytes %s != %s", got.Response, response)
			}
			h.svc.feed.mu.Lock()
			lines := append([]FeedItem(nil), h.svc.feed.items...)
			h.svc.feed.mu.Unlock()
			if len(lines) != 3 {
				t.Fatalf("lost or repeated feed: %+v", lines)
			}
			for i, f := range lines {
				if f.Seq != int64(i+1) {
					t.Fatalf("sequence %+v", lines)
				}
			}
			replay := executorRun(t, e, req)
			if !bytes.Equal(replay.ReceiptJSON, result.ReceiptJSON) || calls != 1 {
				t.Fatal("receipt replay changed")
			}
		})
	}
}

func TestProtocolRecoveryRepairsLegacyFinalization(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		legacy bool
	}{{"plan", true}, {"fix", true}, {"plan", false}, {"fix", false}} {
		t.Run(fmt.Sprintf("%s/legacy=%v", tc.kind, tc.legacy), func(t *testing.T) {
			kind := tc.kind
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true })
			c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"kcal","kind":"range","value":{"abs":2200}}]}`, nil, 200)
			req := executorRequest(h, "repair-final", "plan nuts")
			if kind == "fix" {
				seed := executorLegacyLog(t, h, executorFood("Food"))
				req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
				req.Context.Message.Text = "change food"
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if kind == "fix" {
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Food"), "portion_g", 50, nil)}
				}
				return []turnproto.Operation{{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Purpose: "meal", Label: "Nuts", Date: c.Turn.Date, Items: []turnproto.Food{executorFood("Nuts")}}}}
			}, &calls)
			result := executorRun(t, e, req)
			if result.Receipt.Entry.Chat != protocolChat {
				t.Fatal("missing journal marker")
			}
			want := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			raw, _ := json.Marshal(want.Log)
			if tc.legacy {
				// Seed the durable pre-rule finalization without invoking modern startup.
				oldReply := want.Log
				oldReply.Blocks = []Block{textBlock("Legacy finalization without receipt.")}
				oldRaw, _ := json.Marshal(oldReply)
				old := idemRec{ClientID: req.ClientID, Hash: result.Receipt.Entry.ReqHash, Kind: "log", EntryID: result.TurnID, At: h.clk.Now(), Status: 200, Response: oldRaw}
				idem, _ := json.Marshal(old)
				feed, _ := json.Marshal(FeedItem{Seq: 99, ID: "f99", Role: "fuel", At: h.clk.Now(), EntryID: &result.TurnID, Key: "r:" + result.TurnID, PhotoIDs: []string{}, Blocks: oldReply.Blocks})
				if err := h.svc.local.db.CommitLocal(context.Background(), []sqlstore.LocalEvent{{Stream: "feed", Data: feed}, {Stream: "idem", Data: idem}}, nil, false); err != nil {
					t.Fatal(err)
				}
				if err := e.RebuildProtocolMemory(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				h.svc.materializeFeed(context.Background(), 0)
				if old, ok := h.svc.lookupIdem(req.ClientID); ok && len(old.Response) != 0 {
					t.Fatal("startup finalized protocol entry")
				}
				if h.svc.feed.HasKey("r:" + result.TurnID) {
					t.Fatal("startup rendered protocol reply")
				}
			}
			for i := 0; i < 2; i++ {
				if i == 1 {
					h.restart()
					h.svc.Stop()
					e.Service = h.svc
				}
				if _, err := e.Recover(context.Background(), result.TurnID); err != nil {
					t.Fatal(err)
				}
				if !tc.legacy {
					if _, err := PollProtocolTurn(context.Background(), h.svc, result.TurnID); err != nil {
						t.Fatal(err)
					}
				}
				if err := e.RebuildProtocolMemory(context.Background()); err != nil {
					t.Fatal(err)
				}
				got, _ := h.svc.lookupIdem(req.ClientID)
				if !bytes.Equal(got.Response, raw) {
					t.Fatalf("repaired bytes %s != %s", got.Response, raw)
				}
				h.svc.feed.mu.Lock()
				var matches []FeedItem
				for _, f := range h.svc.feed.items {
					if f.Key == "r:"+result.TurnID {
						matches = append(matches, f)
					}
				}
				h.svc.feed.mu.Unlock()
				var blocks []byte
				if len(matches) == 1 {
					blocks, _ = json.Marshal(matches[0].Blocks)
				}
				wantBlocks, _ := json.Marshal(want.Log.Blocks)
				var bv, wv any
				_ = json.Unmarshal(blocks, &bv)
				_ = json.Unmarshal(wantBlocks, &wv)
				if len(matches) != 1 || !reflect.DeepEqual(bv, wv) {
					t.Fatalf("repaired feed %+v", matches)
				}
			}
			if calls != 1 {
				t.Fatal("recovery called model")
			}
		})
	}
}

type executorProjectionAckFault struct {
	ProtocolTurnStore
	after bool
}

func (s executorProjectionAckFault) CompleteTurnProjection(ctx context.Context, id string, events []sqlstore.LocalEvent, at time.Time) error {
	if s.after {
		if err := s.ProtocolTurnStore.CompleteTurnProjection(ctx, id, events, at); err != nil {
			return err
		}
	}
	return errors.New("lost projection acknowledgement")
}
func TestProtocolProjectionAcknowledgement(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			r := executorRun(t, e, executorRequest(h, "projection-ack", "meal"))
			e.Store = executorProjectionAckFault{e.Store, after}
			raw, _ := json.Marshal(idemRec{ClientID: "projection-ack", EntryID: r.TurnID, At: h.clk.Now(), Status: 200, Response: json.RawMessage(`{"done":true}`)})
			err := e.Project(context.Background(), r.TurnID, []sqlstore.LocalEvent{{Stream: "idem", Data: raw}}, h.clk.Now())
			if (err == nil) != after {
				t.Fatalf("projection error %v", err)
			}
			stored, ok := h.svc.idem.Get("projection-ack")
			if after && (!ok || string(stored.Response) != `{"done":true}`) || !after && ok {
				t.Fatalf("published uncommitted or lost committed response %+v", stored)
			}
		})
	}
}

func TestProtocolProjectionRejectsMalformedEvents(t *testing.T) {
	for _, event := range []sqlstore.LocalEvent{{Stream: "journal", Data: json.RawMessage(`{`)}, {Stream: "feed", Data: json.RawMessage(`{`)}, {Stream: "idem", Data: json.RawMessage(`{`)}, {Stream: "records", Data: json.RawMessage(`{}`)}} {
		t.Run(event.Stream, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			r := executorRun(t, e, executorRequest(h, "projection-malformed", "meal"))
			if err := e.Project(context.Background(), r.TurnID, []sqlstore.LocalEvent{event}, h.clk.Now()); err == nil {
				t.Fatal("accepted malformed projection")
			}
			stored, err := e.Store.GetTurn(context.Background(), r.TurnID)
			if err != nil || stored.Receipt.ProjectedAt != nil {
				t.Fatalf("projection committed %+v %v", stored, err)
			}
		})
	}
}

func TestProtocolRecoveryPreservesOtherRequest(t *testing.T) {
	for _, field := range []string{"hash", "entry", "kind"} {
		t.Run(field, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "p", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Purpose: "meal", Label: "Meal", Date: c.Turn.Date, Items: []turnproto.Food{executorFood("Food")}}}}
			}, &calls)
			r := executorRun(t, e, executorRequest(h, "repair-identity", "plan"))
			old := idemRec{ClientID: r.Receipt.Entry.ClientID, Hash: r.Receipt.Entry.ReqHash, Kind: "log", EntryID: r.TurnID, At: h.clk.Now(), Status: 200, Response: json.RawMessage(`{"other":true}`)}
			switch field {
			case "hash":
				old.Hash = "different"
			case "entry":
				old.EntryID = "another-entry"
			case "kind":
				old.Kind = "fix"
			}
			if err := h.svc.idem.Put(old); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Recover(context.Background(), r.TurnID); err != nil {
				t.Fatal(err)
			}
			got, _ := h.svc.idem.Get(old.ClientID)
			turn, err := e.Store.GetTurn(context.Background(), r.TurnID)
			if !reflect.DeepEqual(old, got) || err != nil || turn.Receipt.ProjectedAt != nil {
				t.Fatal("recovery replaced another request")
			}
		})
	}
}

func TestProtocolFailedReplyProjectionResumes(t *testing.T) {
	for _, stream := range []string{"", "journal", "feed", "idem"} {
		t.Run(stream, func(t *testing.T) {
			h := newConsumerHarness(t)
			interrupted := stream != ""
			db, err := sql.Open("sqlite", h.svc.o.StorePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			calls := 0
			req := ProtocolTurnRequest{Request: executorRequest(h, "failed-projection", "meal")}
			req.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				if interrupted {
					_, err := db.Exec("CREATE TRIGGER fail_projection BEFORE INSERT ON local_events WHEN NEW.stream = '" + stream + "' BEGIN SELECT RAISE(ABORT, 'injected projection failure'); END")
					if err != nil {
						t.Fatal(err)
					}
				}
				return json.RawMessage(`{`), TransportUsage{}, nil
			})
			first, err := RunProtocolTurn(context.Background(), h.svc, req)
			if (err != nil) != interrupted {
				t.Fatalf("first error %v", err)
			}
			if interrupted {
				if _, ok := h.svc.journal.Entry(first.TurnID); ok || len(h.svc.feed.items) != 1 {
					t.Fatal("failed projection partially published")
				}
				for _, name := range []string{"journal", "idem"} {
					events, err := h.svc.local.db.LocalEvents(context.Background(), name)
					if err != nil || len(events) != 0 {
						t.Fatalf("failed projection wrote %s: %d %v", name, len(events), err)
					}
				}
				if _, err := db.Exec("DROP TRIGGER fail_projection"); err != nil {
					t.Fatal(err)
				}
			}
			h.clk.Add(time.Minute)
			out, err := RunProtocolTurn(context.Background(), h.svc, req)
			if err != nil || out.State != sqlstore.TurnFailed || calls != 1 || len(h.svc.journal.Ops()) != 0 {
				t.Fatalf("retry state %s calls %d error %v", out.State, calls, err)
			}
			if !interrupted && !bytes.Equal(first.LogJSON, out.LogJSON) {
				t.Fatal("failed response changed")
			}
			if len(h.svc.feed.items) != 2 || !h.svc.feed.HasKey("r:"+out.TurnID) {
				t.Fatal("failed reply missing or duplicated")
			}
		})
	}
}

func TestProtocolFailureProjectionGuard(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(fmt.Sprint(allowed), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return nil }, &calls)
			result, err := e.Execute(context.Background(), executorRequest(h, "guard-failure", "meal"))
			if err != nil || result.State != sqlstore.TurnFailed {
				t.Fatalf("%+v %v", result, err)
			}
			out := ProtocolTurnResponse{TurnID: result.TurnID, Log: LogResponse{EntryID: result.TurnID, Status: StatusFailed, Snapshot: Snapshot{Date: h.svc.today()}}}
			out.LogJSON, _ = json.Marshal(out.Log)
			denied := errors.New("revoked lease")
			guardCalls := 0
			e.Guard = func(ctx context.Context, fn func() error) error {
				guardCalls++
				if !allowed {
					return denied
				}
				return fn()
			}
			err = e.projectProtocolFailure(context.Background(), &out)
			if guardCalls != 1 || (!allowed && !errors.Is(err, denied)) || allowed && err != nil {
				t.Fatal("guard", guardCalls, err)
			}
			for _, stream := range []string{"journal", "feed", "idem"} {
				events, err := h.svc.local.db.LocalEvents(context.Background(), stream)
				want := 0
				if stream == "feed" {
					want++
				}
				if allowed {
					want++
				}
				if err != nil || len(events) != want {
					t.Fatalf("%s events %d want %d: %v", stream, len(events), want, err)
				}
			}
		})
	}
}
