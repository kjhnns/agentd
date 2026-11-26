package fuel

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolUndoFoodChangesWithoutNewRows(t *testing.T) {
	for _, change := range []string{"fraction one", "import update", "import delete", "import restore"} {
		for _, phase := range []string{"before model", "during model", "restart"} {
			t.Run(change+"/"+phase, func(t *testing.T) {
				h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
				h.vars.failReads.Store(true)
				ctx := context.Background()
				var photo ItemState
				foreign := sqlstore.LocalValue{RemoteID: "older", Variable: h.svc.local.food, Date: h.svc.today(), At: h.clk.Now(), Food: true, Raw: `{"item":"apple","kind":"food","portion_g":100,"kcal":50}`}
				importRows := func(values []sqlstore.LocalValue) {
					t.Helper()
					if err := h.svc.local.db.ImportLocal(ctx, values, foreign.Date, h.clk.Now(), false); err != nil {
						t.Fatal(err)
					}
				}
				if change == "fraction one" {
					h.model.fn = func(ModelInput) string { return pizzaPhoto }
					w := photoOnlyLog(t, h, "photo-item-A")
					localCheck(t, w)
					photo = decode[LogResponse](t, w).Items[0]
					if !photo.NeedsFraction || len(photo.Actions) != 2 || photo.Effective.Kcal.float() != 801 {
						t.Fatalf("photo must need a choice and count at full amount: %+v", photo)
					}
				} else {
					importRows([]sqlstore.LocalValue{foreign})
					if change == "import restore" {
						importRows(nil)
					}
				}
				h.clk.Add(time.Minute)
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("skyr"), "b")}
				}, &calls)
				chat := executorRun(t, e, executorRequest(h, "chat-B", "100 g skyr"))
				pin, err := e.selectUndo(ctx)
				if err != nil || pin.TurnID != chat.TurnID {
					t.Fatalf("initial candidate=%+v error=%v", pin, err)
				}
				var wantRows []Value
				mutate := func() {
					t.Helper()
					h.clk.Add(time.Minute)
					switch change {
					case "fraction one":
						before, err := h.svc.local.db.LocalValues(ctx, "")
						if err != nil {
							t.Fatal(err)
						}
						w := h.mutate("fraction", "fraction-A", photo.ItemID, gp(1.0))
						localCheck(t, w)
						item := decode[MutationResponse](t, w).Item
						if item.Fraction == nil || *item.Fraction != 1 || !reflect.DeepEqual(item.Actions, []string{"undo"}) || item.Effective.Kcal.float() != 801 {
							t.Fatalf("choice did not change state and actions: %+v", item)
						}
						after, err := h.svc.local.db.LocalValues(ctx, "")
						if err != nil || !reflect.DeepEqual(before, after) {
							t.Fatalf("fraction one wrote a food row: %v", err)
						}
					case "import update":
						foreign.Raw = `{"item":"apple","kind":"food","portion_g":200,"kcal":100}`
						importRows([]sqlstore.LocalValue{foreign})
					case "import delete":
						importRows(nil)
					case "import restore":
						importRows([]sqlstore.LocalValue{foreign})
					}
					current, err := e.selectUndo(ctx)
					if err != nil || current.Food != pin.Food || current.Event <= pin.Event || current.Refusal != protocolUndoUnsupported {
						t.Fatalf("food sequence must stay fixed while event advances: before=%+v after=%+v error=%v", pin, current, err)
					}
					wantRows, err = e.protocolRows(ctx, foreign.Date)
					if err != nil {
						t.Fatal(err)
					}
				}
				if phase != "during model" {
					mutate()
				}
				if phase == "restart" {
					h.restart()
					h.svc.Stop()
					e.Service = h.svc
					e.Store = h.svc.local.db
					r := &ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: h.svc.local.db}}
					e.Readers = r.Readers()
					if change == "fraction one" {
						if f, ok := h.svc.journal.Fraction(photo.ItemID); !ok || f != 1 {
							t.Fatal("restart lost fraction choice")
						}
					}
				}
				calls = 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if phase == "during model" {
						mutate()
					}
					return round34Undo(c)
				}, &calls)
				req := executorRequest(h, "undo-B", "undo that")
				out := executorRun(t, e, req)
				want := protocolUndoUnsupported
				if phase == "during model" {
					want = protocolUndoConflict
				}
				if out.Receipt.RevertedTurnID != "" || out.Receipt.FixedReply != want {
					t.Fatalf("undo crossed a newer food change: %+v", out.Receipt)
				}
				after, err := e.protocolRows(ctx, foreign.Date)
				if err != nil || !reflect.DeepEqual(wantRows, after) {
					t.Fatalf("refusal changed food: %v", err)
				}
				replayed := executorRun(t, e, req)
				if calls != 1 || !replayed.Replay || !bytes.Equal(out.ReceiptJSON, replayed.ReceiptJSON) {
					t.Fatal("retry reselected undo")
				}
			})
		}
	}
}

func TestProtocolUndoIgnoresNonFoodChanges(t *testing.T) {
	for _, change := range []string{"none", "unchanged import", "non-food import", "weight", "workout", "goals", "reply"} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/during=%t", change, during), func(t *testing.T) {
				h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
				ctx := context.Background()
				foreign := sqlstore.LocalValue{RemoteID: "old", Variable: h.svc.local.food, Date: h.svc.today(), At: h.clk.Now(), Food: true, Raw: `{"item":"pear","kcal":50}`}
				if err := h.svc.local.db.ImportLocal(ctx, []sqlstore.LocalValue{foreign}, "", h.clk.Now(), false); err != nil {
					t.Fatal(err)
				}
				seeds := round30Seed(t, h, e)
				mutate := func() {
					t.Helper()
					switch change {
					case "unchanged import", "non-food import":
						values := []sqlstore.LocalValue{foreign}
						if change == "non-food import" {
							values = append(values, sqlstore.LocalValue{RemoteID: "weight", Variable: "Weight", Date: foreign.Date, At: foreign.At, Raw: "80"})
						}
						if err := h.svc.local.db.ImportLocal(ctx, values, "", h.clk.Now(), false); err != nil {
							t.Fatal(err)
						}
					case "weight":
						c7Request(t, h, "POST", "/fuel/weights", `{"client_id":"weight","kg":80}`, 200)
					case "workout":
						c7Request(t, h, "POST", "/fuel/workouts", `{"client_id":"workout","label":"Run","kcal":100,"minutes":10}`, 200)
					case "goals":
						c7Request(t, h, "PUT", "/fuel/goals", `{"base_revision":null,"goals":{"schema":"fuel.goals/1"}}`, 200)
					case "reply":
						if _, err := e.protocolTurnResponse(ctx, seeds[0]); err != nil {
							t.Fatal(err)
						}
					}
				}
				if !during {
					mutate()
				}
				calls := 0
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					if during && calls == 1 {
						mutate()
					}
					return round34Undo(c)
				}, &calls)
				first := executorRun(t, e, executorRequest(h, "first-undo", "undo that"))
				if first.Receipt.RevertedTurnID != seeds[1].TurnID {
					t.Fatalf("non-food change blocked undo: %q", first.Receipt.FixedReply)
				}
				second := executorRun(t, e, executorRequest(h, "second-undo", "undo that"))
				if second.Receipt.RevertedTurnID != "" || second.Receipt.FixedReply != protocolUndoConflict {
					t.Fatalf("second undo reached older chat: %+v", second.Receipt)
				}
				rows, err := e.protocolRows(ctx, foreign.Date)
				if err != nil || len(rows) != 2 {
					t.Fatalf("older import and chat must remain: rows=%+v error=%v", rows, err)
				}
			})
		}
	}
}
