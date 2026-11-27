package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// These fixtures replay eval.py's 26 scored messages and active day states.
// The private photos are not in the repository. The fake returns plausible
// estimates for their documented contents, not an image recognition result.
func livePlan(c ProtocolContext, foods []turnproto.Food, purpose string) turnproto.Operation {
	return turnproto.Operation{OpID: "plan", Kind: turnproto.PlanKind, Payload: turnproto.Plan{Label: "Meal", Date: c.Turn.Date, Purpose: purpose, Items: foods}}
}
func liveDishes(foods []turnproto.Food, photos int) turnproto.Operation {
	p := turnproto.SaveDishes{Title: "Meal", PhotoIndexes: []int{}, Dishes: []turnproto.Dish{}}
	for i := 0; i < photos; i++ {
		p.PhotoIndexes = append(p.PhotoIndexes, i)
	}
	for i, f := range foods {
		p.Dishes = append(p.Dishes, turnproto.Dish{Name: f.Item, Kind: f.Kind, PhotoIndex: i % photos, Unit: turnproto.Unit{Label: "serving", Plural: "servings", G: f.PortionG, ML: f.VolumeML}, PerUnit: f.Nutrients.DishValues(), Levers: f.Levers})
	}
	return turnproto.Operation{OpID: "save", Kind: turnproto.SaveDishesKind, Payload: p}
}
func liveDuplicate(c ProtocolContext, name string) turnproto.DuplicateEvidence {
	return turnproto.DuplicateEvidence{}
}
func liveText(blocks []Block) string {
	lines := []string{}
	for _, b := range blocks {
		if b.Type == "text" {
			lines = append(lines, b.Text)
		}
	}
	return strings.Join(lines, " ")
}

func TestProtocolLiveGoalsAndReplies(t *testing.T) {
	for _, mode := range []string{"no_goals", "goals", "legacy_targets"} {
		t.Run(mode, func(t *testing.T) {
			var h *harness
			var e *ProtocolExecutor
			if mode == "legacy_targets" {
				h, e = executorHarness(t)
			} else {
				h = newConsumerHarness(t)
				var err error
				e, err = protocolTurnExecutor(h.svc)
				if err != nil {
					t.Fatal(err)
				}
			}
			f := executorFood("Skyr")
			f.SugarG = protocolFloat(2)
			if mode == "goals" {
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","metrics":[{"id":"x_servings","label":"Servings","unit":"servings","describe":"Servings eaten"}],"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":80}}]}`, nil, 200)
				f.Custom = map[string]*float64{"x_servings": protocolFloat(.01234567890123)}
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{livePlan(c, []turnproto.Food{f}, "meal")}
			}, &calls)
			plan := executorRun(t, e, executorRequest(h, "plan", "plan is to eat skyr, what do I get"))
			rendered := replyRender(t, *plan.Receipt, replySnapshot(t, h, *plan.Receipt))
			text := liveText(rendered.Log.Blocks)
			for _, want := range []string{"100 kcal", "10 g protein", "carbs", "fat", "fibre", "Nothing logged."} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q: %s", want, text)
				}
			}
			req := executorRequest(h, "photo", "Skyr")
			raw := testJPEG(8, 8)
			id, err := h.svc.photos.save(raw)
			if err != nil {
				t.Fatal(err)
			}
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				add := executorAdd(c, f, "add")
				p := add.Payload.(turnproto.Add)
				p.Dish = &turnproto.DishRef{SaveOpID: "save", UnitCount: 1}
				add.Payload = p
				return []turnproto.Operation{liveDishes([]turnproto.Food{f}, 1), add}
			}, &calls)
			logged := executorRun(t, e, req)
			got := logged.Receipt.Changes[len(logged.Receipt.Changes)-1].After
			if got == nil || got.SugarG == nil || *got.SugarG != 2 {
				t.Fatal("photo lost sugar")
			}
			if mode == "goals" && (got.Custom["x_servings"] == nil || *got.Custom["x_servings"] != *f.Custom["x_servings"]) {
				t.Fatal("photo lost custom precision")
			}
			templates, _ := json.Marshal(logged.Receipt.Spreads)
			if strings.Contains(string(templates), "sugar_g") || strings.Contains(string(templates), "custom") {
				t.Fatal("stored template has item metrics")
			}
			e.Transport = protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				var c ProtocolContext
				if err := json.Unmarshal(r.Context, &c); err != nil {
					t.Fatal(err)
				}
				calls++
				reply, _ := json.Marshal(turnproto.Reply{Parts: []turnproto.ReplyPart{turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: c.Turn.Date, Metrics: []string{"protein_g"}}}}, Widgets: []string{}})
				answer := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, Operations: []turnproto.Operation{{OpID: "answer", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "answer", Choices: []turnproto.Choice{}, Missing: []string{}}}}, Reply: reply}
				raw, err := json.Marshal(answer)
				return raw, TransportUsage{}, err
			})
			question := executorRun(t, e, executorRequest(h, "protein", "how am I doing on protein today?"))
			rendered = replyRender(t, *question.Receipt, replySnapshot(t, h, *question.Receipt))
			text = liveText(rendered.Log.Blocks)
			if mode == "no_goals" {
				if strings.Contains(text, "target") || strings.Contains(text, "left") {
					t.Fatal("invented budget", text)
				}
			} else {
				day := question.Receipt.Days[h.svc.today()]
				found := false
				for _, state := range day.Goals.States {
					if state.Metric != "protein_g" {
						continue
					}
					found = true
					for _, want := range []string{"consumed 10 g", "target " + protocolReplyNumber(*state.Target) + " g", "left " + protocolReplyNumber(*state.Target-10) + " g"} {
						if !strings.Contains(text, want) {
							t.Fatalf("missing %q: %s", want, text)
						}
					}
				}
				if !found {
					t.Fatal("context target missing")
				}
			}
		})
	}
}

// The evidence records operation shapes and names, not complete model JSON.
// Replay those shapes with account-owned IDs and representative nutrient values.
func TestProtocolLiveMenuPicks(t *testing.T) {
	for _, withGoals := range []bool{false, true} {
		t.Run(fmt.Sprint(withGoals), func(t *testing.T) {
			h := newConsumerHarness(t)
			if withGoals {
				c7PutGoals(t, h, `{"schema":"fuel.goals/1","targets":[{"metric":"protein_g","kind":"floor","value":{"abs":80}}]}`, nil, 200)
			}
			e, err := protocolTurnExecutor(h.svc)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				return []turnproto.Operation{livePlan(c, []turnproto.Food{executorFood("Grilled chicken with vegetables")}, "comparison")}
			}, &calls)
			req := executorRequest(h, "menu", "I am at this restaurant. What should I order for my goals?")
			raw := testJPEG(8, 8)
			id, err := h.svc.photos.save(raw)
			if err != nil {
				t.Fatal(err)
			}
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			result := executorRun(t, e, req)
			rendered := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			text := liveText(rendered.Log.Blocks)
			for _, want := range []string{"Grilled chicken with vegetables", "Nothing logged"} {
				if !strings.Contains(text, want) {
					t.Fatal(text)
				}
			}
			reason := "provides the most protein"
			if !strings.Contains(text, reason) || len(result.Receipt.Entry.ItemIDs) != 0 {
				t.Fatal(text)
			}
		})
	}
}

func TestProtocolLiveWording(t *testing.T) {
	for _, tc := range []string{"photo", "mixed", "later", "protein", "unknown_protein"} {
		t.Run(tc, func(t *testing.T) {
			r, s := replyFixture(t)
			switch tc {
			case "protein", "unknown_protein":
				day := r.Days[r.Turn.Date]
				day.Goals = nil
				day.After.Values["protein_g"] = 79.8
				if tc == "unknown_protein" {
					day.After.Unknown["protein_g"] = 1
				}
				r.Days[r.Turn.Date] = day
				r.Reply = replyRawParts(t, turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: r.Turn.Date, Metrics: []string{"protein_g"}}})
			default:
				r.Entry.PhotoIDs = []string{"photo"}
				r.Turn.Mode = "auto"
				r.Spreads = []Spread{{ID: "spread", PhotoIDs: []string{"photo"}, Dishes: []Dish{{}, {}, {}}}}
				r.Changes = []ProtocolChange{{Kind: turnproto.SaveDishesKind, SpreadID: "spread"}}
				for i, name := range []string{"roast chicken", "roasted lemon", "roasting oil"} {
					f := executorFood(name)
					f.PortionG = protocolFloat([]float64{240, 20, 3}[i])
					f.Kcal = []float64{576, 6, 27}[i]
					r.Changes = append(r.Changes, ProtocolChange{Kind: turnproto.AddKind, After: &f})
				}
				if tc == "mixed" {
					r.Changes[1].Kind = turnproto.FixKind
					r.Changes[2].Kind = turnproto.RemoveKind
					r.Changes[2].Before, r.Changes[2].After = r.Changes[2].After, nil
				}
				if tc == "later" {
					r.Turn.Mode = "later"
					r.Changes = r.Changes[:1]
				}
			}
			out := replyRender(t, r, s)
			text := liveText(out.Log.Blocks)
			switch tc {
			case "photo":
				want := "Logged roast chicken (240 g, 576 kcal). Logged roasted lemon (20 g, 6 kcal). Logged roasting oil (3 g, 27 kcal)."
				if text != want {
					t.Fatalf("%q != %q", text, want)
				}
			case "mixed":
				if strings.Contains(text, "Saved") || strings.Count(text, ".") != 3 {
					t.Fatal(text)
				}
			case "later":
				if text != "Saved 3 dishes for later." {
					t.Fatal(text)
				}
			default:
				if !strings.Contains(text, "You have had 79.8 g of protein today.") {
					t.Fatal(text)
				}
				if (tc == "unknown_protein") != strings.Contains(text, "unknown") {
					t.Fatal(text)
				}
			}
		})
	}
}

// The owner supplied this request on 2026-11-27. The model answer is a fixture.
func TestProtocolLiveWholeDayCorrection(t *testing.T) {
	testMoveDayReplay(t, "Everything that you logged for today with Pizza was from yesterday actually. So it is today I ate so far only the frango azeitona sandwhich")
}
