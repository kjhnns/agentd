package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

func TestProtocolRound19RevertArtifacts(t *testing.T) {
	for _, kind := range []string{"plan", "photo", "mixed", "plan later edit"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			calls := 0
			food := executorFood("Rice")
			plan := func(c ProtocolContext) turnproto.Operation {
				return turnproto.Operation{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Meal", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{food}}}
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{plan(c)} }, &calls)
			planned := executorRun(t, e, executorRequest(h, "plan", "plan rice"))
			var spreadID string
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if kind == "plan" || kind == "plan later edit" {
					p := c.Plans.Items[0]
					return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}}}}
				}
				add := executorAdd(c, food, "add")
				if kind == "mixed" {
					p := c.Plans.Items[0]
					eat := turnproto.Operation{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}}}
					return []turnproto.Operation{eat, plan(c), executorAdd(c, executorFood("Butter"), "add")}
				}
				dish := turnproto.Dish{Name: food.Item, Kind: "food", PhotoIndex: 0, Unit: turnproto.Unit{Label: "piece", Plural: "pieces", G: food.PortionG}, PerUnit: food.Nutrients.DishValues(), Levers: food.Levers}
				payload := add.Payload.(turnproto.Add)
				payload.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: 0, UnitCount: 1}
				add.Payload = payload
				return []turnproto.Operation{{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: turnproto.SaveDishes{Title: "Rice", PhotoIndexes: []int{0}, Dishes: []turnproto.Dish{dish}}}, add}
			}, &calls)
			req := executorRequest(h, "eat", "ate rice")
			req.Context.PlanReference = kind == "plan" || kind == "plan later edit" || kind == "mixed"
			if kind == "photo" {
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: "photo", Bytes: testJPEG(8, 8)}}
			}
			eaten := executorRun(t, e, req)
			if len(eaten.Receipt.Spreads) > 0 {
				spreadID = eaten.Receipt.Spreads[0].ID
			}
			if kind == "plan later edit" {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Rice"), "share", .5, nil)}
				}, &calls)
				executorRun(t, e, executorRequest(h, "fix", "half rice"))
				if _, err := e.revert(ctx, eaten.TurnID, "revert"); err == nil {
					t.Fatal("later edit reverted")
				}
				p, err := h.svc.local.db.GetPlan(ctx, planned.Receipt.Plans[0].ID)
				if err != nil || p.ConsumedAt == nil {
					t.Fatalf("plan reopened on conflict: %+v %v", p, err)
				}
				return
			}
			undone, err := e.revert(ctx, eaten.TurnID, "revert")
			if err != nil {
				t.Fatal(err)
			}
			again, err := e.revert(ctx, eaten.TurnID, "revert")
			if err != nil || !again.Replay || !bytes.Equal(again.ReceiptJSON, undone.ReceiptJSON) {
				t.Fatalf("replay: %+v %v", again, err)
			}
			if _, err = e.revert(ctx, eaten.TurnID, "revert-again"); err == nil {
				t.Fatal("second revert")
			}
			rows, err := e.protocolRows(ctx, h.svc.today())
			if err != nil || len(rows) != 0 {
				t.Fatalf("intake remains: %v %v", rows, err)
			}
			if spreadID != "" {
				if _, ok := h.svc.journal.spreads[spreadID]; !ok {
					t.Fatal("immutable template removed")
				}
			}
			plans, err := e.Readers.Plans.ProtocolPlans(ctx)
			if err != nil || len(plans.Items) == 0 {
				t.Fatalf("plans lost: %+v %v", plans, err)
			}
			if kind == "plan" {
				req.ClientID = "eat-again"
				executorRun(t, e, req)
				p, err := h.svc.local.db.GetPlan(ctx, planned.Receipt.Plans[0].ID)
				if err != nil || p.ConsumedAt == nil {
					t.Fatalf("plan not eatable again: %+v %v", p, err)
				}
			}
		})
	}
}

func TestProtocolRound19MinorCorrection(t *testing.T) {
	for _, age := range []int{0, 17} {
		t.Run(fmt.Sprint(age), func(t *testing.T) {
			h := newConsumerHarness(t)
			facts := goalTestFacts()
			out := goalRun(t, h, "adult", "adult", goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
			}))
			proposal := goalProposal(out)
			if proposal == nil {
				t.Fatal("missing adult proposal")
			}
			facts = goals.Facts{AgeYears: gp(age), WeightKG: gp(70.0)}
			tr := goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
				return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
			})
			out = goalRun(t, h, "minor", "correction", tr)
			replay := goalRun(t, h, "minor", "correction", tr)
			if !bytes.Equal(out.LogJSON, replay.LogJSON) || goalReply(out) != goalMinorReply {
				t.Fatal("minor reply/replay")
			}
			raw, _ := h.svc.local.db.LocalMeta(context.Background(), goalDraftKey)
			var draft ProtocolGoalDraft
			if json.Unmarshal([]byte(raw), &draft) != nil || *draft.Facts.AgeYears != age || *draft.Facts.WeightKG != 70 {
				t.Fatalf("facts lost: %s", raw)
			}
			safety, err := protocolReadGoalSafety(context.Background(), h.svc.local.db)
			if err != nil || !safety.Ineligible {
				t.Fatal("eligibility lost", err)
			}
			raw, _ = h.svc.local.db.LocalMeta(context.Background(), goalProposalKey)
			if raw != "" {
				t.Fatalf("proposal remains: %s", raw)
			}
			h.restart()
			for _, kind := range []string{"accept_proposal", "propose_goals"} {
				out = goalRun(t, h, kind, kind, goalFake(t, func(c ProtocolGoalsContext) turnproto.GoalsAnswer {
					payload := turnproto.GoalsPayload{ProposalID: proposal.ID}
					if kind == "propose_goals" {
						payload = turnproto.GoalsPayload{Document: proposal.Document, BaseRevision: c.BaseRevision}
					}
					return turnproto.GoalsAnswer{Operations: []turnproto.GoalsOperation{goalOp(kind, payload)}}
				}))
				if goalReply(out) != goalMinorReply || goalProposal(out) != nil {
					t.Fatalf("ineligible operation: %+v", out.Log)
				}
			}
			raw, _ = h.svc.local.db.LocalMeta(context.Background(), consumerGoalsKey)
			if raw != "" {
				t.Fatal("saved stale adult proposal")
			}
		})
	}
}

func TestProtocolRound19GoalZones(t *testing.T) {
	for _, tz := range []string{"UTC+02:00", "UTC+00:00", "Europe/Zurich"} {
		for _, path := range []string{"template", "model", "paste"} {
			t.Run(tz+"/"+path, func(t *testing.T) {
				h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
				facts := goalTestFacts()
				c := ProtocolGoalsContext{ContextID: "ctx"}
				a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalOp("goal_facts", turnproto.GoalsPayload{Facts: &facts})}}
				if path != "template" {
					if err := e.rememberGoalSafety(context.Background(), facts, tz); err != nil {
						t.Fatal(err)
					}
					doc := goals.Template(facts, goals.Basis(facts))
					doc.TZ = tz
					raw, _ := json.Marshal(doc)
					c.Draft.Facts = facts
					a.Operations = []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: raw})}
				}
				r, err := e.checkGoalsAnswer(context.Background(), c, a, tz, path == "paste", h.clk.Now())
				if path != "template" && strings.HasPrefix(tz, "UTC+") {
					if err == nil {
						t.Fatal("published invalid zone")
					}
					return
				}
				if err != nil || r.Proposal == nil {
					t.Fatalf("proposal: %+v %v", r, err)
				}
				doc, err := goals.Decode(r.Proposal.Document)
				if err != nil {
					t.Fatal(err)
				}
				if issues, _ := goals.Validate(doc); len(issues) > 0 {
					t.Fatal(issues)
				}
				if strings.HasPrefix(tz, "UTC+") && doc.TZ != "" {
					t.Fatalf("fallback persisted: %s", doc.TZ)
				}
				_ = h
			})
		}
	}
}

func TestProtocolRound19EnergyWeights(t *testing.T) {
	for _, tc := range []struct {
		name              string
		logged, reference *float64
		want              bool
	}{
		{"draft is not a reference", nil, nil, false},
		{"reference safe", nil, gp(120.0), true},
		{"logged overrides reference", gp(100.0), gp(120.0), false},
		{"logged safe", gp(120.0), gp(100.0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t, func(o *Options) { o.Consumer = true; o.ExportVariables = gp(false) })
			ctx := context.Background()
			if tc.logged != nil {
				if _, err := h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: "weight", Kg: *tc.logged, RecordDate: h.svc.today(), Source: "api", CreatedAt: h.clk.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			doc := goals.Doc{Schema: goals.Schema, Profile: &goals.Profile{WeightKg: gp(100.0), ReferenceWeightKg: tc.reference}, Targets: []goals.Target{{Metric: "kcal", Kind: "cap", Value: goals.Value{PerKg: gp(10.0)}}}}
			raw, _ := json.Marshal(doc)
			c := ProtocolGoalsContext{ContextID: "ctx", Draft: ProtocolGoalDraft{Facts: goals.Facts{WeightKG: gp(120.0)}}}
			a := turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{goalOp("propose_goals", turnproto.GoalsPayload{Document: raw})}}
			r, err := e.checkGoalsAnswer(ctx, c, a, "UTC", true, h.clk.Now())
			if tc.name == "logged overrides reference" {
				if err != nil {
					t.Fatal(err)
				}
				round26CheckAdjustedProposal(t, r.Proposal, 1200)
				return
			}
			if err != nil || (r.Proposal != nil) != tc.want {
				t.Fatalf("proposal: %+v %v", r, err)
			}
			if !tc.want {
				return
			}

			c.Proposal = r.Proposal
			if _, err := h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: "changed", Kg: 90, RecordDate: h.svc.today(), Source: "api", CreatedAt: h.clk.Now().Add(time.Second)}); err != nil {
				t.Fatal(err)
			}
			a.Operations = []turnproto.GoalsOperation{goalOp("accept_proposal", turnproto.GoalsPayload{ProposalID: c.Proposal.ID})}
			r, err = e.checkGoalsAnswer(ctx, c, a, "UTC", true, h.clk.Now())
			if err != nil || r.Save != nil || !strings.Contains(r.Reply, "below 1200") {
				t.Fatalf("accepted changed weight: %+v %v", r, err)
			}
		})
	}
}

func TestProtocolRound19GoalsPutGuards(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		complete, low, logged bool
		wantError             bool
	}{
		{"incomplete unchanged", false, true, false, false},
		{"complete low", true, true, false, true},
		{"complete safe", true, false, false, false},
		{"logged low", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			ctx := context.Background()
			if tc.complete {
				raw, _ := json.Marshal(protocolGoalSafety{Facts: goalTestFacts()})
				if err := h.svc.local.db.SetLocalMeta(ctx, goalSafetyKey, string(raw)); err != nil {
					t.Fatal(err)
				}
			}
			target := goals.Target{Metric: "kcal", Kind: "cap", Value: goals.Value{Abs: gp(2300.0)}}
			if tc.low {
				target.Value.Abs = gp(1000.0)
			}
			doc := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{target}}
			if tc.logged {
				doc.Profile = &goals.Profile{ReferenceWeightKg: gp(250.0)}
				doc.Targets[0].Value = goals.Value{PerKg: gp(10.0)}
				if _, err := h.svc.local.db.UpsertWeight(ctx, sqlstore.Weight{ID: "weight", Kg: 80, RecordDate: h.svc.today(), Source: "api", CreatedAt: h.clk.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			body, _ := json.Marshal(map[string]any{"goals": doc, "base_revision": nil})
			req, _ := http.NewRequestWithContext(ctx, "PUT", "/fuel/goals", nil)
			_, err := h.svc.consumerPutGoals(req, h.svc.local.db, body, h.svc.o.Now())
			if (err != nil) != tc.wantError {
				t.Fatalf("put: %v", err)
			}
			if !tc.complete || tc.wantError {
				return
			}
			stored, _ := h.svc.local.db.LocalMeta(ctx, consumerGoalsKey)
			doc.Targets[0].Value.Abs = gp(1000.0)
			body, _ = json.Marshal(map[string]any{"goals": doc, "base_revision": consumerRevision(stored)})
			if _, err := h.svc.consumerPutGoals(req, h.svc.local.db, body, h.svc.o.Now()); err == nil {
				t.Fatal("clearing draft bypassed retained basis")
			}
		})
	}
}

func TestProtocolRound19ChangedValues(t *testing.T) {
	base := executorFood("Food")
	base.PortionG = gp(100.0)
	base.VolumeML = gp(100.0)
	base.SugarG = gp(10.0)
	base.Custom = map[string]*float64{"x_test": gp(.101)}
	raw, _ := json.Marshal(base)
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	for _, key := range []string{"portion_g", "volume_ml", "kcal", "protein_g", "carbs_g", "net_carbs_g", "fat_g", "sat_fat_g", "fiber_g", "sugar_g", "caffeine_mg", "alcohol_g", "custom", "item"} {
		t.Run(key, func(t *testing.T) {
			var altered map[string]any
			_ = json.Unmarshal(raw, &altered)
			switch key {
			case "item":
				altered[key] = "Renamed"
			case "custom":
				altered[key] = map[string]any{"x_test": .102}
			case "sugar_g":
				altered[key] = 0
			default:
				altered[key] = .123456
			}
			data, _ := json.Marshal(altered)
			var after turnproto.Food
			_ = json.Unmarshal(data, &after)
			got := strings.Join(protocolChangedValues(base, after), " ")
			want := map[string]string{"portion_g": "", "volume_ml": "", "kcal": "energy", "protein_g": "protein", "carbs_g": "carbohydrate", "net_carbs_g": "net carbohydrate", "fat_g": "fat", "sat_fat_g": "saturated fat", "fiber_g": "fibre", "sugar_g": "sugar", "caffeine_mg": "caffeine", "alcohol_g": "alcohol", "custom": "custom nutrient 0.101 to 0.102", "item": "renamed from Food"}[key]
			if want == "" && got != "" {
				t.Fatalf("amount repeated as a nutrient: %s", got)
			}
			if !strings.Contains(got, want) {
				t.Fatalf("missing %s: %s", key, got)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change ProtocolChange
		want   string
	}{
		{"count", ProtocolChange{BeforeCount: gp(1.0), AfterCount: gp(2.0)}, "count 1 to 2"},
		{"time", ProtocolChange{BeforeAt: gp(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)), AfterAt: gp(time.Date(2026, 11, 26, 13, 0, 0, 0, time.UTC))}, "time 12:00 to 13:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(protocolChangedPlacement(tc.change), " "); !strings.Contains(got, tc.want) {
				t.Fatal(got)
			}
		})
	}
}

func TestProtocolRound19InstructionsMatchSchema(t *testing.T) {
	for _, optimized := range []bool{false, true} {
		t.Run(fmt.Sprint(optimized), func(t *testing.T) {
			schema, _ := turnproto.Schema(turnproto.Minimum, nil)
			text := ProtocolInstructions
			if optimized {
				schema, _ = turnproto.ProviderSchema(turnproto.Minimum, nil)
				text = ProtocolOptimizedInstructions
			}
			raw, _ := json.Marshal(schema)
			var root map[string]any
			_ = json.Unmarshal(raw, &root)
			names := map[string]bool{}
			var walk func(any)
			walk = func(v any) {
				switch x := v.(type) {
				case map[string]any:
					if p, ok := x["properties"].(map[string]any); ok {
						for k := range p {
							names[k] = true
						}
					}
					if vals, ok := x["enum"].([]any); ok {
						for _, v := range vals {
							if s, ok := v.(string); ok {
								names[s] = true
							}
						}
					}
					for _, v := range x {
						walk(v)
					}
				case []any:
					for _, v := range x {
						walk(v)
					}
				}
			}
			walk(root)
			// These names describe supplied context, not answer fields.
			for _, name := range []string{"fuel.turn.answer/1", "clock_time", "entry_id", "newest_entry", "unknown_items", "unresolved_reason", "staple_key", "lever_settings", "psyllium_g", "beta_glucan_g", "nuts_g", "pulses_g", "plant_protein_g", "brew_method"} {
				names[name] = true
			}
			for _, name := range strings.Split(turnproto.NutrientOrder, ", ") {
				names[name] = true
			}
			for _, name := range regexp.MustCompile(`\b[a-z][a-z0-9]*_[a-z0-9_]+\b`).FindAllString(text, -1) {
				if !names[name] {
					t.Errorf("instruction field or value absent from profile: %s", name)
				}
			}
			match := regexp.MustCompile(`Use the ordered operations ([^.]+)\.`).FindStringSubmatch(text)
			if len(match) != 2 {
				t.Fatal("missing operations")
			}
			listed := strings.Fields(strings.NewReplacer(",", "", " and ", " ").Replace(match[1]))
			sort.Strings(listed)
			variants := root["$defs"].(map[string]any)["operation"].(map[string]any)["anyOf"].([]any)
			supported := []string{}
			for _, v := range variants {
				kind := v.(map[string]any)["properties"].(map[string]any)["kind"].(map[string]any)["enum"].([]any)[0].(string)
				supported = append(supported, kind)
			}
			sort.Strings(supported)
			if !reflect.DeepEqual(listed, supported) {
				t.Fatalf("instructions %v schema %v", listed, supported)
			}
			for _, retired := range []string{"duplicate.question_id", "complete entry moved or removed counts as one", "photo-only turn cannot mutate"} {
				if strings.Contains(text, retired) {
					t.Errorf("retired instruction: %s", retired)
				}
			}
		})
	}
}

func TestProtocolRound19StoredCorrectionSummary(t *testing.T) {
	for _, kind := range []string{"sugar zero", "sugar known", "custom precision", "rename", "move time"} {
		t.Run(kind, func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			food := protocolMetricFood()
			food.SugarG = gp(10.0)
			if kind == "sugar known" {
				food.SugarG = nil
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, food, "add")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "seed", "nuts"))
			h.clk.Add(time.Minute)
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				target := executorTarget(t, c, food.Item)
				if kind == "move time" {
					return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1), Time: gp("13:45")}}}}
				}
				var revised turnproto.Food
				_ = protocolCopyJSON(food, &revised)
				switch kind {
				case "sugar zero":
					revised.SugarG = gp(0.0)
				case "sugar known":
					revised.SugarG = gp(0.0)
				case "custom precision":
					revised.Custom["x_nuts"] = gp(.1234567890124)
				case "rename":
					revised.Item = "Walnuts"
				}
				return []turnproto.Operation{executorFix(c, target, "revised", 0, &revised)}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "fix", "correct nuts"))
			out, err := e.protocolTurnResponse(context.Background(), result)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(textBlocks(out.Log.Blocks), " ")
			want := map[string]string{"sugar zero": "sugar 10 g to 0 g", "sugar known": "sugar unknown to 0 g", "custom precision": "Nuts 0.1234567890123 g to 0.1234567890124 g", "rename": `Changed Walnuts: renamed from Nuts`, "move time": "13:45"}[kind]
			if !strings.Contains(got, want) {
				t.Fatalf("stored summary missing %q: %s", want, got)
			}
		})
	}
}
