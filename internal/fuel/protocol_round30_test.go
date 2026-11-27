package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const round30Undo = `{"clinical_topic":false,"context_id":"ctx","operations":[{"op_id":"u","kind":"undo_last"}],"reply":null}`

func round30Seed(t *testing.T, h *harness, e *ProtocolExecutor) []ProtocolResult {
	t.Helper()
	var out []ProtocolResult
	calls := 0
	for i, grams := range []float64{250, 125} {
		food := executorFood("skyr")
		food.PortionG = gp(grams)
		food.Kcal = grams * .632
		e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, food, "a")} }, &calls)
		out = append(out, executorRun(t, e, executorRequest(h, fmt.Sprint("seed", i), fmt.Sprintf("%g g skyr", grams))))
		h.clk.Add(time.Minute)
	}
	return out
}

func TestRound30UndoSequence(t *testing.T) {
	for _, wire := range []string{"long", "compact"} {
		t.Run(wire, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			seeds := round30Seed(t, h, e)
			calls := 0
			if wire == "compact" {
				var count *int
				e.Transport, count = round27Raw(t, round30Undo, nil)
				defer func() {
					if *count != 3 {
						t.Errorf("calls=%d", *count)
					}
				}()
			} else {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{{OpID: "u", Kind: turnproto.UndoLastKind}}
				}, &calls)
			}
			for i, want := range []string{"Removed skyr (125 g).", protocolUndoConflict, protocolUndoConflict} {
				req := executorRequest(h, fmt.Sprint("undo", i), "undo that")
				r := executorRun(t, e, req)
				if r.Receipt.FixedReply != want {
					t.Fatalf("reply=%q", r.Receipt.FixedReply)
				}
				if i == 0 && r.Receipt.RevertedTurnID != seeds[1].TurnID {
					t.Fatal("wrong target", r.Receipt.RevertedTurnID)
				}
				rows, err := e.protocolRows(context.Background(), h.svc.today())
				if err != nil || len(rows) != 1 {
					t.Fatalf("rows=%d err=%v", len(rows), err)
				}
				if i == 0 && rows[0].Data["portion_g"] != float64(250) {
					t.Fatal("removed older twin")
				}
				rendered, err := e.protocolTurnResponse(context.Background(), r)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(textBlocks(rendered.Log.Blocks), " "); got != want {
					t.Fatalf("rendered=%q", got)
				}
				for _, block := range rendered.Log.Blocks {
					if block.Type == "undo" {
						t.Fatal("revert got undo block")
					}
				}
				replay := executorRun(t, e, req)
				if !replay.Replay || !bytes.Equal(replay.ReceiptJSON, r.ReceiptJSON) {
					t.Fatal("replay changed receipt")
				}
				h.clk.Add(time.Minute)
			}
			if wire == "long" && calls != 3 {
				t.Fatal(calls)
			}
		})
	}
}

func TestRound30UndoRefusalsAndRepair(t *testing.T) {
	for _, name := range []string{"empty", "unavailable", "changed after", "already undone", "photo", "photo add", "add", "pending first", "repair add", "run A", "run B"} {
		t.Run(name, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			var seeds []ProtocolResult
			if name != "empty" {
				seeds = round30Seed(t, h, e)
			}
			if name == "changed after" {
				rr := h.fixAt("later-fix", seeds[1].Receipt.Changes[0].ItemID, map[string]any{"portion_g": 100})
				if rr.Code != 200 {
					t.Fatal(rr.Body.String())
				}
			}
			if name == "already undone" {
				for i := 1; i >= 0; i-- {
					if _, err := e.revert(context.Background(), seeds[i].TurnID, fmt.Sprint("button", i)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if name == "unavailable" {
				h.svc.local.export = true
			}
			before, _ := e.protocolRows(context.Background(), h.svc.today())
			transport, calls := round27Raw(t, round30Undo, func(a map[string]any, c ProtocolContext, call int) {
				ops := []turnproto.Operation{{OpID: "u", Kind: turnproto.UndoLastKind}}
				switch name {
				case "photo add", "add", "repair add":
					if name != "repair add" || call == 1 {
						ops = append(ops, executorAdd(c, executorFood("apple"), "a"))
					}
				case "pending first":
					ops = append([]turnproto.Operation{{OpID: "p", Kind: turnproto.AcceptPendingKind, Payload: turnproto.Pending{PendingID: "missing"}}}, ops...)
				case "run A":
					var ref turnproto.ItemRef
					for _, day := range c.Days.Items {
						for _, it := range day.Items {
							if it.Effective.PortionG != nil && *it.Effective.PortionG == 125 {
								ref = turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, Disambiguator: &turnproto.Disambiguator{Kind: "amount", UserSpan: "that", Value: "125 g"}}
							}
						}
					}
					ops = []turnproto.Operation{{OpID: "r", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: ref}}}
				case "run B":
					if call == 1 {
						ops = []turnproto.Operation{{OpID: "a", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}
						a["reply"] = map[string]any{"parts": []any{map[string]any{"kind": "note", "template": "answer", "text": "Tap Undo on the last entry to undo it.", "refs": []any{}}}, "widgets": []string{}}
					}
				}
				// Full payloads preserve the live remove's exact disambiguator.
				a["schema"] = turnproto.AnswerSchema
				if a["reply"] == nil {
					a["reply"] = map[string]any{"parts": []any{}, "widgets": []string{}}
				}
				a["operations"] = ops
			})
			e.Transport = transport
			req := executorRequest(h, "undo", "undo that")
			if strings.HasPrefix(name, "photo") {
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "photo", Bytes: testJPEG(8, 8)}}
			}
			r, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := e.protocolRows(context.Background(), h.svc.today())
			switch name {
			case "photo", "photo add", "add", "pending first":
				if r.State != sqlstore.TurnFailed || *calls != 2 {
					t.Fatalf("state=%s calls=%d failure=%+v", r.State, *calls, r.Failure)
				}
			case "run A":
				if r.Receipt == nil || r.Receipt.Confirm == nil || !strings.Contains(r.Receipt.Confirm.Question, "125 g") || *calls != 1 {
					t.Fatalf("receipt=%+v calls=%d", r.Receipt, *calls)
				}
			case "run B":
				// Code does not scan the model's prose for directions to app
				// controls (no phrase patterns). The instructions give the model
				// undo_last instead. This answer writes nothing and costs one call.
				if *calls != 1 || len(after) != 2 || r.Receipt != nil && r.Receipt.RevertedTurnID != "" {
					t.Fatalf("receipt=%+v calls=%d rows=%d", r.Receipt, *calls, len(after))
				}
				return
			case "repair add":
				if r.Receipt == nil || r.Receipt.RevertedTurnID != seeds[1].TurnID || *calls != 2 || len(after) != 1 {
					t.Fatalf("receipt=%+v calls=%d rows=%d", r.Receipt, *calls, len(after))
				}
				return
			default:
				want := protocolNothingToUndo
				if name == "changed after" {
					want = protocolUndoUnsupported
				}
				if name == "already undone" {
					want = protocolUndoConflict
				}
				if name == "unavailable" {
					want = protocolUndoUnavailable
				}
				if r.Receipt == nil || r.Receipt.FixedReply != want {
					t.Fatalf("receipt=%+v", r.Receipt)
				}
			}
			if protocolHash(before) != protocolHash(after) {
				t.Fatal("refusal changed food")
			}
		})
	}
}

func TestRound30SizeBudgets(t *testing.T) {
	schema, _ := turnproto.Schema(turnproto.Minimum, nil)
	compact, _ := turnproto.ProviderSchema(turnproto.Minimum, nil)
	a, _ := json.Marshal(schema)
	b, _ := json.Marshal(compact)
	f, req := protocolFixture()
	built := protocolBuildTest(t, f, req)
	answer, _ := json.Marshal(turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: "cx_example", Operations: []turnproto.Operation{executorAdd(built.Context, executorFood("Oats"), "add")}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)})
	context, err := protocolProviderContext(req, built.Context)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		got, baseline int
	}{
		{"food answer", len(answer), 593}, {"empty account context", len(context), 1675},
		// move_day adds one compact operation to both schemas.
		{"long schema", len(a), 18779}, {"compact schema", len(b), 12905},
		{"long instructions", len(ProtocolInstructions), 12236}, {"compact instructions", len(ProtocolOptimizedInstructions), 12252},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Logf("%d -> %d", tc.baseline, tc.got)
			if tc.got*100 > tc.baseline*102 || tc.got*100 < tc.baseline*98 {
				t.Fatal("size changed over two percent")
			}
		})
	}
}
