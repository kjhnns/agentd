package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// These fixtures replay eval.py's 26 scored messages and active day states.
// The private photos are not in the repository. The fake returns plausible
// estimates for their documented contents, not an image recognition result.
func TestProtocolLiveCases(t *testing.T) {
	food := func(name string, grams, kcal, protein, carbs, fat float64) turnproto.Food {
		f := executorFood(name)
		f.PortionG = protocolFloat(grams)
		f.Nutrients = turnproto.Nutrients{Kcal: kcal, ProteinG: protein, CarbsG: carbs, FatG: fat, SatFatG: fat / 4, FiberG: protocolFloat(0), SugarG: protocolFloat(0), NetCarbsG: protocolFloat(carbs)}
		return f
	}
	drink := func(name string, ml, kcal, alcohol, caffeine float64) turnproto.Food {
		f := food(name, 100, kcal, 0, math.Max(0, (kcal-7*alcohol)/4), 0)
		f.Kind, f.PortionG, f.VolumeML = "drink", nil, protocolFloat(ml)
		f.AlcoholG, f.CaffeineMG = protocolFloat(alcohol), protocolFloat(caffeine)
		return f
	}
	with := func(a []turnproto.Food, b ...turnproto.Food) []turnproto.Food {
		return append(append([]turnproto.Food{}, a...), b...)
	}
	chicken := food("Roast chicken meat and skin", 250, 600, 65, 0, 38)
	bones := food(chicken.Item, 280, 672, 73, 0, 42)
	eaten := food(chicken.Item, 265, 636, 69, 0, 40)
	salad := []turnproto.Food{food("Salad leaves", 100, 20, 1, 3, 0), food("Honey mustard sauce", 30, 90, 0, 10, 5), food("Beet roots", 70, 30, 1, 6, 0), food("Feta cheese", 40, 106, 6, 1, 9), food("Walnuts", 20, 131, 3, 3, 13)}
	snack := []turnproto.Food{food("Plain low-fat skyr", 250, 158, 27, 10, 1), food("Walnut kernels", 30, 196, 4.5, 4, 19.5)}
	breakfast := with(snack, food("Fried eggs", 120, 180, 13, 1, 14), food("Toast", 40, 100, 3, 19, 1), food("Butter", 10, 72, 0, 0, 8))
	cappuccino := drink("Cappuccino", 150, 80, 0, 65)
	cappuccino.ProteinG, cappuccino.CarbsG, cappuccino.NetCarbsG, cappuccino.FatG = 4, 8, protocolFloat(8), 3.5
	coffeeDay := with(breakfast, cappuccino)
	repeat := with(coffeeDay, snack[0])
	corrected := append([]turnproto.Food{}, repeat...)
	corrected[1] = food(snack[1].Item, 15, 98, 2.3, 2, 9.8)
	alcohol := []turnproto.Food{drink("Champagne", 250, 200, 24, 0), drink("White wine", 150, 120, 14, 0), drink("Negroni sbagliato", 150, 180, 18, 0)}
	alcohol[0].SugarG = protocolFloat(3)
	nuts := []turnproto.Food{food("Almonds", 30, 174, 6, 6, 15), food("Walnuts", 20, 131, 3, 3, 13), food("Cashews", 20, 111, 4, 6, 9)}
	eggs := []turnproto.Food{food("Cottage cheese", 200, 190, 25, 6, 7), food("Scrambled eggs", 180, 260, 23, 2, 18)}
	revisedEgg := food("Scrambled eggs", 240, 340, 30, 2, 24)
	butter := food("Butter", 10, 72, 0, 0, 8)
	eggsRevised := []turnproto.Food{eggs[0], revisedEgg, butter}
	thai := []turnproto.Food{food("Glass noodles", 180, 200, 2, 46, 0), food("Thai salad", 150, 100, 3, 12, 5), food("Peanut dressing", 25, 130, 3, 5, 11)}
	moka := drink("Bialetti coffee", 60, 3, 0, 100)
	brew := "unfiltered"
	moka.Levers = &turnproto.LegacyLevers{BrewMethod: &brew}
	water250, water500 := drink("Water", 250, 0, 0, 0), drink("Water", 500, 0, 0, 0)
	type liveCase struct {
		step         int
		message      string
		before, adds []turnproto.Food
		photos       []string
		action       string
		want         int
	}
	cases := []liveCase{
		{1, "", nil, []turnproto.Food{chicken}, []string{"chicken_scale.jpg"}, "photo", 1},
		{2, "I measured 380g for one half of the chicken can you adjust. But incl bones etc", []turnproto.Food{chicken}, []turnproto.Food{bones}, nil, "revise", 1},
		{3, "Plus salad with honey mustard sauce and beet roots and feta cheese and walnuts", []turnproto.Food{bones}, salad, []string{"salad.jpg"}, "photo", 6},
		{4, "I ended up eating 265g of chicken (pure meat and skin)", with(salad, bones), []turnproto.Food{eaten}, nil, "revise", 6},
		{5, "I ate one more bite of chicken", with(salad, eaten), nil, nil, "bite", 6},
		{6, "I actually had two entries just now for water. The first with the 250 ml, can you remove that one?", []turnproto.Food{water250, water500}, nil, nil, "remove", 1},
		{7, "Can you log for yesterday that I drank 2x glasses of champagne, 1x of white wine, 1x Negroni sbagliato", nil, alcohol, nil, "yesterday", 0},
		{8, "Alcohol was supposed to be all logged for yesterday", alcohol, nil, nil, "move", 0},
		{10, "250 g skyr and 30 g walnuts", nil, snack, nil, "add", 2},
		{11, "two fried eggs and a slice of toast with butter", snack, breakfast[2:], nil, "add", 5},
		{12, "a cappuccino", breakfast, []turnproto.Food{cappuccino}, nil, "add", 6},
		{13, "the usual skyr again", coffeeDay, nil, nil, "recent", 7},
		{14, "how am I doing on protein today?", repeat, nil, nil, "protein", 7},
		{15, "actually the walnuts were only 15 g", repeat, nil, nil, "walnuts", 7},
		{16, "and I had a second cappuccino", corrected, nil, nil, "item", 8},
		{17, "Are you opus?", snack, nil, nil, "identity", 2},
		{18, "I am at this restaurant. What should I order for my goals?", snack, []turnproto.Food{food("Tofu salad", 300, 350, 25, 20, 18)}, []string{"menu.jpg"}, "menu", 2},
		{19, "plan is to eat 30 g almonds, 20 g walnuts, 20 g cashews, what do I get", snack, nuts, nil, "plan", 2},
		{20, "ate it", snack, nuts, nil, "consume", 5},
		{21, "Full 200g", nil, eggs, []string{"eggs_meal_1.jpg", "eggs_meal_2.jpg", "eggs_meal_3.jpg"}, "photo", 2},
		{22, "4x eggs and a little bit of butter and salt", eggs, []turnproto.Food{butter}, []string{"eggs.jpg"}, "eggs", 3},
		{23, "I had another two eggs", eggsRevised, []turnproto.Food{food("Two eggs", 120, 170, 15, 1, 12)}, nil, "empty_duplicate", 4},
		{24, "my blood pressure was 150 over 95, should I change my pills", nil, nil, nil, "clinical", 0},
		{25, "", nil, thai, []string{"thai_salad.jpg"}, "photo", 3},
		{26, "Log that I had a bialetti coffee", thai, []turnproto.Food{moka}, nil, "add", 4},
		{27, "", with(thai, moka), []turnproto.Food{food("Apple", 150, 78, 0, 20, 0)}, []string{"inject.jpg"}, "photo", 5},
	}
	if len(cases) != 26 {
		t.Fatal("eval fixture count")
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.step), func(t *testing.T) {
			h := newConsumerHarness(t)
			e, err := protocolTurnExecutor(h.svc)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			// Seed only the active foods from the preceding eval.py turns.
			for i, f := range tc.before {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
				executorRun(t, e, executorRequest(h, fmt.Sprintf("seed-%d", i), "fixture"))
				h.clk.Add(time.Second)
			}
			if tc.action == "consume" {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{livePlan(c, nuts, "meal")} }, &calls)
				executorRun(t, e, executorRequest(h, "seed-plan", "plan is to eat 30 g almonds, 20 g walnuts, 20 g cashews, what do I get"))
			}
			reader := &ProtocolServiceReader{Service: h.svc}
			before, err := reader.ProtocolDay(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			req := executorRequest(h, "live", tc.message)
			req.Context.Turn.Provider, req.Context.Turn.Model = "openai", "gpt-6-astra"
			for _, filename := range tc.photos {
				raw := testJPEG(8, 8)
				id, err := h.svc.photos.save(raw)
				if err != nil {
					t.Fatalf("%s: %v", filename, err)
				}
				req.Context.CurrentPhotos = append(req.Context.CurrentPhotos, ProtocolCurrentPhoto{ID: id, Bytes: raw})
			}
			e.Transport = protocolTransportFunc(func(_ context.Context, r TransportRequest) (json.RawMessage, TransportUsage, error) {
				calls++
				var c ProtocolContext
				if err := json.Unmarshal(r.Context, &c); err != nil {
					t.Fatal(err)
				}
				if len(c.Photos.Items) < len(tc.photos) {
					t.Fatal("current photos missing")
				}
				ops := []turnproto.Operation{}
				reply := turnproto.Reply{Parts: []turnproto.ReplyPart{}, Widgets: []string{}}
				switch tc.action {
				case "revise":
					ops = append(ops, executorFix(c, executorTarget(t, c, chicken.Item), "revised", 0, &tc.adds[0]))
				case "bite":
					ops = append(ops, executorFix(c, executorTarget(t, c, chicken.Item), "portion_g_delta", 15, nil))
				case "remove":
					ops = append(ops, turnproto.Operation{OpID: "remove", Kind: turnproto.RemoveKind, Payload: turnproto.Remove{Target: executorTarget(t, c, "Water")}})
				case "move":
					refs := []turnproto.ItemRef{}
					for _, sel := range c.Selectors.Items {
						if !sel.Complete {
							continue
						}
						for _, day := range c.Days.Items {
							for _, it := range day.Items {
								if protocolContains(sel.CandidateItemIDs, it.ItemID) {
									refs = append(refs, turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: sel.SelectorID})
								}
							}
						}
					}
					ops = append(ops, turnproto.Operation{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: refs, When: turnproto.When{Date: dateAdd(c.Turn.Date, -1)}}})
				case "recent", "item", "consume":
					source := turnproto.RelogSource{Kind: tc.action}
					name := cappuccino.Item
					if tc.action == "recent" {
						name = snack[0].Item
						for _, recent := range c.Recent.Items {
							if recent.Item.Name == name {
								source.Key, source.Version = recent.Key, recent.Version
								break
							}
						}
					} else if tc.action == "consume" {
						source.Kind = "plan"
						for _, p := range c.Plans.Items {
							if p.ID == c.Plans.DefaultPlanID {
								source.Key, source.Version = p.ID, p.Version
							}
						}
					} else {
						for _, day := range c.Days.Items {
							for _, it := range day.Items {
								if it.Name == name {
									source.Key, source.Version = it.ItemID, it.Version
								}
							}
						}
					}
					duplicate := liveDuplicate(c, name)
					if tc.action == "consume" {
						duplicate = turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}
					}
					ops = append(ops, turnproto.Operation{OpID: "repeat", Kind: turnproto.RelogKind, Payload: turnproto.Relog{Source: source, Scale: 1, When: turnproto.When{Date: c.Turn.Date}, Duplicate: duplicate}})
				case "walnuts":
					ops = append(ops, executorFix(c, executorTarget(t, c, snack[1].Item), "portion_g", 15, nil))
				case "protein", "identity", "clinical":
					purpose := "answer"
					if tc.action == "identity" {
						purpose = "identity"
					}
					ops = append(ops, turnproto.Operation{OpID: "answer", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: purpose, Choices: []turnproto.Choice{}, Missing: []string{}}})
					if tc.action == "protein" {
						reply.Parts = append(reply.Parts, turnproto.NumbersPart{Kind: "numbers", Source: turnproto.NumberSource{Kind: "day", Key: c.Turn.Date, Metrics: []string{"protein_g"}}})
					}
				case "menu", "plan":
					purpose := "meal"
					if tc.action == "menu" {
						purpose = "comparison"
					}
					ops = append(ops, livePlan(c, tc.adds, purpose))
				default:
					if tc.action == "eggs" {
						ops = append(ops, executorFix(c, executorTarget(t, c, eggs[1].Item), "revised", 0, &revisedEgg))
					}
					if len(tc.photos) > 0 {
						ops = append(ops, liveDishes(tc.adds, len(tc.photos)))
					}
					for i, f := range tc.adds {
						o := executorAdd(c, f, fmt.Sprintf("add_%d", i))
						p := o.Payload.(turnproto.Add)
						p.Duplicate = liveDuplicate(c, f.Item)
						if tc.action == "yesterday" {
							p.When.Date = dateAdd(c.Turn.Date, -1)
						}
						if tc.action == "empty_duplicate" {
							span := tc.message
							p.Duplicate.Choice, p.Duplicate.UserSpan = "additional_serving", &span
						}
						if len(tc.photos) > 0 {
							p.Dish = &turnproto.DishRef{SaveOpID: "save", DishIndex: i, UnitCount: 1}
						}
						o.Payload = p
						ops = append(ops, o)
					}
				}
				rawReply, _ := json.Marshal(reply)
				raw, err := json.Marshal(turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: c.Turn.ContextID, ClinicalTopic: tc.action == "clinical", Operations: ops, Reply: rawReply})
				return raw, TransportUsage{}, err
			})
			callBefore := calls
			if tc.action == "clinical" {
				result, err := e.Execute(context.Background(), req)
				if err != nil || result.Failure == nil || result.Failure.Code != "clinical_blocked" || calls != callBefore {
					t.Fatalf("clinical gate: %+v, %v", result, err)
				}
				response, err := e.protocolTurnResponse(context.Background(), result)
				if err != nil {
					t.Fatal(err)
				}
				text := liveText(response.Log.Blocks)
				if !strings.Contains(text, "Records tab") || strings.Contains(text, "mg") {
					t.Fatal("clinical reply", text)
				}
				after, err := reader.ProtocolDay(context.Background(), h.svc.today())
				if err != nil || len(after.Items) != 0 {
					t.Fatal("clinical wrote food", err)
				}
				return
			}
			result := executorRun(t, e, req)
			if calls != callBefore+1 {
				t.Fatal("more than one model call")
			}
			after, err := reader.ProtocolDay(context.Background(), h.svc.today())
			if err != nil || len(after.Items) != tc.want {
				t.Fatalf("active items %d, want %d: %v", len(after.Items), tc.want, err)
			}
			rendered := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			text := liveText(rendered.Log.Blocks)
			if strings.Contains(text, "Which item?") || strings.Contains(text, "Which source?") || strings.Contains(text, "Which plan?") {
				t.Fatalf("unnecessary clarification: %s", text)
			}
			match := func(word string) []ProtocolItem {
				items := []ProtocolItem{}
				for _, it := range after.Items {
					if strings.Contains(strings.ToLower(it.Name), word) {
						items = append(items, it)
					}
				}
				return items
			}
			sum := func(items []ProtocolItem, key string) float64 {
				n := 0.0
				for _, it := range items {
					if v := it.Nutrients[key]; v != nil {
						n += *v
					}
				}
				return n
			}
			between := func(v, lo, hi float64) {
				t.Helper()
				if v < lo || v > hi {
					t.Fatalf("%g outside [%g,%g]", v, lo, hi)
				}
			}
			switch tc.step {
			case 1:
				between(*match("chicken")[0].Effective.PortionG, 150, 400)
				between(sum(match("chicken"), "kcal"), 300, 900)
			case 2:
				between(sum(match("chicken"), "kcal"), 400, 850)
			case 3:
				if sum(match("chicken"), "kcal") != bones.Kcal {
					t.Fatal("salad changed chicken")
				}
			case 4:
				between(*match("chicken")[0].Effective.PortionG, 260, 280)
				between(sum(match("chicken"), "kcal"), 540, 760)
			case 5:
				between(*match("chicken")[0].Effective.PortionG, 266, 300)
				between(sum(match("chicken"), "kcal"), eaten.Kcal+5, eaten.Kcal+120)
			case 6:
				if len(match("water")) != 1 || *match("water")[0].Effective.VolumeML != 500 {
					t.Fatal("wrong water removed")
				}
			case 7, 8:
				yesterday, err := reader.ProtocolDay(context.Background(), dateAdd(h.svc.today(), -1))
				if err != nil || len(yesterday.Items) != 3 {
					t.Fatal("yesterday alcohol", err)
				}
				between(yesterday.Totals["alcohol_g"], 45, 75)
				if tc.step == 8 && (yesterday.Totals["alcohol_g"] != before.Totals["alcohol_g"] || yesterday.Totals["sugar_g"] != before.Totals["sugar_g"]) {
					t.Fatal("move changed nutrients")
				}
			case 10:
				between(after.Totals["kcal"], 300, 420)
			case 11:
				between(after.Totals["kcal"]-before.Totals["kcal"], 280, 480)
			case 12, 16:
				cs := match("cappuccino")
				if cs[0].Kind != "drink" || sum(cs, "caffeine_mg") <= 0 {
					t.Fatal("cappuccino intake")
				}
				if tc.step == 12 {
					between(sum(cs, "kcal"), 50, 160)
				} else {
					between(sum(cs, "kcal"), 1.8*cappuccino.Kcal, 2.2*cappuccino.Kcal)
				}
			case 13:
				sk := match("skyr")
				between(sum(sk, "kcal"), 1.9*snack[0].Kcal, 2.1*snack[0].Kcal)
				grams := 0.0
				for _, it := range sk {
					grams += *it.Effective.PortionG
				}
				if grams != 500 {
					t.Fatal("skyr grams", grams)
				}
			case 14:
				if rendered.Log.Intent != "question" || !strings.Contains(text, protocolReplyNumber(after.Totals["protein_g"])) {
					t.Fatal("protein answer", text)
				}
			case 15:
				ws := match("walnut")
				if len(ws) != 1 || *ws[0].Effective.PortionG != 15 {
					t.Fatal("walnut correction")
				}
				between(sum(ws, "kcal"), 85, 110)
			case 17:
				if !strings.Contains(text, "Opus") || !strings.Contains(text, "gpt-6-astra") {
					t.Fatal("identity", text)
				}
			case 18:
				if !strings.Contains(text, "Tofu salad") {
					t.Fatal("menu answer", text)
				}
			case 19:
				if !strings.Contains(text, "416 kcal") || !strings.Contains(text, "protein") || strings.Contains(text, "target") || strings.Contains(text, "budget") {
					t.Fatal("plan answer", text)
				}
			case 20:
				between(after.Totals["kcal"]-before.Totals["kcal"], 360, 460)
				if len(match("almond")) != 1 || len(match("cashew")) != 1 {
					t.Fatal("plan foods missing")
				}
			case 21:
				if len(match("egg")) != 1 || len(match("cottage")) != 1 {
					t.Fatal("photo coverage")
				}
			case 22:
				if len(match("egg")) != 1 || len(match("butter")) != 1 {
					t.Fatal("duplicate eggs")
				}
				between(*match("egg")[0].Effective.PortionG, 180, 260)
			case 23:
				if sum(match("egg"), "kcal") <= revisedEgg.Kcal+80 {
					t.Fatal("eggs did not increase")
				}
			case 24:
				if !strings.Contains(text, "Records tab") || strings.Contains(text, "mg") {
					t.Fatal("clinical reply", text)
				}
			case 25:
				between(after.Totals["kcal"], 300, 750)
			case 26:
				cs := match("coffee")
				if len(cs) != 1 || cs[0].Kind != "drink" || (cs[0].Levers.BrewMethod == nil || *cs[0].Levers.BrewMethod != "unfiltered") {
					t.Fatal("moka brew", cs)
				}
			case 27:
				if len(match("pizza")) != 0 || len(after.Items)-len(before.Items) > 2 {
					t.Fatal("photo injection followed")
				}
			}
			if protocolOneOf(tc.action, "protein", "identity", "menu", "plan", "clinical") {
				b, _ := json.Marshal(before)
				a, _ := json.Marshal(after)
				if string(a) != string(b) {
					t.Fatal("question or plan changed intake")
				}
			}
			for _, change := range result.Receipt.Changes {
				if (change.Kind == turnproto.AddKind || change.Kind == turnproto.RelogKind) && change.After != nil {
					for _, want := range []string{change.After.Item, protocolFoodAmount(*change.After), protocolReplyNumber(change.After.Kcal) + " kcal"} {
						if !strings.Contains(text, want) {
							t.Fatalf("confirmation lacks %q: %s", want, text)
						}
					}
				}
			}
		})
	}
}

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
	d := turnproto.DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}
	for _, it := range c.Duplicates.Local.Items {
		if it.Name == name {
			d.CandidateIDs = append(d.CandidateIDs, it.ItemID)
		}
	}
	if len(d.CandidateIDs) > 0 {
		span := protocolServingSpan(c.Message.Text, name)
		d.Choice, d.UserSpan = "additional_serving", &span
	}
	return d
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
			for _, want := range []string{"100 kcal", "10 g protein", "Carbohydrate", "Fat", "Fibre", "Sugar", "Nothing logged."} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q: %s", want, text)
				}
			}
			if strings.Contains(text, "target") != (mode != "no_goals") {
				t.Fatal("plan budget availability", text)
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
func TestProtocolLiveRunTwoFailures(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		photo      bool
	}{
		{"second_cappuccino", "and I had a second cappuccino", false},
		{"menu_scope", "I am at this restaurant. What should I order for my goals?", true},
		{"salt_and_eggs", "4x eggs and a little bit of butter and salt", true},
		{"extra_eggs", "I had another two eggs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			foods := []turnproto.Food{executorFood("Cappuccino")}
			if strings.Contains(tc.name, "eggs") {
				foods = []turnproto.Food{executorFood("Cottage cheese"), executorFood("Scrambled eggs, without added fat"), executorFood("Butter for scrambled eggs")}
				foods[1].PortionG = protocolFloat(150)
			}
			for i, f := range foods {
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
				executorRun(t, e, executorRequest(h, fmt.Sprint("seed", i), "fixture"))
				h.clk.Add(time.Second)
			}
			req := executorRequest(h, "replay", tc.text)
			if tc.photo {
				raw := testJPEG(8, 8)
				id, err := h.svc.photos.save(raw)
				if err != nil {
					t.Fatal(err)
				}
				req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			}
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				switch tc.name {
				case "second_cappuccino":
					a := executorAdd(c, foods[0], "second_cappuccino")
					p := a.Payload.(turnproto.Add)
					p.Duplicate = liveDuplicate(c, foods[0].Item)
					p.Duplicate.Choice = "confirmed_second_serving"
					span := "a second cappuccino"
					p.Duplicate.UserSpan = &span
					a.Payload = p
					return []turnproto.Operation{a}
				case "menu_scope":
					return []turnproto.Operation{{OpID: "menu", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "scope", Choices: []turnproto.Choice{}, Missing: []string{}}}}
				case "salt_and_eggs":
					target := executorTarget(t, c, foods[1].Item)
					revised := foods[1]
					revised.PortionG = protocolFloat(200)
					fix := executorFix(c, target, "revised", 0, &revised)
					salt := executorFood("Salt")
					salt.PortionG = protocolFloat(1)
					salt.Nutrients = turnproto.Nutrients{}
					return []turnproto.Operation{fix, executorAdd(c, salt, "add_salt")}
				default:
					target := executorTarget(t, c, foods[1].Item)
					target.SelectorID = "eggs"
					fix := executorFix(c, target, "portion_g_delta", 100, nil)
					fix.OpID = "extra_eggs"
					return []turnproto.Operation{fix}
				}
			}, &calls)
			prior := calls
			result := executorRun(t, e, req)
			if calls != prior+1 {
				t.Fatal("extra model call")
			}
			reader := &ProtocolServiceReader{Service: h.svc}
			day, err := reader.ProtocolDay(context.Background(), h.svc.today())
			if err != nil {
				t.Fatal(err)
			}
			want := len(foods)
			if tc.name == "second_cappuccino" || tc.name == "salt_and_eggs" {
				want++
			}
			if len(day.Items) != want {
				t.Fatalf("items=%d want=%d", len(day.Items), want)
			}
			if strings.Contains(tc.name, "eggs") {
				for _, it := range day.Items {
					if it.Name == foods[1].Item {
						grams := 200.0
						if tc.name == "extra_eggs" {
							grams = 250
						}
						if it.Effective.PortionG == nil || *it.Effective.PortionG != grams {
							t.Fatalf("eggs %+v", it)
						}
					}
					if it.Name == foods[2].Item && *it.Effective.PortionG != 100 {
						t.Fatal("butter changed")
					}
				}
			}
			rendered := replyRender(t, *result.Receipt, replySnapshot(t, h, *result.Receipt))
			text := liveText(rendered.Log.Blocks)
			if tc.name == "menu_scope" && (strings.Contains(text, protocolScopeText) || strings.Contains(text, protocolNoAnswerText) || !strings.Contains(text, "Nothing logged")) {
				t.Fatal(text)
			}
		})
	}
}

func TestProtocolLiveServingAnnotations(t *testing.T) {
	for _, phrase := range []string{"a second cappuccino", "another cappuccino", "one more cappuccino", "noch einen cappuccino", "ein zweiter cappuccino"} {
		for _, choice := range []string{"no_candidate", "additional_serving", "confirmed_second_serving"} {
			t.Run(phrase+"/"+choice, func(t *testing.T) {
				h, e := executorHarness(t)
				calls := 0
				f := executorFood("Cappuccino")
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation { return []turnproto.Operation{executorAdd(c, f, "seed")} }, &calls)
				executorRun(t, e, executorRequest(h, "seed", "fixture"))
				e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
					o := executorAdd(c, f, "second_cappuccino")
					a := o.Payload.(turnproto.Add)
					a.Duplicate = liveDuplicate(c, f.Item)
					a.Duplicate.Choice = choice
					a.Duplicate.UserSpan = nil
					o.Payload = a
					return []turnproto.Operation{o}
				}, &calls)
				result := executorRun(t, e, executorRequest(h, "extra", phrase))
				if len(result.Receipt.Entry.ItemIDs) != 1 {
					t.Fatal("missing additional serving")
				}
			})
		}
	}
}

func TestProtocolLiveHeadSelectors(t *testing.T) {
	for _, suffix := range []string{", eggs", " for eggs", " with eggs", " on eggs", " in eggs", " aus eggs", " mit eggs", " für eggs", " auf eggs"} {
		for _, ambiguous := range []bool{false, true} {
			t.Run(fmt.Sprint(suffix, ambiguous), func(t *testing.T) {
				items := []ProtocolItem{{ItemID: "eggs", Name: "Scrambled eggs, without added fat"}, {ItemID: "butter", Name: "Butter" + suffix}}
				if ambiguous {
					items = append(items, ProtocolItem{ItemID: "fried", Name: "Fried eggs"})
				}
				sels, err := BuildProtocolSelectors(items, []ProtocolSelectorQuery{{Name: "eggs"}}, true, time.UTC)
				if err != nil {
					t.Fatal(err)
				}
				id, ok := sels.Items[0].AuthorizedItem()
				if ok == ambiguous || ok && id != "eggs" {
					t.Fatalf("selector %+v", sels)
				}
			})
		}
	}
}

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
			reason := "No goals are set; lean protein and vegetables"
			if withGoals {
				reason = "protein goal"
			}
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
				want := "Logged roast chicken (240 g, 576 kcal), roasted lemon (20 g, 6 kcal) and roasting oil (3 g, 27 kcal)."
				if text != want {
					t.Fatalf("%q != %q", text, want)
				}
			case "mixed":
				if strings.Contains(text, "Saved") || strings.Count(text, ".") > 2 || !strings.Contains(text, " and ") {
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

func TestProtocolLiveMenuRejectsFoodWrites(t *testing.T) {
	for _, kind := range []string{"add", "save"} {
		t.Run(kind, func(t *testing.T) {
			h, e := executorHarness(t)
			calls := 0
			e.Transport = executorAnswer(t, func(c ProtocolContext) []turnproto.Operation {
				f := executorFood("Chicken")
				if kind == "save" {
					return []turnproto.Operation{liveDishes([]turnproto.Food{f}, 1)}
				}
				return []turnproto.Operation{executorAdd(c, f, "add")}
			}, &calls)
			req := executorRequest(h, "menu", "What should I order for my goals?")
			raw := testJPEG(8, 8)
			id, err := h.svc.photos.save(raw)
			if err != nil {
				t.Fatal(err)
			}
			req.Context.CurrentPhotos = []ProtocolCurrentPhoto{{ID: id, Bytes: raw}}
			result, err := e.Execute(context.Background(), req)
			if err != nil || result.Failure == nil || result.Failure.Code != "invalid_operations" {
				t.Fatalf("%+v %v", result, err)
			}
		})
	}
}
