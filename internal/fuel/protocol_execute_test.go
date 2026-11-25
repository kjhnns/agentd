package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type protocolTransportFunc func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error)

func (f protocolTransportFunc) Call(c context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
	return f(c, r)
}

func executorHarness(t *testing.T) (*harness, *ProtocolExecutor) {
	t.Helper()
	h := newLocalHarness(t)
	db, err := sqlstore.Open(h.svc.o.StorePath, sqlstore.WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := &ProtocolServiceReader{Service: h.svc, Plans: ProtocolPlanStore{Store: db}}
	return h, &ProtocolExecutor{Service: h.svc, Store: db, Readers: r.Readers()}
}
func executorRequest(h *harness, id, text string) ProtocolExecuteRequest {
	return ProtocolExecuteRequest{ClientID: id, Context: ProtocolContextRequest{Turn: ProtocolTurn{StateRevision: "test", ReceivedAt: h.clk.Now(), EffectiveAt: h.clk.Now(), TZ: "Europe/Zurich", Mode: "auto", Via: "app", Provider: "fake", Model: "test"}, Message: ProtocolMessage{Text: text}}}
}
func executorFood(name string) turnproto.Food {
	return turnproto.Food{Item: name, Kind: "food", PortionG: protocolFloat(100), PortionBasis: "stated", FoodClass: "other", Nutrients: turnproto.Nutrients{Kcal: 100, ProteinG: 10, CarbsG: 10, FatG: 2, SatFatG: 1, NetCarbsG: protocolFloat(8), FiberG: protocolFloat(2)}, Custom: map[string]*float64{}, Assumption: "none"}
}
func executorAnswer(t *testing.T, fn func(ProtocolContext) []turnproto.Operation, calls *int) Transport {
	return protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
		*calls++
		var c ProtocolContext
		if err := json.Unmarshal(r.Context, &c); err != nil {
			t.Fatal(err)
		}
		if len(r.Instructions) > 12*1024 || len(r.Schema) == 0 {
			t.Fatal("missing bounded instructions/schema")
		}
		a := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: fn(c), Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
		raw, err := json.Marshal(a)
		return raw, TransportUsage{}, err
	})
}
func executorAdd(c ProtocolContext, f turnproto.Food, id string) turnproto.Operation {
	return turnproto.Operation{OpID: id, Kind: turnproto.AddKind, Payload: turnproto.Add{When: turnproto.When{Date: c.Turn.Date}, Item: f, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}
}
func executorRun(t *testing.T, e *ProtocolExecutor, r ProtocolExecuteRequest) ProtocolResult {
	t.Helper()
	out, err := e.Execute(context.Background(), r)
	if err != nil || out.State != sqlstore.TurnCommitted {
		t.Fatalf("execute state=%s failure=%+v err=%v", out.State, out.Failure, err)
	}
	return out
}

func TestProtocolExecutorAdmissionAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		good bool
	}{
		{"valid", "", true}, {"invalid_json", "{", false},
		{"outside_profile", `{"schema":"fuel.turn.answer/1","context_id":"x","clinical_topic":false,"operations":[{"op_id":"p","kind":"propose_goals","payload":{}}],"reply":{"parts":[],"widgets":[]}}`, false},
		{"outside_candidates", "target", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if tc.raw == "target" {
					return []turnproto.Operation{{OpID: "bad", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: turnproto.ItemRef{ItemID: "not_here", Version: "v", SelectorID: "s"}}}}
				}
				return []turnproto.Operation{executorAdd(c, executorFood("Test food"), "add")}
			}, &calls)
			if tc.raw != "" && tc.raw != "target" {
				e.Transport = protocolTransportFunc(func(context.Context, TransportRequest) (json.RawMessage, TransportUsage, error) {
					calls++
					return json.RawMessage(tc.raw), TransportUsage{}, nil
				})
			}
			req := executorRequest(h, "protocol-replay-1", "meal")
			result, err := e.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.good && result.State != sqlstore.TurnCommitted || !tc.good && result.State != sqlstore.TurnFailed {
				t.Fatalf("result %+v failure %+v", result, result.Failure)
			}
			replay, err := e.Execute(context.Background(), req)
			if err != nil || !replay.Replay || calls != 1 || string(replay.ReceiptJSON) != string(result.ReceiptJSON) {
				t.Fatalf("replay %+v calls %d err %v", replay, calls, err)
			}
			req.Context.Message.Text = "changed"
			if _, err = e.Execute(context.Background(), req); !errors.Is(err, sqlstore.ErrConflict) {
				t.Fatalf("conflict: %v", err)
			}
			if !tc.good {
				rows, err := h.svc.local.db.LocalValues(context.Background(), "")
				if err != nil || len(rows) != 0 {
					t.Fatalf("failed wrote %d rows: %v", len(rows), err)
				}
			}
		})
	}
}

func executorLegacyLog(t *testing.T, h *harness, foods ...turnproto.Food) LogResponse {
	t.Helper()
	items := []ModelItem{}
	for _, f := range foods {
		var mi ModelItem
		if err := protocolCopyJSON(f, &mi); err != nil {
			t.Fatal(err)
		}
		items = append(items, mi)
	}
	clinical := false
	out := ModelOutput{Intent: "log", Items: items, Widgets: []string{}, Corrections: []ModelCorrection{}, Targets: []ModelUndoTarget{}, ClinicalTopic: &clinical}
	raw, _ := json.Marshal(out)
	h.model.fn = func(ModelInput) string { return string(raw) }
	rec := h.logText(fmt.Sprintf("legacy-log-%d", len(h.svc.journal.Ops())), "meal")
	localCheck(t, rec)
	return decode[LogResponse](t, rec)
}

func executorCompareReads(t *testing.T, a, b *harness) {
	t.Helper()
	for _, path := range []string{"/fuel/day", "/fuel/day?date=2026-09-30", "/fuel/week", "/fuel/snapshot", "/fuel/recent"} {
		ar, br := a.get(path), b.get(path)
		if ar.Code != br.Code {
			t.Fatalf("%s status %d != %d: %s %s", path, ar.Code, br.Code, ar.Body, br.Body)
		}
		var av, bv any
		if err := json.Unmarshal(ar.Body.Bytes(), &av); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(br.Body.Bytes(), &bv); err != nil {
			t.Fatal(err)
		}
		executorScrub(av)
		executorScrub(bv)
		if !reflect.DeepEqual(av, bv) {
			aa, _ := json.Marshal(av)
			bb, _ := json.Marshal(bv)
			t.Fatalf("%s differs\nlegacy %s\nprotocol %s", path, aa, bb)
		}
	}
}
func executorScrub(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			switch k {
			case "id", "item_id", "entry_id", "row_key", "op_id", "revision", "created_at", "updated_at", "eaten_at", "last_used_at", "last_used", "source_item_id", "relog_of", "value_id", "spread_id", "photo_id", "photo_ids", "recalibrated_at", "generated_at":
				delete(x, k)
			default:
				executorScrub(y)
			}
		}
	case []any:
		for _, y := range x {
			executorScrub(y)
		}
		if len(x) > 0 {
			if first, ok := x[0].(map[string]any); ok && first["item"] != nil {
				sort.SliceStable(x, func(i, j int) bool {
					a, _ := json.Marshal(x[i])
					b, _ := json.Marshal(x[j])
					return string(a) < string(b)
				})
			}
		}
	}
}

func TestProtocolExecutorAddEquivalence(t *testing.T) {
	for _, count := range []int{1, 3} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			legacy, _ := executorHarness(t)
			h, e := executorHarness(t)
			foods := []turnproto.Food{}
			for i := 0; i < count; i++ {
				foods = append(foods, executorFood(fmt.Sprintf("Food %d", i)))
			}
			executorLegacyLog(t, legacy, foods...)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{}
				for i, f := range foods {
					ops = append(ops, executorAdd(c, f, fmt.Sprintf("a%d", i)))
				}
				return ops
			}, &calls)
			r := executorRun(t, e, executorRequest(h, "protocol-add", "meal"))
			if len(r.Receipt.Changes) != count || calls != 1 {
				t.Fatal("wrong count")
			}
			executorCompareReads(t, legacy, h)
		})
	}
}

func TestProtocolExecutorInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"size", len(ProtocolInstructions) < 12*1024}, {"no_person", !strings.Contains(ProtocolInstructions, "Joe")},
		{"no_long_dash", !strings.Contains(ProtocolInstructions, "\u2014")}, {"operation", strings.Contains(ProtocolInstructions, "save_dishes")},
		{"account_goals", strings.Contains(ProtocolInstructions, "account's active metric")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ok {
				t.Fatal(tc.name)
			}
		})
	}
}

func executorTarget(t *testing.T, c ProtocolContext, name string) turnproto.ItemRef {
	t.Helper()
	for _, d := range c.Days.Items {
		for _, it := range d.Items {
			if it.Name != name {
				continue
			}
			for _, sel := range c.Selectors.Items {
				if sel.Complete && len(sel.CandidateItemIDs) == 1 && sel.CandidateItemIDs[0] == it.ItemID {
					return turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: sel.SelectorID}
				}
			}
		}
	}
	t.Fatalf("no target %s in %+v", name, c.Selectors)
	return turnproto.ItemRef{}
}
func executorFix(c ProtocolContext, target turnproto.ItemRef, form string, v float64, revised *turnproto.Food) turnproto.Operation {
	change := turnproto.Change{Form: form, Value: protocolFloat(v), Revised: revised}
	if revised != nil {
		change.Value = nil
	}
	span := c.Message.Text
	return turnproto.Operation{OpID: "fix", Kind: turnproto.FixKind, Payload: turnproto.Fix{Target: target, Change: change, Evidence: turnproto.Evidence{Basis: "user_description", UserSpan: &span, PhotoIDs: []string{}}}}
}

func TestProtocolExecutorMutationEquivalence(t *testing.T) {
	for _, tc := range []struct {
		name, form string
		value      float64
		drink      bool
	}{
		{"portion", "portion_g", 50, false}, {"share", "share", .5, false}, {"grams_added", "portion_g_delta", 25, false},
		{"count_added", "count_delta", 1, false}, {"volume", "volume_ml", 100, true}, {"volume_added", "volume_ml_delta", 100, true},
		{"revision", "revised", 0, false}, {"remove", "remove", 0, false}, {"move", "move", 0, false},
		{"fix_add", "fix_add", 50, false}, {"fix_move", "fix_move", 50, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := executorHarness(t)
			b, e := executorHarness(t)
			f := executorFood("Test food")
			if tc.drink {
				f.Kind = "drink"
				f.PortionG = nil
				f.VolumeML = protocolFloat(250)
				f.CaffeineMG = protocolFloat(95)
				f.AlcoholG = protocolFloat(0)
			}
			oldA := executorLegacyLog(t, a, f)
			oldB := executorLegacyLog(t, b, f)
			a.clk.Add(time.Minute)
			b.clk.Add(time.Minute)
			form := tc.form
			var revised *turnproto.Food
			if form == "revised" {
				x := executorFood("Revised food")
				x.PortionG = protocolFloat(150)
				x.Kcal = 150
				x.ProteinG = 15
				x.CarbsG = 15
				x.FatG = 3
				x.SatFatG = 1.5
				x.NetCarbsG = protocolFloat(12)
				x.FiberG = protocolFloat(3)
				revised = &x
			}
			switch form {
			case "remove":
				localCheck(t, a.mutate("undo", "legacy-remove", oldA.Items[0].ItemID, nil))
			case "move":
				localCheck(t, a.post("/fuel/move", map[string]any{"client_id": "legacy-move", "item_id": oldA.Items[0].ItemID, "day": "yesterday"}))
			case "revised":
				var mr ModelRevised
				_ = protocolCopyJSON(*revised, &mr)
				raw, _ := json.Marshal(mr)
				a.model.fn = func(ModelInput) string { return corr(corrForm(oldA.Items[0].ItemID, `"revised":`+string(raw))) }
				localCheck(t, a.logText("legacy-revise", "re-estimate Test food"))
			default:
				legacyForm := form
				if form == "fix_add" || form == "fix_move" {
					legacyForm = "portion_g"
				}
				if strings.HasSuffix(legacyForm, "_delta") {
					a.model.fn = func(ModelInput) string {
						return corr(corrForm(oldA.Items[0].ItemID, fmt.Sprintf(`%q:%g`, legacyForm, tc.value)))
					}
					localCheck(t, a.logText("legacy-delta", "correct amount"))
				} else {
					localCheck(t, a.fix("legacy-fix", oldA.Items[0].ItemID, map[string]any{legacyForm: tc.value}))
				}
				if form == "fix_add" {
					executorLegacyLog(t, a, executorFood("Butter"))
				}
				if form == "fix_move" {
					localCheck(t, a.post("/fuel/move", map[string]any{"client_id": "legacy-move", "item_id": oldA.Items[0].ItemID, "day": "yesterday"}))
				}
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				target := executorTarget(t, c, "Test food")
				switch form {
				case "remove":
					return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: target}}}
				case "move":
					return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: "2026-09-30"}}}}
				case "fix_add":
					return []turnproto.Operation{executorFix(c, target, "portion_g", tc.value, nil), executorAdd(c, executorFood("Butter"), "add")}
				case "fix_move":
					return []turnproto.Operation{executorFix(c, target, "portion_g", tc.value, nil), {OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: "2026-09-30"}}}}
				default:
					return []turnproto.Operation{executorFix(c, target, form, tc.value, revised)}
				}
			}, &calls)
			req := executorRequest(b, "protocol-mutation", "change selected food")
			req.Context.SelectedItemIDs = []string{oldB.Items[0].ItemID}
			executorRun(t, e, req)
			executorCompareReads(t, a, b)
		})
	}
}

func TestProtocolExecutorRelogEquivalence(t *testing.T) {
	for _, scale := range []float64{.5, 1, 1.5, 2} {
		t.Run(fmt.Sprint(scale), func(t *testing.T) {
			a, _ := executorHarness(t)
			b, e := executorHarness(t)
			f := executorFood("Test food")
			executorLegacyLog(t, a, f)
			executorLegacyLog(t, b, f)
			a.clk.Add(11 * time.Minute)
			b.clk.Add(11 * time.Minute)
			key := recentKey(f.Kind, f.Item, f.PortionG, f.VolumeML)
			localCheck(t, a.post("/fuel/relog", map[string]any{"client_id": "legacy-repeat", "key": key, "scale": scale}))
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				for _, r := range c.Recent.Items {
					if r.Key == key {
						return []turnproto.Operation{{OpID: "again", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "recent", Key: key, Version: r.Version}, Scale: scale, When: turnproto.When{Date: c.Turn.Date}, Duplicate: turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}}}
					}
				}
				t.Fatal("missing recent")
				return nil
			}, &calls)
			req := executorRequest(b, "protocol-repeat", "repeat selected food")
			req.Context.SelectedRecentKeys = []string{key}
			executorRun(t, e, req)
			executorCompareReads(t, a, b)
		})
	}
}

func TestProtocolExecutorGuardAndStateChange(t *testing.T) {
	for _, tc := range []string{"admission", "commit", "state_change", "cancelled", "pending_retry"} {
		t.Run(tc, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			guards := 0
			e.Guard = func(ctx context.Context, fn func() error) error {
				guards++
				if tc == "admission" || tc == "commit" && guards > 1 {
					return errors.New("lease rejected")
				}
				return fn()
			}
			req := executorRequest(h, "guard-client", "meal")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				if tc == "state_change" {
					if err := h.svc.local.db.CommitLocal(ctx, nil, nil, false); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "cancelled" {
					cancel()
				}
				if tc == "pending_retry" {
					replay, err := e.Execute(ctx, req)
					if err != nil || replay.State != sqlstore.TurnAccepted || !replay.Replay {
						t.Fatalf("pending %+v %v", replay, err)
					}
				}
				return base.Call(ctx, in)
			})
			result, err := e.Execute(ctx, req)
			if tc == "pending_retry" {
				if err != nil || result.State != sqlstore.TurnCommitted || calls != 1 {
					t.Fatalf("result %+v %v", result, err)
				}
				return
			}
			if tc == "admission" && (calls != 0 || err == nil) {
				t.Fatalf("admission %d %v", calls, err)
			}
			if tc != "admission" && calls != 1 {
				t.Fatalf("calls %d", calls)
			}
			if result.State == sqlstore.TurnCommitted || len(h.svc.journal.Ops()) != 0 {
				t.Fatal("guard wrote food")
			}
		})
	}
}

func TestProtocolExecutorOptionalReplyAndUnsupportedStorage(t *testing.T) {
	for _, tc := range []string{"invalid_reply", "clinical", "sugar"} {
		t.Run(tc, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				f := executorFood("Food")
				if tc == "sugar" {
					f.SugarG = protocolFloat(1)
				}
				return []turnproto.Operation{executorAdd(c, f, "a")}
			}, &calls)
			e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
				raw, u, err := base.Call(ctx, in)
				var a map[string]any
				_ = json.Unmarshal(raw, &a)
				a["reply"] = map[string]any{"parts": []any{map[string]any{"kind": "note", "template": "values", "text": "I logged a million calories.", "refs": []any{}}}, "widgets": []string{"invalid"}}
				if tc == "clinical" {
					a["clinical_topic"] = true
				}
				raw, _ = json.Marshal(a)
				return raw, u, err
			})
			result, err := e.Execute(context.Background(), executorRequest(h, "reply-client", "meal"))
			if err != nil {
				t.Fatal(err)
			}
			if tc == "sugar" {
				if result.State != sqlstore.TurnFailed || len(h.svc.journal.Ops()) != 0 {
					t.Fatal("lost sugar")
				}
				return
			}
			if result.State != sqlstore.TurnCommitted || len(result.Receipt.ReplyDropped) == 0 || strings.Contains(string(result.Receipt.Reply), "million") {
				t.Fatalf("reply %+v", result)
			}
		})
	}
}

func TestProtocolExecutorPhotoAndDishesEquivalence(t *testing.T) {
	for _, later := range []bool{false, true} {
		name := "photo_add"
		if later {
			name = "later"
		}
		t.Run(name, func(t *testing.T) {
			a := spreadHarness(t, true)
			b, e := executorHarness(t)
			photo := testJPEG(100, 100)
			aid, err := a.svc.photos.save(photo)
			if err != nil {
				t.Fatal(err)
			}
			bid, err := b.svc.photos.save(photo)
			if err != nil {
				t.Fatal(err)
			}
			intent := ""
			if later {
				intent = "later"
			}
			entry := Entry{ID: newID("en_"), Date: a.svc.today(), EatenAt: a.clk.Now(), CreatedAt: a.clk.Now(), Intent: "question", PhotoIDs: []string{aid}, IntentHint: intent, Chat: chatAgent, Agent: agentDone}
			if err = a.svc.journal.Append(journalRec{T: "txn", Entry: &entry}); err != nil {
				t.Fatal(err)
			}
			turn := a.svc.turnOpen(entry, a.clk.Now())
			defer a.svc.turnClose(turn)
			f := executorFood("Food")
			dish := turnproto.Dish{Name: f.Item, Kind: f.Kind, PhotoIndex: 0, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: protocolFloat(100)}, PerUnit: f.Nutrients, Custom: map[string]*float64{}}
			var d Dish
			_ = protocolCopyJSON(dish, &d)
			rec := spreadAgent(a, turn, "/fuel/spreads", map[string]any{"client_id": "legacy-spread", "title": "Meal", "dishes": []Dish{d}})
			localCheck(t, rec)
			var saved struct {
				Spread Spread `json:"spread"`
			}
			if err = json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
				t.Fatal(err)
			}
			if !later {
				var mi ModelItem
				_ = protocolCopyJSON(f, &mi)
				raw, _ := json.Marshal(mi)
				var item map[string]any
				_ = json.Unmarshal(raw, &item)
				item["spread_id"] = saved.Spread.ID
				item["dish_id"] = "d1"
				item["unit_count"] = 1
				localCheck(t, spreadAgent(a, turn, "/fuel/items", map[string]any{"client_id": "legacy-bound", "items": []any{item}}))
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				ops := []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{dish}}}}
				if !later {
					op := executorAdd(c, f, "add")
					add := op.Payload.(turnproto.Add)
					add.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
					op.Payload = add
					ops = append(ops, op)
				}
				return ops
			}, &calls)
			req := executorRequest(b, "protocol-photo", "meal")
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: bid, Bytes: photo}}
			if later {
				req.Context.Turn.Mode = "later"
			}
			result := executorRun(t, e, req)
			executorCompareReads(t, a, b)
			if len(result.Receipt.Spreads) != 1 || result.Receipt.Spreads[0].PhotoIDs[0] != bid {
				t.Fatal("missing spread/photo receipt")
			}
			sp, ok := b.svc.journal.Spread(result.Receipt.Spreads[0].ID)
			if !ok || len(sp.Dishes) != 1 {
				t.Fatal("spread projection")
			}
			if !later {
				day := b.day("")
				if len(day.Items) != 1 || day.Items[0]["spread_id"] != sp.ID || day.Items[0]["unit_count"] != float64(1) {
					t.Fatalf("binding %+v", day.Items)
				}
			}
		})
	}
}

func TestProtocolExecutorFeedAddProjection(t *testing.T) {
	a, _ := executorHarness(t)
	b, e := executorHarness(t)
	executorLegacyLog(t, a, executorFood("Food"))
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
	}, &calls)
	result := executorRun(t, e, executorRequest(b, "protocol-feed", "meal"))
	// Use the existing renderer as the projection producer for this parity fixture.
	entry := result.Receipt.Entry
	response, _ := b.svc.buildLogResponse(entry)
	b.svc.appendEntryFeed(entry, response.Blocks)
	var av, bv any
	if err := json.Unmarshal(a.get("/fuel/feed").Body.Bytes(), &av); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b.get("/fuel/feed").Body.Bytes(), &bv); err != nil {
		t.Fatal(err)
	}
	executorScrub(av)
	executorScrub(bv)
	if !reflect.DeepEqual(av, bv) {
		aa, _ := json.Marshal(av)
		bb, _ := json.Marshal(bv)
		t.Fatalf("feed\n%s\n%s", aa, bb)
	}
}

func TestProtocolServingEvidence(t *testing.T) {
	for _, tc := range []struct{ text, name, want string }{
		{"another Rice", "Rice", "another Rice"},
		{"Rice was the same and another Water", "Rice", ""},
		{"Rice was the same and another Water", "Water", "another Water"},
		{"another", "Rice", ""},
		{"another Rice", "Water", ""},
		{strings.Repeat("x", 201) + " another Rice", "Rice", ""},
	} {
		t.Run(tc.text[:min(len(tc.text), 50)]+tc.name, func(t *testing.T) {
			if got := protocolServingSpan(tc.text, tc.name); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
}

func TestProtocolExecutorClinicalPrecall(t *testing.T) {
	for _, text := range []string{"blood pressure is high", "aorta question"} {
		t.Run(text, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			result, err := e.Execute(context.Background(), executorRequest(h, "clinical-request", text))
			if err != nil || calls != 0 || result.Failure == nil || result.Failure.Code != "clinical_blocked" {
				t.Fatalf("result %+v %v", result, err)
			}
		})
	}
}

func TestProtocolExecutorConcurrentAdmission(t *testing.T) {
	h, e := executorHarness(t)
	calls := 0
	started := make(chan struct{})
	release := make(chan struct{})
	base := executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
	}, &calls)
	e.Transport = protocolTransportFunc(func(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
		close(started)
		<-release
		return base.Call(ctx, in)
	})
	req := executorRequest(h, "concurrent-client", "meal")
	done := make(chan ProtocolResult, 1)
	errs := make(chan error, 1)
	go func() { r, err := e.Execute(context.Background(), req); done <- r; errs <- err }()
	<-started
	replay, err := e.Execute(context.Background(), req)
	if err != nil || !replay.Replay || replay.State != sqlstore.TurnAccepted {
		t.Fatalf("pending %+v %v", replay, err)
	}
	close(release)
	result := <-done
	err = <-errs
	if err != nil || result.State != sqlstore.TurnCommitted || calls != 1 {
		t.Fatalf("final %+v %v", result, err)
	}
}

func TestProtocolExecutorExistingTargetOutsideSelector(t *testing.T) {
	h, e := executorHarness(t)
	seed := executorLegacyLog(t, h, executorFood("First"), executorFood("Second"))
	calls := 0
	e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
		selector := ""
		for _, s := range c.Selectors.Items {
			if len(s.CandidateItemIDs) == 1 && s.CandidateItemIDs[0] == seed.Items[0].ItemID {
				selector = s.SelectorID
			}
		}
		for _, day := range c.Days.Items {
			for _, it := range day.Items {
				if it.ItemID == seed.Items[1].ItemID {
					return []turnproto.Operation{{OpID: "bad", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: selector}}}}
				}
			}
		}
		t.Fatal("missing candidate")
		return nil
	}, &calls)
	req := executorRequest(h, "outside-selector", "remove selected")
	req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
	result, err := e.Execute(context.Background(), req)
	if err != nil || result.State != sqlstore.TurnFailed || result.Failure.Code != "invalid_operations" || len(h.svc.journal.Ops()) != 2 || calls != 1 {
		t.Fatalf("result %+v %v", result, err)
	}
}

func TestProtocolLegacyStorageBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		food turnproto.Food
		ok   bool
	}{
		{"legacy", executorFood("Food"), true},
		{"unknown_custom", turnproto.Food{Custom: map[string]*float64{"x_count": nil}}, true},
		{"known_custom", turnproto.Food{Custom: map[string]*float64{"x_count": protocolFloat(.04)}}, false},
		{"known_zero_custom", turnproto.Food{Custom: map[string]*float64{"x_count": protocolFloat(0)}}, false},
		{"sugar", turnproto.Food{Nutrients: turnproto.Nutrients{SugarG: protocolFloat(1)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (protocolLegacyFood(tc.food) == nil) != tc.ok {
				t.Fatal("storage boundary")
			}
		})
	}
}

func TestProtocolExecutorReplayTimeIdentity(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, executorFood("Food"), "a")}
			}, &calls)
			req := executorRequest(h, "time-identity", "meal")
			req.EffectiveAtExplicit = explicit
			first := executorRun(t, e, req)
			h.clk.Add(24 * time.Hour)
			req.Context.Turn.EffectiveAt = h.clk.Now()
			req.Context.Turn.ReceivedAt = h.clk.Now()
			result, err := e.Execute(context.Background(), req)
			if explicit {
				if !errors.Is(err, sqlstore.ErrConflict) {
					t.Fatalf("explicit time changed: %v", err)
				}
			} else if err != nil || !result.Replay || string(result.ReceiptJSON) != string(first.ReceiptJSON) {
				t.Fatalf("implicit time retry %+v %v", result, err)
			}
			if calls != 1 {
				t.Fatal("second model call")
			}
		})
	}
}

func TestProtocolExecutorSameDayMove(t *testing.T) {
	for _, clock := range []string{"12:00", "13:00"} {
		t.Run(clock, func(t *testing.T) {
			h, e := executorHarness(t)
			seed := executorLegacyLog(t, h, executorFood("Food"))
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{executorTarget(t, c, "Food")}, When: turnproto.When{Date: c.Turn.Date, Time: &clock}}}}
			}, &calls)
			req := executorRequest(h, "same-day-move", "move selected")
			req.Context.SelectedItemIDs = []string{seed.Items[0].ItemID}
			result, err := e.Execute(context.Background(), req)
			want := sqlstore.TurnCommitted
			if clock == "13:00" {
				want = sqlstore.TurnFailed
			}
			if err != nil || result.State != want || len(h.svc.journal.Ops()) != 1 {
				t.Fatalf("result %+v %v", result, err)
			}
		})
	}
}
