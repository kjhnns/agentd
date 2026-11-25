package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const round27Coffee = `{"clinical_topic":false,"context_id":"cx_14aad777952d9c61887f","operations":[{"kind":"add","op_id":"add_coffee","payload":{"duplicate":null,"foods":[{"custom":null,"details":{"assumption":"Assumed one cup of black Bialetti moka coffee, without milk or sugar.","food_class":"drink","portion_basis":"unspecified","scale_g":null,"staple_key":null},"item":"Bialetti coffee","kind":"drink","nutrients":[0,0,0,0,0,0,0,0,100,0],"portion_g":null,"volume_ml":200}],"when":null}}],"reply":null}`
const round27Eggs = `{"clinical_topic":false,"context_id":"cx_f96a6b4edd43d756a197","operations":[{"kind":"fix","op_id":"fix_eggs","payload":{"change":{"form":"portion_g","revised":null,"value":200},"evidence":{"basis":"user_description","photo_ids":[],"user_span":"4x eggs"},"target":{"disambiguator":null,"item_id":"it_5913da3a77821468fafe","version":"vcnChPjmhN_15vh_W"}}},{"kind":"add","op_id":"add_salt","payload":{"duplicate":null,"foods":[{"custom":null,"details":{"assumption":"Estimated a pinch of salt, about 0.5 g.","food_class":"other","portion_basis":"unspecified","scale_g":null,"staple_key":null},"item":"Salt","kind":"food","nutrients":[0,0,0,0,0,0,0,0,0,0],"portion_g":0.5,"volume_ml":null}],"when":null}}],"reply":{"parts":[{"kind":"assumption","refs":[],"template":"assumption","text":"Assumed four large eggs, about 200 g without shells; kept the existing 5 g butter estimate."}],"widgets":[]}}`

func round27Raw(t *testing.T, raw string, edit func(map[string]any, ProtocolContext, int)) (Transport, *int) {
	t.Helper()
	calls := 0
	tr := protocolTransportFunc(func(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
		calls++
		var c ProtocolContext
		if err := json.Unmarshal(req.Context, &c); err != nil {
			t.Fatal(err)
		}
		var a map[string]any
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			t.Fatal(err)
		}
		a["context_id"] = c.Turn.ContextID
		if edit != nil {
			edit(a, c, calls)
		}
		b, err := json.Marshal(a)
		return b, TransportUsage{}, err
	})
	return &ProtocolOptimizedTransport{Transport: tr}, &calls
}

func round27Food(a map[string]any) map[string]any {
	return a["operations"].([]any)[0].(map[string]any)["payload"].(map[string]any)["foods"].([]any)[0].(map[string]any)
}

func TestRound27StorageReplay(t *testing.T) {
	for _, name := range []string{"exact coffee", "unfiltered coffee", "zero energy drink", "salt", "supplement", "food volume without grams", "no amount", "sugar repair", "default brew", "name does not set brew"} {
		t.Run(name, func(t *testing.T) {
			h, e := executorHarness(t)
			e.Transport, _ = round27Raw(t, round27Coffee, func(a map[string]any, c ProtocolContext, call int) {
				f := round27Food(a)
				switch name {
				case "unfiltered coffee":
					f["l"] = []any{0, 0, 0, 0, 0, "unfiltered"}
				case "name does not set brew":
					f["l"] = []any{0, 0, 0, 0, 0, "filtered"}
				case "zero energy drink":
					f["l"] = 0
					f["item"] = "Water"
					f["nutrients"] = []any{0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
				case "salt":
					f["item"], f["kind"], f["portion_g"], f["volume_ml"] = "Salt", "food", .5, nil
					f["nutrients"] = []any{0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
				case "supplement":
					f["item"], f["kind"], f["portion_g"], f["volume_ml"] = "Supplement", "supplement", nil, nil
				case "food volume without grams":
					f["item"], f["kind"] = "Soup", "food"
				case "no amount":
					f["portion_g"], f["volume_ml"] = nil, nil
				case "default brew":
					f["l"] = []any{nil, nil, nil, nil, nil, "unknown"}
				case "sugar repair":
					f["nutrients"].([]any)[7] = 1
					if call == 2 {
						f["nutrients"].([]any)[7] = 0
					}
				}
			})
			result := executorRun(t, e, executorRequest(h, "coffee", "Log that I had a bialetti coffee"))
			if len(result.Receipt.Changes) != 1 {
				t.Fatal(result.Receipt)
			}
			got := result.Receipt.Changes[0].After
			if got == nil || got.Kcal != 0 || got.PortionG != nil && name != "salt" {
				t.Fatal(got)
			}
			brew := ""
			if got.Levers != nil && got.Levers.BrewMethod != nil {
				brew = *got.Levers.BrewMethod
			}
			want := map[string]string{"unfiltered coffee": "unfiltered", "name does not set brew": "filtered", "default brew": "unknown"}[name]
			if brew != want {
				t.Fatalf("brew=%s want=%s", brew, want)
			}
			response, err := e.protocolTurnResponse(context.Background(), result)
			if err != nil || len(response.Log.Items) != 1 {
				t.Fatal(err, response.Log)
			}
		})
	}
}

func TestRound27EggsLiveReplay(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(fmt.Sprint("accept=", accept), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			f := executorFood("Scrambled eggs")
			f.PortionG = gp(150.0)
			f.Nutrients = turnproto.Nutrients{Kcal: 216, ProteinG: 18.9, CarbsG: 1.1, FatG: 14.4, SatFatG: 4.8, NetCarbsG: gp(1.1), FiberG: gp(0.0), SugarG: gp(.6)}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
			seed := executorRun(t, e, executorRequest(h, "seed", "three eggs"))
			h.clk.Add(time.Second)
			e.Transport, _ = round27Raw(t, round27Eggs, func(a map[string]any, c ProtocolContext, _ int) {
				ref := executorTarget(t, c, "Scrambled eggs")
				target := a["operations"].([]any)[0].(map[string]any)["payload"].(map[string]any)["target"].(map[string]any)
				target["item_id"], target["version"] = ref.ItemID, ref.Version
			})
			req := executorRequest(h, "eggs", "4x eggs and a little bit of butter and salt (photo of the same eggs, seconds later)")
			photo := testJPEG(100, 100)
			id, err := h.svc.photos.save(photo)
			if err != nil {
				t.Fatal(err)
			}
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: photo}}
			result := executorRun(t, e, req)
			if result.Receipt.Confirm == nil || result.Receipt.Confirm.Question != "Change Scrambled eggs from 150 g to 200 g? Log Salt (0.5 g, 0 kcal)?" {
				t.Fatalf("%+v", result.Receipt)
			}
			if protocolHasIntakeChanges(*result.Receipt) {
				t.Fatal("pending wrote food")
			}
			confirm := executorRequest(h, "confirm", "")
			confirm.Confirm = &ProtocolConfirm{PendingID: result.Receipt.Confirm.PendingID, Accept: accept}
			done := executorRun(t, e, confirm)
			if protocolHasIntakeChanges(*done.Receipt) != accept {
				t.Fatal(done.Receipt)
			}
			h.svc.renderReady(context.Background(), seed.Receipt.Entry.Date)
			reader := ProtocolServiceReader{Service: h.svc}
			day, err := reader.ProtocolDay(context.Background(), seed.Receipt.Entry.Date)
			if err != nil {
				t.Fatal(err)
			}
			items := []ProtocolItem{}
			for _, it := range day.Items {
				if it.Name == "Scrambled eggs" {
					items = append(items, it)
				}
			}
			want := 150.0
			if accept {
				want = 200
			}
			if len(items) != 1 || items[0].Effective.PortionG == nil || *items[0].Effective.PortionG != want {
				t.Fatal(items)
			}
		})
	}
}

func TestRound27TwinUndoReplay(t *testing.T) {
	for _, mode := range []string{"accept", "refuse", "tie", "verifiable other", "stale"} {
		t.Run(mode, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			for i, amount := range []float64{125, 250} {
				f := executorFood("skyr")
				f.PortionG = gp(amount)
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
				executorRun(t, e, executorRequest(h, fmt.Sprint("seed", i), fmt.Sprint(amount, " g skyr")))
				if mode != "tie" {
					h.clk.Add(time.Second)
				}
			}
			var newest string
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				var ref turnproto.ItemRef
				for _, d := range c.Days.Items {
					for _, it := range d.Items {
						if it.Name != "skyr" {
							continue
						}
						if *it.Effective.PortionG == 125 {
							ref = turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, Disambiguator: &turnproto.Disambiguator{Kind: "amount", Value: "125 g", UserSpan: "125 g"}}
						} else {
							newest = it.ItemID
						}
					}
				}
				if mode == "verifiable other" {
					ref.Disambiguator.Value = "250 g"
					ref.Disambiguator.UserSpan = "250 g"
				}
				if mode == "stale" {
					ref.Version = "stale"
				}
				return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: ref}}}
			}, &calls)
			text := "undo that"
			if mode == "verifiable other" {
				text = "remove the 250 g skyr"
			}
			out := executorRun(t, e, executorRequest(h, "undo", text))
			if mode == "tie" || mode == "verifiable other" || mode == "stale" {
				if out.Receipt.Confirm != nil || len(out.Receipt.Ask) != 1 || len(out.Receipt.Ask[0].Choices) != 2 {
					t.Fatal(out.Receipt)
				}
				return
			}
			if out.Receipt.Confirm == nil || !strings.HasPrefix(out.Receipt.Confirm.Question, "Remove skyr (250 g) logged at ") {
				t.Fatal(out.Receipt)
			}
			if protocolHasIntakeChanges(*out.Receipt) {
				t.Fatal("pending changed food")
			}
			req := executorRequest(h, "confirm", "")
			req.Confirm = &ProtocolConfirm{PendingID: out.Receipt.Confirm.PendingID, Accept: mode == "accept"}
			done := executorRun(t, e, req)
			if mode == "accept" {
				if len(done.Receipt.Changes) != 1 || done.Receipt.Changes[0].ItemID != newest {
					t.Fatal(done.Receipt)
				}
			} else if protocolHasIntakeChanges(*done.Receipt) || done.Receipt.FixedReply != "Cancelled. Nothing changed." {
				t.Fatal(done.Receipt)
			}
		})
	}
}

func TestRound27ReplyGoldens(t *testing.T) {
	pizza := executorFood("pizza margherita")
	pizza.PortionG = gp(200.0)
	pizza.Nutrients = turnproto.Nutrients{Kcal: 520, ProteinG: 22, CarbsG: 66, FatG: 18, SatFatG: 8, NetCarbsG: gp(62.0), FiberG: gp(4.0), SugarG: gp(6.0)}
	larger := pizza
	larger.PortionG = gp(300.0)
	larger.Nutrients = turnproto.Nutrients{Kcal: 780, ProteinG: 33, CarbsG: 99, FatG: 27, SatFatG: 12, NetCarbsG: gp(93.0), FiberG: gp(6.0), SugarG: gp(9.0)}
	direct := pizza
	direct.ProteinG = 30
	changed := ProtocolChange{Kind: turnproto.FixKind, ItemID: "pizza", Before: &pizza, After: &larger, RowIDs: []string{"row"}}
	moved := ProtocolChange{Kind: turnproto.MoveKind, ItemID: "new", PreviousItemID: "pizza", Before: &larger, After: &larger, PreviousDate: "2026-11-25", Date: "2026-11-24"}
	roast := executorFood("Roast chicken meat and skin")
	roast.PortionG = gp(600.0)
	roast.Nutrients = turnproto.Nutrients{Kcal: 1434, ProteinG: 168, CarbsG: 0, FatG: 82, SatFatG: 23, NetCarbsG: gp(0.0), FiberG: gp(0.0)}
	smaller := roast
	smaller.PortionG = gp(250.0)
	smaller.Nutrients = turnproto.Nutrients{Kcal: 597.5, ProteinG: 70, CarbsG: 0, FatG: 34.2, SatFatG: 9.6, NetCarbsG: gp(0.0), FiberG: gp(0.0)}
	for _, tc := range []struct {
		name    string
		changes []ProtocolChange
		want    string
	}{
		{"log", []ProtocolChange{{Kind: turnproto.AddKind, After: &pizza}}, "Logged pizza margherita (200 g, 520 kcal)."},
		{"relog", []ProtocolChange{{Kind: turnproto.RelogKind, After: &pizza}}, "Relogged pizza margherita (200 g, 520 kcal)."},
		{"portion", []ProtocolChange{changed}, "Changed pizza margherita from 200 g (520 kcal) to 300 g (780 kcal)."},
		{"rounded scaling", []ProtocolChange{{Kind: turnproto.FixKind, Before: &roast, After: &smaller}}, "Changed Roast chicken meat and skin from 600 g (1434 kcal) to 250 g (598 kcal)."},
		{"direct nutrient", []ProtocolChange{{Kind: turnproto.FixKind, Before: &pizza, After: &direct}}, "Changed pizza margherita: protein 22 g to 30 g."},
		{"move", []ProtocolChange{moved}, "Moved pizza margherita to yesterday."},
		{"combined", []ProtocolChange{changed, moved}, "Changed pizza margherita from 200 g (520 kcal) to 300 g (780 kcal) and moved it to yesterday."},
		{"remove", []ProtocolChange{{Kind: turnproto.RemoveKind, Before: &pizza, Date: "2026-11-25"}}, "Removed pizza margherita (200 g, 520 kcal)."},
		{"unchanged", []ProtocolChange{{Kind: turnproto.FixKind, Before: &pizza, After: &pizza}}, "Kept pizza margherita unchanged."},
		{"multiple", []ProtocolChange{{Kind: turnproto.AddKind, After: &pizza}, {Kind: turnproto.AddKind, After: &roast}}, "Logged pizza margherita (200 g, 520 kcal). Logged Roast chicken meat and skin (600 g, 1434 kcal)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ProtocolReceipt{Turn: ProtocolTurn{Date: "2026-11-25"}, Changes: tc.changes}
			if got := protocolConfirmation(r); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
	for _, tc := range []struct{ date, today, want string }{{"2026-11-24", "2026-11-25", "yesterday"}, {"2026-11-24", "2026-11-27", "Tue 24 Nov"}, {"2026-11-25", "2026-11-25", "today"}, {"2026-11-26", "2026-11-25", "tomorrow"}} {
		t.Run(tc.want, func(t *testing.T) {
			if got := protocolDayWords(tc.date, tc.today); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestRound27QuestionAndUndoGoldens(t *testing.T) {
	f := executorFood("Scrambled eggs")
	f.PortionG = gp(150.0)
	after := f
	after.PortionG = gp(200.0)
	at := time.Date(2026, 11, 25, 21, 44, 0, 0, time.UTC)
	skyr := executorFood("skyr")
	skyr.PortionG = gp(250.0)
	for _, tc := range []struct {
		name string
		run  func() string
		want string
	}{
		{"confirmation", func() string {
			return protocolPendingQuestionText(ProtocolReceipt{Changes: []ProtocolChange{{Kind: turnproto.FixKind, Before: &f, After: &after}}})
		}, "Change Scrambled eggs from 150 g to 200 g?"},
		{"remove confirmation", func() string {
			return protocolPendingQuestionText(ProtocolReceipt{Turn: ProtocolTurn{TZ: "UTC"}, Changes: []ProtocolChange{{Kind: turnproto.RemoveKind, Before: &skyr, BeforeAt: &at}}})
		}, "Remove skyr (250 g) logged at 21:44?"},
		{"undo", func() string {
			return protocolRevertSummary(ProtocolReceipt{Changes: []ProtocolChange{{Kind: turnproto.AddKind, After: &skyr, RowIDs: []string{"row"}}}})
		}, "Removed skyr (250 g)."},
		{"refusal", func() string {
			return protocolRawRefusal([]byte(`{"operations":[{"kind":"remove","payload":{"target":{"item_id":"i"}}}]}`), true)
		}, "Please send the removal or move request as text without a photo."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.run(); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
	for _, count := range []int{0, 1, 2} {
		t.Run(fmt.Sprint("choices=", count), func(t *testing.T) {
			ask := turnproto.Ask{Purpose: "clarify", Missing: []string{"item"}}
			r := protocolReplyRenderer{receipt: ProtocolReceipt{ChoiceLabels: map[string]string{"a": "skyr (125 g) at 21:44", "b": "skyr (250 g) at 21:44"}}}
			for _, id := range []string{"a", "b"}[:count] {
				ask.Choices = append(ask.Choices, turnproto.Choice{ItemID: id})
			}
			r.receipt.Ask = []turnproto.Ask{ask}
			want := "Please identify the item and the change you want."
			if count == 2 {
				want = "Which item? skyr (125 g) at 21:44; skyr (250 g) at 21:44."
			}
			if got := r.question("choose_item"); got != want {
				t.Fatal(got)
			}
		})
	}
}

func TestRound27RendererDetails(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*turnproto.Food, *turnproto.Food)
		want string
	}{
		{"brew", func(b, a *turnproto.Food) {
			b.Kind = "drink"
			a.Kind = "drink"
			b.Levers = &turnproto.LegacyLevers{BrewMethod: gp("unknown")}
			a.Levers = &turnproto.LegacyLevers{BrewMethod: gp("unfiltered")}
		}, "Changed Food: brew method unknown to unfiltered."},
		{"fibre", func(b, a *turnproto.Food) { a.FiberG = gp(5.0) }, "Changed Food: fibre 2 g to 5 g."},
		{"sat fat", func(b, a *turnproto.Food) { a.SatFatG = 2 }, "Changed Food: saturated fat 1 g to 2 g."},
		{"unknown", func(b, a *turnproto.Food) { b.FiberG = nil; a.FiberG = gp(5.0) }, "Changed Food: fibre unknown to 5 g."},
		{"rename", func(b, a *turnproto.Food) { a.Item = "Beans" }, "Changed Beans: renamed from Food."},
		{"quoted name", func(b, a *turnproto.Food) { b.Item = `Rice "special"`; a.Item = b.Item; a.ProteinG = 20 }, `Changed "Rice \"special\"": protein 10 g to 20 g.`},
		{"amountless removal", func(b, a *turnproto.Food) { b.PortionG = nil }, "Removed Food (100 kcal)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := executorFood("Food"), executorFood("Food")
			tc.edit(&before, &after)
			c := ProtocolChange{Kind: turnproto.FixKind, Before: &before, After: &after}
			if tc.name == "amountless removal" {
				c.Kind = turnproto.RemoveKind
				c.After = nil
			}
			if got := protocolConfirmation(ProtocolReceipt{Changes: []ProtocolChange{c}}); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
	for _, tc := range []struct{ template, reason, want string }{
		{"choose_date", "date", "Which date?"}, {"choose_amount", "amount", "What amount?"}, {"supply_photo", "photo", "Please provide the photo."}, {"choose_source", "source", "Which source?"}, {"choose_plan", "plan", "Which plan?"}, {"confirm_duplicate", "duplicate", "Was this another serving?"},
	} {
		t.Run(tc.template, func(t *testing.T) {
			r := protocolReplyRenderer{receipt: ProtocolReceipt{Ask: []turnproto.Ask{{Purpose: "clarify", Missing: []string{tc.reason}}}}}
			if got := r.question(tc.template); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestRound27ScaledVersusDirect(t *testing.T) {
	for _, proportional := range []bool{false, true} {
		t.Run(fmt.Sprint(proportional), func(t *testing.T) {
			before, after := executorFood("Food"), executorFood("Food")
			after.PortionG = gp(200.0)
			after.ProteinG = 20.1
			c := ProtocolChange{Kind: turnproto.FixKind, Before: &before, After: &after, Proportional: proportional}
			want := "Changed Food from 100 g (100 kcal) to 200 g (100 kcal)"
			if !proportional {
				want += ": protein 10 g to 20.1 g"
			}
			if got := protocolConfirmation(ProtocolReceipt{Changes: []ProtocolChange{c}}); got != want+"." {
				t.Fatal(got)
			}
		})
	}
}

func TestRound27UndoOneSentencePerItem(t *testing.T) {
	for _, combined := range []bool{false, true} {
		t.Run(fmt.Sprint(combined), func(t *testing.T) {
			before, after := executorFood("Rice"), executorFood("Rice")
			after.PortionG = gp(200.0)
			changes := []ProtocolChange{{Kind: turnproto.FixKind, ItemID: "old", Before: &before, After: &after, Date: "2026-11-25", RowIDs: []string{"fix"}}}
			if combined {
				changes = append(changes, ProtocolChange{Kind: turnproto.MoveKind, ItemID: "new", PreviousItemID: "old", Before: &after, After: &after, Date: "2026-11-24", PreviousDate: "2026-11-25", RowIDs: []string{"move"}})
			}
			got := protocolRevertSummary(ProtocolReceipt{Turn: ProtocolTurn{Date: "2026-11-25"}, Changes: changes})
			if got != "Restored Rice to 100 g (100 kcal) for today." {
				t.Fatal(got)
			}
		})
	}
}
