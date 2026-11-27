package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func seedMoveDay(t *testing.T, h *harness, e *ProtocolExecutor) {
	t.Helper()
	calls := 0
	for batch := 0; batch < 4; batch++ {
		e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
			ops := []turnproto.Operation{}
			for i := 0; i < 8; i++ {
				n := batch*8 + i
				name := fmt.Sprintf("Pizza %02d", n)
				if n == 31 {
					name = "frango azeitona sandwhich"
				}
				o := executorAdd(c, executorFood(name), fmt.Sprintf("seed%d", n))
				p := o.Payload.(turnproto.Add)
				clock := fmt.Sprintf("09:%02d", n)
				p.When.Time = &clock
				o.Payload = p
				ops = append(ops, o)
			}
			return ops
		}, &calls)
		executorRun(t, e, executorRequest(h, fmt.Sprintf("seed%d", batch), fmt.Sprintf("meal %d", batch)))
		h.clk.Add(time.Minute)
	}
}

func testMoveDayReplay(t *testing.T, text string) {
	t.Helper()
	h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
	seedMoveDay(t, h, e)
	reader := ProtocolServiceReader{Service: h.svc}
	original, err := reader.ProtocolDay(context.Background(), h.svc.today())
	if err != nil || len(original.Items) != 32 {
		t.Fatalf("seed: %+v %v", original, err)
	}
	loc, _ := time.LoadLocation("Europe/Zurich")
	identities := map[string]ProtocolItem{}
	for n := 0; n < 32; n++ {
		name := fmt.Sprintf("Pizza %02d", n)
		if n == 31 {
			name = "frango azeitona sandwhich"
		}
		for _, item := range original.Items {
			if item.Name != name {
				continue
			}
			if item.RecordDate != original.Date || item.EatenAt.In(loc).Format("15:04") != fmt.Sprintf("09:%02d", n) {
				t.Fatalf("seed identity/date/clock: %+v", item)
			}
			identities[item.ItemID] = item
		}
	}
	if len(identities) != 32 {
		t.Fatalf("seed identities: %d", len(identities))
	}
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{{OpID: "day", Kind: turnproto.MoveDayKind, Payload: turnproto.MoveDay{From: c.Turn.Date, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}, Except: []turnproto.ItemRef{executorTarget(t, c, "frango azeitona sandwhich")}}}}
	}, &calls)
	fixture := e.Transport
	e.Transport = &ProtocolOptimizedTransport{Transport: protocolTransportFunc(func(ctx context.Context, request TransportRequest) (json.RawMessage, TransportUsage, error) {
		raw, usage, err := fixture.Call(ctx, request)
		if err != nil {
			return nil, usage, err
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, usage, err
		}
		delete(wire, "schema")
		wire["reply"] = nil
		raw, err = json.Marshal(wire)
		return raw, usage, err
	})}

	req := executorRequest(h, "move-day", text)
	question := executorRun(t, e, req)
	if question.Receipt.Confirm == nil || question.Receipt.Confirm.Question != fmt.Sprintf("Move 31 items from %s to %s?", dayLabel(h.svc.today()), dayLabel(dateAdd(h.svc.today(), -1))) || len(question.Receipt.Changes) != 0 {
		t.Fatalf("confirmation: %+v", question.Receipt)
	}
	replay := executorRun(t, e, req)
	if calls != 1 || !replay.Replay || !bytes.Equal(question.ReceiptJSON, replay.ReceiptJSON) {
		t.Fatal("question replay changed")
	}
	accept := executorRequest(h, "accept-day", "")
	accept.Context.Turn.TZ = "UTC+14:00"
	accept.Confirm = &ProtocolConfirm{PendingID: question.Receipt.Confirm.PendingID, Accept: true}
	out := executorRun(t, e, accept)
	if len(out.Receipt.Changes) != 31 || protocolConfirmation(*out.Receipt) != fmt.Sprintf("Moved 31 items from %s to %s.", dayLabel(h.svc.today()), dayLabel(dateAdd(h.svc.today(), -1))) {
		t.Fatalf("move: %s changes=%d", protocolConfirmation(*out.Receipt), len(out.Receipt.Changes))
	}
	for _, c := range out.Receipt.Changes {
		before, ok := identities[c.PreviousItemID]
		if !ok || c.BeforeAt == nil || !c.BeforeAt.Equal(before.EatenAt) || c.PreviousDate != before.RecordDate || c.Date != dateAdd(before.RecordDate, -1) {
			t.Fatalf("move identity/date/clock: %+v", c)
		}
		if c.BeforeAt == nil || c.AfterAt == nil || c.BeforeAt.In(time.UTC).Format("15:04") != c.AfterAt.In(time.UTC).Format("15:04") {
			t.Fatal("clock changed")
		}
	}
	checkDays := func(today, yesterday int) {
		t.Helper()
		r := ProtocolServiceReader{Service: h.svc}
		for date, want := range map[string]int{out.Receipt.Turn.Date: today, dateAdd(out.Receipt.Turn.Date, -1): yesterday} {
			d, err := r.ProtocolDay(context.Background(), date)
			if err != nil || len(d.Items) != want {
				t.Fatalf("%s items=%d want=%d err=%v", date, len(d.Items), want, err)
			}
		}
	}
	checkDays(1, 31)
	replay = executorRun(t, e, accept)
	if !replay.Replay || !bytes.Equal(out.ReceiptJSON, replay.ReceiptJSON) {
		t.Fatal("move replay changed")
	}
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return round34Undo(c) }, &calls)
	undo := executorRun(t, e, executorRequest(h, "undo-day", "undo that"))
	if undo.Receipt.RevertedTurnID != out.TurnID {
		t.Fatalf("wrong undo: %+v", undo.Receipt)
	}
	checkDays(32, 0)
	restored, err := reader.ProtocolDay(context.Background(), original.Date)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range restored.Items {
		before, ok := identities[item.ItemID]
		if !ok || item.Name != before.Name || item.RecordDate != before.RecordDate || !item.EatenAt.Equal(before.EatenAt) {
			t.Fatalf("undo identity/date/clock: before=%+v after=%+v", before, item)
		}
	}
	replay = executorRun(t, e, accept)
	if !replay.Replay || !bytes.Equal(out.ReceiptJSON, replay.ReceiptJSON) {
		t.Fatal("replay after undo changed")
	}
	checkDays(32, 0)
}

func TestProtocolMoveDayUndoReplay(t *testing.T) {
	testMoveDayReplay(t, "Move the day except the sandwich")
}

func TestProtocolMoveDayPinnedCandidates(t *testing.T) {
	for _, phase := range []string{"during model", "after confirmation"} {
		t.Run(phase, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			seedMoveDay(t, h, e)
			calls := 0
			addLate := func() {
				other := *e
				other.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorAdd(c, executorFood("Late food"), "late")}
				}, &calls)
				executorRun(t, &other, executorRequest(h, "late-food", "Late food"))
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if phase == "during model" {
					addLate()
				}
				return []turnproto.Operation{{OpID: "day", Kind: turnproto.MoveDayKind, Payload: turnproto.MoveDay{From: c.Turn.Date, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}, Except: []turnproto.ItemRef{executorTarget(t, c, "frango azeitona sandwhich")}}}}
			}, &calls)
			out := executorRun(t, e, executorRequest(h, "day", "Move the day except the sandwich"))
			if phase == "during model" {
				if len(out.Receipt.Changes) != 0 || len(out.Receipt.Ask) != 1 || out.Receipt.Ask[0].Purpose != "clarify" {
					t.Fatalf("stale context: %+v", out.Receipt)
				}
			} else {
				if out.Receipt.Confirm == nil {
					t.Fatal("missing confirmation")
				}
				addLate()
				req := executorRequest(h, "confirm-day", "")
				req.Confirm = &ProtocolConfirm{PendingID: out.Receipt.Confirm.PendingID, Accept: true}
				out = executorRun(t, e, req)
				if len(out.Receipt.Changes) != 31 {
					t.Fatalf("changed %d items", len(out.Receipt.Changes))
				}
			}
			r := ProtocolServiceReader{Service: h.svc}
			day, err := r.ProtocolDay(context.Background(), out.Receipt.Turn.Date)
			if err != nil {
				t.Fatal(err)
			}
			late := false
			for _, it := range day.Items {
				late = late || it.Name == "Late food"
			}
			if !late {
				t.Fatal("moved an item outside the pinned selection")
			}
		})
	}
}

func TestProtocolMoveDayEmpty(t *testing.T) {
	h, e := executorHarness(t)
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{{OpID: "empty", Kind: turnproto.MoveDayKind, Payload: turnproto.MoveDay{From: c.Turn.Date, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}, Except: []turnproto.ItemRef{}}}}
	}, &calls)
	out := executorRun(t, e, executorRequest(h, "empty-day", "Move the day"))
	if len(out.Receipt.Changes) != 0 || out.Receipt.FixedReply != "Nothing changed." || out.Receipt.Confirm != nil {
		t.Fatalf("empty move: %+v", out.Receipt)
	}
}

func TestProtocolMoveDayAbsoluteLabels(t *testing.T) {
	day := ProtocolMoveDayReceipt{From: "2026-11-26", To: "2026-11-25", Count: 31}
	for _, date := range []string{"2026-11-26", "2026-11-27", "2026-11-28"} {
		r := ProtocolReceipt{Turn: ProtocolTurn{Date: date}, MoveDays: []ProtocolMoveDayReceipt{day}, Changes: []ProtocolChange{{OpID: day.OpID, Kind: turnproto.MoveKind}}}
		if got := protocolPendingQuestionText(r); got != "Move 31 items from Thu 26 Nov to Wed 25 Nov?" {
			t.Fatal(got)
		}
		if got := protocolConfirmation(r); got != "Moved 31 items from Thu 26 Nov to Wed 25 Nov." {
			t.Fatal(got)
		}
	}
}
