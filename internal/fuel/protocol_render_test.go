package fuel

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func replyGuard(t *testing.T, out ProtocolRenderedReply) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		value any
		table compat57Table
	}{{"log", out.Log, compat57Log}, {"entry", out.Entry, compat57Entry}} {
		raw, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err = json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		for _, issue := range compat57Check(obj, tc.table) {
			t.Errorf("%s: %s", tc.name, issue)
		}
	}
	replyEqual(t, "log and polling blocks", out.Log.Blocks, out.Entry.Blocks)
	replyEqual(t, "log and polling items", out.Log.Items, out.Entry.Items)
}

func replyRender(t *testing.T, r ProtocolReceipt, s ProtocolReplySnapshot) ProtocolRenderedReply {
	t.Helper()
	out, err := RenderProtocolReply(r, s)
	if err != nil {
		t.Fatal(err)
	}
	replyGuard(t, out)
	return out
}

func replySnapshot(t *testing.T, h *harness, r ProtocolReceipt) ProtocolReplySnapshot {
	t.Helper()
	h.svc.renderReady(context.Background(), r.Entry.Date)
	snap, err := h.svc.snapshotFor(r.Entry.Date)
	if err != nil {
		t.Fatal(err)
	}
	return ProtocolReplySnapshot{Snapshot: snap, Items: h.svc.itemStates(r.Entry)}
}

func replyEqual(t *testing.T, label string, a, b any) {
	t.Helper()
	canonical := func(v any) any {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var x any
		if err = json.Unmarshal(raw, &x); err != nil {
			t.Fatal(err)
		}
		executorScrub(x)
		return x
	}
	av, bv := canonical(a), canonical(b)
	if !reflect.DeepEqual(av, bv) {
		aa, _ := json.Marshal(av)
		bb, _ := json.Marshal(bv)
		t.Fatalf("%s differs\nlegacy %s\nprotocol %s", label, aa, bb)
	}
}

// Production chat uses turn-bound handlers. Compare its final entry response.
func TestProtocolRenderLegacyEquivalence(t *testing.T) {
	for _, kind := range []string{"add", "fix", "remove", "move", "relog", "save_dishes", "save_add"} {
		t.Run(kind, func(t *testing.T) {
			legacy := spreadHarness(t, true)
			h, e := executorHarness(t)
			f := executorFood("Rice")
			var oldA, oldB LogResponse
			if kind == "fix" || kind == "remove" || kind == "move" || kind == "relog" {
				oldA = executorLegacyLog(t, legacy, f)
				oldB = executorLegacyLog(t, h, f)
			}
			legacy.clk.Add(11 * time.Minute)
			h.clk.Add(11 * time.Minute)
			entry := Entry{ID: newID("en_"), Date: legacy.svc.today(), EatenAt: legacy.clk.Now(), CreatedAt: legacy.clk.Now(), Intent: "question", PhotoIDs: []string{}, Chat: chatAgent, Agent: agentDone, AgentText: "Done."}
			req := executorRequest(h, "reply-equivalence", "change selected food")
			if len(oldB.Items) > 0 {
				req.Context.SelectedItemIDs = []string{oldB.Items[0].ItemID}
			}
			photo := testJPEG(100, 100)
			if kind == "save_dishes" || kind == "save_add" {
				id, err := legacy.svc.photos.save(photo)
				if err != nil {
					t.Fatal(err)
				}
				entry.PhotoIDs = []string{id}
				id, err = h.svc.photos.save(photo)
				if err != nil {
					t.Fatal(err)
				}
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: photo}}
				if kind == "save_dishes" {
					entry.IntentHint = "later"
					req.Context.Turn.Mode = "later"
				}
			}
			if err := legacy.svc.journal.Append(journalRec{T: "txn", Entry: &entry}); err != nil {
				t.Fatal(err)
			}
			turn := legacy.svc.turnOpen(entry, legacy.clk.Now())
			defer legacy.svc.turnClose(turn)
			var mi ModelItem
			_ = protocolCopyJSON(f, &mi)
			dish := turnproto.Dish{Name: f.Item, Kind: f.Kind, PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: f.Nutrients.DishValues()}
			key := recentKey(f.Kind, f.Item, f.PortionG, f.VolumeML)
			if kind == "relog" {
				req.Context.SelectedRecentKeys = []string{key}
			}
			switch kind {
			case "add":
				localCheck(t, spreadAgent(legacy, turn, "/fuel/items", map[string]any{"client_id": "reply-legacy-add", "items": []ModelItem{mi}}))
			case "fix":
				localCheck(t, spreadAgent(legacy, turn, "/fuel/fix", map[string]any{"client_id": "reply-legacy-fix", "item_id": oldA.Items[0].ItemID, "portion_g": 50}))
			case "remove":
				localCheck(t, spreadAgent(legacy, turn, "/fuel/undo", map[string]any{"client_id": "reply-legacy-undo", "item_id": oldA.Items[0].ItemID}))
			case "move":
				localCheck(t, spreadAgent(legacy, turn, "/fuel/move", map[string]any{"client_id": "reply-legacy-move", "item_id": oldA.Items[0].ItemID, "day": "yesterday"}))
			case "relog":
				localCheck(t, spreadAgent(legacy, turn, "/fuel/relog", map[string]any{"client_id": "reply-legacy-relog", "key": key, "scale": 1.5}))
			case "save_dishes", "save_add":
				var d Dish
				_ = protocolCopyJSON(dish, &d)
				rec := spreadAgent(legacy, turn, "/fuel/spreads", map[string]any{"client_id": "reply-legacy-save", "title": "Meal", "dishes": []Dish{d}})
				localCheck(t, rec)
				var saved struct {
					Spread Spread `json:"spread"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &saved)
				if kind == "save_add" {
					var item map[string]any
					_ = protocolCopyJSON(mi, &item)
					item["spread_id"], item["dish_id"], item["unit_count"] = saved.Spread.ID, "d1", 1
					localCheck(t, spreadAgent(legacy, turn, "/fuel/items", map[string]any{"client_id": "reply-legacy-bound", "items": []any{item}}))
				}
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch kind {
				case "add":
					return []turnproto.Operation{executorAdd(c, f, "add")}
				case "fix":
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, f.Item), "portion_g", 50, nil)}
				case "remove":
					return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, f.Item)}}}
				case "move":
					return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{executorTarget(t, c, f.Item)}, When: turnproto.When{Date: "2026-09-30"}}}}
				case "relog":
					for _, recent := range c.Recent.Items {
						if recentKey("food", recent.Item.Name, recent.Item.Effective.PortionG, recent.Item.Effective.VolumeML) == key {
							return []turnproto.Operation{{OpID: "relog", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "recent", Key: recent.Key, Version: recent.Version}, Scale: 1.5, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{}}}}
						}
					}
				default:
					ops := []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{dish}}}}
					if kind == "save_add" {
						op := executorAdd(c, f, "add")
						a := op.Payload.(turnproto.Add)
						a.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
						op.Payload = a
						ops = append(ops, op)
					}
					return ops
				}
				t.Fatal("no operation")
				return nil
			}, &calls)
			result := executorRun(t, e, req)
			out := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			legacyEntry := decode[entryResponse](t, legacy.get("/fuel/entry/"+entry.ID))
			old, _ := legacy.svc.buildLogResponse(entry)
			replyGuard(t, ProtocolRenderedReply{Log: old, Entry: legacyEntry})
			blocks := out.Log.Blocks
			if kind != "save_dishes" {
				if last := blocks[len(blocks)-1]; last.Type != "undo" || last.TurnID != result.TurnID {
					t.Fatalf("missing undo block: %+v", last)
				}
				blocks = blocks[:len(blocks)-1]
			}
			if len(old.Blocks) != len(blocks) {
				t.Fatalf("block lengths %v != %v", old.Blocks, out.Log.Blocks)
			}
			for i, b := range old.Blocks {
				if b.Type != out.Log.Blocks[i].Type {
					t.Fatalf("block %d: %s != %s", i, b.Type, out.Log.Blocks[i].Type)
				}
				if b.Type != "text" {
					replyEqual(t, "block", b, out.Log.Blocks[i])
				}
			}
			replyEqual(t, "item cards", old.Items, out.Log.Items)
			lead := out.Log.Blocks[0].Text
			expected := map[string]string{"add": "Logged \"Rice\" (100 g, 100 kcal).", "fix": "Changed \"Rice\" from 100 g (100 kcal) to 50 g (50 kcal). \"Rice\" carbs_g: 10 to 5, fat_g: 2 to 1, fiber_g: 2 to 1, kcal: 100 to 50, net_carbs_g: 8 to 4, portion_g: 100 to 50, protein_g: 10 to 5 and sat_fat_g: 1 to 0.5.", "remove": "Removed \"Rice\" (100 g, 100 kcal) from 2026-10-01.", "move": "Moved \"Rice\" from 2026-10-01 to 2026-09-30. Date and time: 2026-10-01T10:00:00Z to 2026-09-30T12:00:00+02:00.", "relog": "Relogged \"Rice\" (150 g, 150 kcal).", "save_dishes": "Saved 1 dish for later.", "save_add": "Logged Rice (100 g, 100 kcal)."}[kind]
			if lead != expected {
				t.Fatalf("lead %q != %q", lead, expected)
			}
		})
	}
}

func TestProtocolRenderPlanAndRouting(t *testing.T) {
	for _, tc := range []string{"plan", "mixed", "answer", "clarify", "scope", "identity", "no_food", "clinical", "clinical_food"} {
		t.Run(tc, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch tc {
				case "plan", "mixed":
					ops := []turnproto.Operation{{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Lunch", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{executorFood("Rice"), executorFood("Beans")}}}}
					if tc == "mixed" {
						ops = append(ops, executorAdd(c, executorFood("Toast"), "add"))
					}
					return ops
				case "clinical_food":
					return []turnproto.Operation{executorAdd(c, executorFood("Rice"), "add")}
				default:
					purpose := tc
					if tc == "clinical" {
						purpose = "answer"
					}
					ask := turnproto.Ask{Purpose: purpose, Choices: []turnproto.Choice{}, Missing: []string{}}
					if tc == "clarify" {
						ask.Missing = []string{"amount"}
					}
					return []turnproto.Operation{{OpID: "ask", Kind: turnproto.AskKind, Payload: ask}}
				}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "reply-routing", "question"))
			r := *result.Receipt
			if strings.HasPrefix(tc, "clinical") {
				r.Clinical = true
			}
			r.Reply = replyRawParts(t, replyTextPart("note", "values"))
			out := replyRender(t, r, replySnapshot(t, h, r))
			text := strings.Join(textBlocks(out.Log.Blocks), " ")
			want := map[string]string{"plan": "Nothing logged.", "mixed": "The planned items were not logged.", "answer": protocolNoAnswerText, "clarify": "What amount?", "scope": protocolScopeText, "identity": "This turn uses \"fake\" model \"test\".", "no_food": noFoodText, "clinical": chatClinicalNoLog, "clinical_food": "Logged \"Rice\" (100 g, 100 kcal)."}[tc]
			if !strings.Contains(text, want) {
				t.Fatalf("%q missing %q", text, want)
			}
			if tc == "plan" || tc == "mixed" {
				for _, wanted := range []string{"That plan has 200 kcal, 20 g protein"} {
					if !strings.Contains(text, wanted) {
						t.Errorf("%q missing %q", text, wanted)
					}
				}
				texts := textBlocks(out.Log.Blocks)
				if got := texts[len(texts)-1]; got != want {
					t.Fatalf("plan ending %q", got)
				}
			}
			if tc == "clinical_food" && (strings.Contains(text, chatClinicalNoLog) || !strings.Contains(text, "please contact a clinician")) {
				t.Fatal(text)
			}
		})
	}
}

func TestProtocolRenderRejectsIncompleteInputs(t *testing.T) {
	for _, tc := range []string{"schema", "turn", "failed", "pending", "date", "missing_card", "foreign_card"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			switch tc {
			case "schema":
				r.Schema = "other"
			case "turn":
				r.TurnID = "other"
			case "failed":
				r.Entry.Failed = true
			case "pending":
				r.Entry.Agent = agentPending
			case "date":
				s.Snapshot.Date = "2020-01-01"
			case "missing_card":
				r.Entry.ItemIDs = []string{"missing"}
			case "foreign_card":
				r.Entry.ItemIDs = []string{"foreign"}
				s.Items = []ItemState{{ItemID: "foreign", EntryID: "other"}}
			}
			if _, err := RenderProtocolReply(r, s); err == nil {
				t.Fatal("accepted incomplete render input")
			}
		})
	}
}

func TestProtocolRenderLanguageAndNumbers(t *testing.T) {
	for _, text := range []string{"I ate rice", "Ich habe Reis gegessen", "999999 calories have been logged"} {
		t.Run(text, func(t *testing.T) {
			r, s := replyFixture(t)
			f := executorFood("Rice")
			r.Entry.UserText = text
			r.Entry.Transcript = &text
			r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, OpID: "add", ItemID: "rice", Date: r.Entry.Date, After: &f}}
			r.Reply = json.RawMessage(`{"parts":[{"kind":"note","template":"values","text":"Logged 999999 kcal.","refs":[]}],"widgets":[]}`)
			out := replyRender(t, r, s)
			if out.Log.Blocks[0].Text != "Logged \"Rice\" (100 g, 100 kcal)." {
				t.Fatal(out.Log.Blocks)
			}
			if len(out.Dropped) == 0 {
				t.Fatal("accepted invented number")
			}
			widget, ok := widgetOf(out.Log.Blocks)
			if !ok {
				t.Fatal("no widget")
			}
			added := widget.Data.(map[string]any)["added"].(map[string]*float64)
			if *added["kcal"] != 100 || *added["protein_g"] != 10 {
				t.Fatal(added)
			}
		})
	}
}

func TestProtocolRenderNetChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		want float64
	}{{"add", 100}, {"fix", -50}, {"remove", -100}, {"move_out", -100}, {"move_in", 100}, {"move_unchanged", 0}, {"fix_move", -100}, {"add_remove", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := replyFixture(t)
			f := executorFood("Rice")
			half := f
			half.Kcal = 50
			half.ProteinG = 5
			date := r.Entry.Date
			other := "2026-09-30"
			fix := ProtocolChange{Kind: turnproto.FixKind, Date: date, Before: &f, After: &half}
			move := ProtocolChange{Kind: turnproto.MoveKind, Date: other, PreviousDate: date, Before: &f, After: &f}
			add := ProtocolChange{Kind: turnproto.AddKind, Date: date, After: &f}
			remove := ProtocolChange{Kind: turnproto.RemoveKind, Date: date, Before: &f}
			switch tc.name {
			case "add":
				r.Changes = []ProtocolChange{add}
			case "fix":
				r.Changes = []ProtocolChange{fix}
			case "remove":
				r.Changes = []ProtocolChange{remove}
			case "move_out":
				r.Changes = []ProtocolChange{move}
			case "move_in":
				move.Date, move.PreviousDate = date, other
				r.Changes = []ProtocolChange{move}
			case "move_unchanged":
				move.Date = date
				r.Changes = []ProtocolChange{move}
			case "fix_move":
				move.Before, move.After = &half, &half
				r.Changes = []ProtocolChange{fix, move}
			case "add_remove":
				r.Changes = []ProtocolChange{add, remove}
			}
			out := replyRender(t, r, s)
			widget, ok := widgetOf(out.Log.Blocks)
			if !ok {
				t.Fatal("no widget")
			}
			added := widget.Data.(map[string]any)["added"].(map[string]*float64)
			if added["kcal"] == nil || *added["kcal"] != tc.want {
				t.Fatalf("%v want %v", added, tc.want)
			}
		})
	}
}

func TestProtocolRenderUnchangedAndUnknown(t *testing.T) {
	for _, tc := range []string{"unchanged_fix", "unchanged_move", "unknown_macro", "other_day", "multiple_saved"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			f := executorFood("Rice")
			switch tc {
			case "unchanged_fix":
				r.Changes = []ProtocolChange{{Kind: turnproto.FixKind, Date: r.Entry.Date, Before: &f, After: &f}}
			case "unchanged_move":
				r.Changes = []ProtocolChange{{Kind: turnproto.MoveKind, Date: r.Entry.Date, Before: &f, After: &f}}
			case "unknown_macro":
				f.FiberG = nil
				r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: r.Entry.Date, After: &f}}
			case "other_day":
				r.Changes = []ProtocolChange{{Kind: turnproto.AddKind, Date: "2026-09-30", After: &f}}
			case "multiple_saved":
				sp := testSpread()
				sp.ID = "sp_test"
				sp.Dishes = append(sp.Dishes, sp.Dishes[0])
				sp.Dishes[0].ID = "d1"
				sp.Dishes[1].ID = "d2"
				r.Spreads = []Spread{sp}
				r.Turn.Mode = "later"
				r.Changes = []ProtocolChange{{Kind: turnproto.SaveDishesKind, SpreadID: sp.ID}}
			}
			out := replyRender(t, r, s)
			text := out.Log.Blocks[0].Text
			if strings.HasPrefix(tc, "unchanged") && !strings.Contains(text, "unchanged") {
				t.Fatal(text)
			}
			if tc == "other_day" && !strings.Contains(text, "for 2026-09-30") {
				t.Fatal(text)
			}
			if tc == "multiple_saved" && text != "Saved 2 dishes for later." {
				t.Fatal(text)
			}
			if tc == "unknown_macro" {
				w, _ := widgetOf(out.Log.Blocks)
				added := w.Data.(map[string]any)["added"].(map[string]*float64)
				if added["fiber_g"] != nil {
					t.Fatal("unknown became zero")
				}
			}
		})
	}
}

func TestProtocolConfirmationAmounts(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		grams, ml  *float64
		amount     string
	}{
		{"food", "food", protocolFloat(100), nil, "100 g"},
		{"drink", "drink", nil, protocolFloat(250), "250 ml"},
		{"drink volume first", "drink", protocolFloat(100), protocolFloat(150), "150 ml"},
		{"unknown", "supplement", nil, nil, "amount unspecified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := executorFood("Food")
			f.Kind, f.PortionG, f.VolumeML = tc.kind, tc.grams, tc.ml
			for _, kind := range []turnproto.Kind{turnproto.AddKind, turnproto.RelogKind} {
				text := protocolConfirmation(ProtocolReceipt{Changes: []ProtocolChange{{Kind: kind, After: &f}}})
				for _, want := range []string{`"Food"`, tc.amount, "100 kcal"} {
					if !strings.Contains(text, want) {
						t.Fatalf("missing %q: %s", want, text)
					}
				}
			}
		})
	}
}
