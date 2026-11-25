package fuel

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const protocolMetricGoals = `{"schema":"fuel.goals/1","metrics":[{"id":"x_nuts","label":"Nuts","unit":"g","describe":"All nuts"},{"id":"x_servings","label":"Servings","unit":"servings","describe":"Food servings"}],"targets":[{"metric":"x_nuts","kind":"floor","value":{"abs":10}}]}`

func protocolMetricHarness(t *testing.T) (*harness, *ProtocolExecutor) {
	t.Helper()
	h := newConsumerHarness(t)
	c7PutGoals(t, h, protocolMetricGoals, nil, 200)
	e, err := protocolTurnExecutor(h.svc)
	if err != nil {
		t.Fatal(err)
	}
	return h, e
}
func protocolMetricFood() turnproto.Food {
	f := executorFood("Nuts")
	f.SugarG = protocolFloat(2)
	f.Custom = map[string]*float64{"x_nuts": protocolFloat(0.1234567890123), "x_servings": protocolFloat(0.01234567890123)}
	return f
}
func protocolCheckMetrics(t *testing.T, got ItemMetrics, want turnproto.Food, scale float64) {
	t.Helper()
	if got.SugarG == nil || *got.SugarG != *want.SugarG*scale {
		t.Fatalf("sugar: %+v", got)
	}
	for id, value := range want.Custom {
		if got.Custom[id] == nil || math.Abs(*got.Custom[id]-*value*scale) > 1e-16 {
			t.Fatalf("%s lost precision: %+v", id, got.Custom)
		}
	}
}

func TestProtocolStoredMetrics(t *testing.T) {
	for _, action := range []string{"add", "relog", "undo", "share", "portion_g", "volume_ml", "portion_g_delta", "volume_ml_delta", "count_delta", "move", "revised", "plan"} {
		t.Run(action, func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			food := protocolMetricFood()
			food.VolumeML = protocolFloat(100)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				if action == "plan" {
					return []turnproto.Operation{{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Nuts", Date: c.Turn.Date, Purpose: "meal", Items: []turnproto.Food{food}}}}
				}
				return []turnproto.Operation{executorAdd(c, food, "add")}
			}, &calls)
			req := executorRequest(h, "metrics-add", "nuts")
			if action == "plan" {
				req.Context.Turn.Mode = "question"
			}
			first := executorRun(t, e, req)
			id := ""
			if action == "plan" {
				rows, err := h.svc.local.db.LocalValues(context.Background(), "")
				if err != nil || len(rows) != 0 {
					t.Fatal("plan logged food", err)
				}
				protocolCheckMetrics(t, protocolFoodMetrics(first.Receipt.Plans[0].Items[0]), food, 1)
			} else {
				id = first.Receipt.Changes[0].ItemID
				it, ok := h.svc.journal.Item(id)
				if !ok {
					t.Fatal("missing journal item")
				}
				protocolCheckMetrics(t, it.ItemMetrics, food, 1)
			}
			scale := 1.0
			if action != "add" {
				h.clk.Add(4 * time.Hour)
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					duplicate := turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}
					if action == "plan" {
						p := c.Plans.Items[0]
						return []turnproto.Operation{{OpID: "eat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "plan", Key: p.ID, Version: p.Version}, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: duplicate}}}
					}
					target := executorTarget(t, c, food.Item)
					switch action {
					case "relog":
						return []turnproto.Operation{{OpID: "repeat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: turnproto.RelogSource{Kind: "item", Key: target.ItemID, Version: target.Version, SelectorID: &target.SelectorID}, Scale: 0.5, When: turnproto.When{Date: c.Turn.Date}, Duplicate: duplicate}}}
					case "undo":
						return []turnproto.Operation{{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: target}}}
					case "move":
						return []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: []turnproto.ItemRef{target}, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}}}
					case "revised":
						revised := food
						revised.Kcal = 150
						return []turnproto.Operation{executorFix(c, target, action, 0, &revised)}
					default:
						value := 50.0
						if action == "share" || action == "count_delta" {
							value = .5
						}
						return []turnproto.Operation{executorFix(c, target, action, value, nil)}
					}
				}, &calls)
				req = executorRequest(h, "metrics-action", "correct Nuts")
				req.Context.SelectedItemIDs = []string{id}
				if action == "plan" {
					req.Context.SelectedItemIDs = nil
					req.Context.Message.Text = "ate it"
					req.Context.PlanReference = true
				}
				if action == "portion_g_delta" || action == "volume_ml_delta" || action == "count_delta" {
					req.Context.Message.Text = "more Nuts"
				}
				if action == "move" {
					req.Context.Message.Text = "move Nuts to yesterday"
				}
				if action == "move" || action == "revised" {
					result, err := e.Execute(context.Background(), req)
					if err != nil || result.State != sqlstore.TurnFailed || len(h.svc.journal.Ops()) != 1 {
						t.Fatalf("unsupported writer: %+v %v", result, err)
					}
				} else {
					result := executorRun(t, e, req)
					change := result.Receipt.Changes[len(result.Receipt.Changes)-1]
					switch action {
					case "relog":
						id = change.ItemID
						scale = .5
					case "plan":
						id = change.ItemID
					case "undo":
						scale = 0
					case "portion_g_delta", "volume_ml_delta", "count_delta":
						scale = 1.5
					default:
						scale = .5
					}
					if action != "undo" {
						protocolCheckMetrics(t, protocolFoodMetrics(*change.After), food, scale)
					}
				}
			}
			rows, err := e.protocolRows(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			g := itemGroup(rows, id)
			if g == nil {
				t.Fatal("missing persisted group")
			}
			protocolCheckMetrics(t, itemMetricsForGroup(g), food, scale)
			if action == "undo" {
				last := h.svc.journal.Ops()
				for _, op := range last {
					if op.Reason == "undo" {
						protocolCheckMetrics(t, itemMetricsFromData(op.Data), food, -1)
					}
				}
			}
			reader := &ProtocolServiceReader{Service: h.svc}
			day, err := reader.ProtocolDay(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			totalScale := scale
			if action == "relog" {
				totalScale += 1
			}
			if math.Abs(day.Totals["x_nuts"]-*food.Custom["x_nuts"]*totalScale) > 1e-16 || day.Unknown["x_nuts"] != 0 {
				t.Fatalf("day totals %+v", day)
			}
			goals, err := reader.ProtocolGoals(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			input := goals.Inputs.Items[len(goals.Inputs.Items)-1]
			if input.Unknown["x_nuts"] != 0 || input.Intake["x_nuts"] != day.Totals["x_nuts"] {
				t.Fatal("goals lost known metrics")
			}
			// Reopening the service must preserve the exact stored custom numbers.
			h.restart()
			h.svc.Stop()
			after, err := (&ProtocolServiceReader{Service: h.svc}).ProtocolDay(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			beforeJSON, _ := json.Marshal(day)
			afterJSON, _ := json.Marshal(after)
			if string(beforeJSON) != string(afterJSON) {
				t.Fatalf("metrics changed on restart\nbefore %s\nafter %s", beforeJSON, afterJSON)
			}
		})
	}
}

func TestProtocolMetricFixSequence(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "known", true: "unknown"}[unknown], func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			food := protocolMetricFood()
			if unknown {
				food.SugarG = nil
				food.Custom["x_servings"] = nil
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, food, "add")}
			}, &calls)
			executorRun(t, e, executorRequest(h, "metrics-sequence-add", "Nuts"))
			for _, step := range []struct {
				id    string
				share float64
			}{{"first", .3}, {"second", .7}, {"third", 1}, {"fourth", 1.3}} {
				t.Run(step.id, func(t *testing.T) {
					h.clk.Add(time.Minute)
					e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
						return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Nuts"), "share", step.share, nil)}
					}, &calls)
					result := executorRun(t, e, executorRequest(h, "sequence-"+step.id, "correct Nuts"))
					got := result.Receipt.Changes[0].After
					if math.Abs(*got.Custom["x_nuts"]-*food.Custom["x_nuts"]*step.share) > 1e-16 {
						t.Fatal("fix did not use original metric base")
					}
					if unknown && (got.SugarG != nil || got.Custom["x_servings"] != nil) {
						t.Fatal("unknown became known")
					}
				})
			}
		})
	}
}

func TestProtocolMetricComparison(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b *float64
		same bool
	}{
		{"unknown", nil, nil, true}, {"unknown_zero", nil, protocolFloat(0), false},
		{"same", protocolFloat(.1234567890123), protocolFloat(.1234567890123), true},
		{"roundoff", protocolFloat(.1 + .2), protocolFloat(math.Nextafter(.3, 1)), true},
		{"changed_precision", protocolFloat(.1234567890123), protocolFloat(.1234567890124), false},
		{"tiny", protocolFloat(1e-20), protocolFloat(2e-20), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if protocolSameMetric(tc.a, tc.b) != tc.same {
				t.Fatal("metric comparison")
			}
		})
	}
}

func TestProtocolMetricBaseReader(t *testing.T) {
	for _, tc := range []struct {
		name          string
		correction    string
		sugar, custom float64
	}{
		{"scaled", `{"reason":"fix","sugar_g":-1,"custom":{"x_nuts":-0.005}}`, 2, .015},
		{"revised", `{"reason":"revise","recalibrated":{"to":{"sugar_g":4,"custom":{"x_nuts":0.035}}}}`, 4, .035},
		{"recalibrated", `{"reason":"recalibrate","recalibrated":{"to":{"sugar_g":5,"custom":{"x_nuts":0.045}}}}`, 5, .045},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := metricRows(`{"sugar_g":2,"custom":{"x_nuts":0.015}}`, tc.correction)
			got := protocolBaseItemMetrics(groupRows(rows)[0])
			if got.SugarG == nil || *got.SugarG != tc.sugar || got.Custom["x_nuts"] == nil || *got.Custom["x_nuts"] != tc.custom {
				t.Fatalf("base %+v", got)
			}
		})
	}
}

func TestProtocolMetricUnknownHistory(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown", true: "known"}[known], func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			executorLegacyLog(t, h, executorFood("Rice"))
			reader := &ProtocolServiceReader{Service: h.svc}
			day, err := reader.ProtocolDay(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"sugar_g", "x_nuts", "x_servings"} {
				if day.Unknown[id] != 1 {
					t.Fatalf("old item missing unknown %s", id)
				}
			}
			food := protocolMetricFood()
			if !known {
				food.SugarG = nil
				food.Custom["x_nuts"] = nil
				food.Custom["x_servings"] = nil
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, food, "add")}
			}, &calls)
			result := executorRun(t, e, executorRequest(h, "metric-history", "Nuts"))
			after := result.Receipt.Days[h.svc.today()].After
			want := 1
			if !known {
				want = 2
			}
			for _, id := range []string{"sugar_g", "x_nuts", "x_servings"} {
				if after.Unknown[id] != want {
					t.Fatalf("receipt missing unknown %s: %+v", id, after)
				}
			}
		})
	}
}

func TestProtocolCustomOnlyFix(t *testing.T) {
	for _, form := range []string{"share", "count_delta"} {
		t.Run(form, func(t *testing.T) {
			h, e := protocolMetricHarness(t)
			food := protocolMetricFood()
			food.Kind, food.PortionG = "supplement", nil
			food.Nutrients = turnproto.Nutrients{}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{executorAdd(c, food, "add")}
			}, &calls)
			first := executorRun(t, e, executorRequest(h, "custom-only-add", "Nuts"))
			for _, step := range []string{"first", "second"} {
				h.clk.Add(time.Minute)
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					return []turnproto.Operation{executorFix(c, executorTarget(t, c, "Nuts"), form, .5, nil)}
				}, &calls)
				text := "correct Nuts"
				if form == "count_delta" {
					text = "more Nuts"
				}
				req := executorRequest(h, "custom-only-"+step, text)
				req.Context.SelectedItemIDs = []string{first.Receipt.Changes[0].ItemID}
				result := executorRun(t, e, req)
				share := .5
				if form == "count_delta" {
					share = 1.5
					if step == "second" {
						share = 2
					}
				}
				got := result.Receipt.Changes[0].After.Custom["x_nuts"]
				if got == nil || math.Abs(*got-*food.Custom["x_nuts"]*share) > 1e-16 {
					t.Fatal("custom-only fix lost base share")
				}
			}
			want := 2
			if form == "count_delta" {
				want = 3
			}
			if len(h.svc.journal.Ops()) != want {
				t.Fatal("custom-only fix missing or duplicated")
			}
		})
	}
}
