package turnproto

import (
	"reflect"
	"testing"
)

func assertIntents(t *testing.T, r Result, want []WriteIntent) {
	t.Helper()
	got := WriteIntents(r)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("intents\ngot: %s\nwant: %s", mustJSON(t, got), mustJSON(t, want))
	}
	// Plain intents can cross a serialization boundary without losing fields.
	if !reflect.DeepEqual(got, clone(got)) {
		t.Fatal("intent serialization changed fields")
	}
}

func expectedNewFood(f Food, when When, photos []string) Item {
	return Item{When: when, Food: clone(f), Base: clone(f), Share: 1, FuelOwned: true, PhotoIDs: photos}
}

func expectedHalfBase() Food {
	f := testFood("rice")
	f.PortionG = ptr(50)
	f.Nutrients = Nutrients{Kcal: 100, ProteinG: 5, CarbsG: 15, FatG: 2, SatFatG: .5, NetCarbsG: ptr(12.5), FiberG: ptr(2.5), SugarG: ptr(1)}
	return f
}

func TestWriteIntentsAddTwoItems(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "reverse"}[reverse], func(t *testing.T) {
			ops := []Operation{add("z", "beans"), add("a", "bread")}
			if reverse {
				ops[0], ops[1] = ops[1], ops[0]
			}
			var want []WriteIntent
			for _, o := range ops {
				p := o.Payload.(Add)
				want = append(want, WriteIntent{OpID: o.OpID, Kind: AddKind, NewItem: &NewItemWrite{Item: expectedNewFood(p.Item, p.When, nil), Duplicate: p.Duplicate}})
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, testContext(), ops...)), want)
		})
	}
}

func TestWriteIntentsFixForms(t *testing.T) {
	for _, tc := range []struct {
		form   string
		value  float64
		volume bool
	}{{"share", .5, false}, {"count_delta", -1, false}, {"portion_g", 50, false}, {"portion_g_delta", -100, false}, {"volume_ml", 50, true}, {"volume_ml_delta", -100, true}, {"revised", 0, false}} {
		t.Run(tc.form, func(t *testing.T) {
			c := testContext()
			before := clone(c.Items["i1"])
			before.Dish = &Association{SpreadID: "sp_old", DishID: "d2", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}, Count: 6}
			food := expectedHalfBase()
			if tc.volume {
				before.Base.Kind, before.Food.Kind, food.Kind = "drink", "drink", "drink"
				before.Base.VolumeML, before.Base.PortionG = before.Base.PortionG, nil
				before.Food.VolumeML, before.Food.PortionG = before.Food.PortionG, nil
				food.VolumeML, food.PortionG = food.PortionG, nil
				before.Dish.Unit.ML, before.Dish.Unit.G = before.Dish.Unit.G, nil
			}
			c.Items["i1"] = clone(before)
			f := fix("f", tc.form, tc.value).Payload.(Fix)
			after := clone(before)
			after.Food, after.Share, after.Dish.Count = food, .5, 2
			if tc.form == "revised" {
				food.Item = "renamed rice"
				f.Change = Change{Form: "revised", Revised: &food}
				after.Food, after.Base, after.Share = food, clone(food), 1
			}
			want := []WriteIntent{{OpID: "f", Kind: FixKind, Mutation: &MutationWrite{ItemID: "i1", Before: before, After: &after, Change: &f.Change, Evidence: &f.Evidence}}}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, op("f", FixKind, f))), want)
		})
	}
}

func TestWriteIntentsMutationOrder(t *testing.T) {
	for _, tc := range []struct {
		name              string
		fix, move, remove bool
	}{{"fix then move", true, true, false}, {"remove", false, false, true}, {"fix move remove", true, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			before := clone(c.Items["i1"])
			before.When.Time = sp("12:30")
			c.Items["i1"] = clone(before)
			var ops []Operation
			var want []WriteIntent
			if tc.fix {
				f := fix("f", "share", .5)
				p := f.Payload.(Fix)
				after := clone(before)
				after.Food, after.Share = expectedHalfBase(), .5
				ops = append(ops, f)
				want = append(want, WriteIntent{OpID: "f", Kind: FixKind, Mutation: &MutationWrite{ItemID: "i1", Before: clone(before), After: itemPtr(after), Change: &p.Change, Evidence: &p.Evidence}})
				before = after
			}
			if tc.move {
				after := clone(before)
				after.When.Date = "2026-11-24"
				ops = append(ops, move("m"))
				want = append(want, WriteIntent{OpID: "m", Kind: MoveKind, Mutation: &MutationWrite{ItemID: "i1", Before: clone(before), After: itemPtr(after)}})
				before = after
			}
			if tc.remove {
				ops = append(ops, remove("r"))
				want = append(want, WriteIntent{OpID: "r", Kind: RemoveKind, Mutation: &MutationWrite{ItemID: "i1", Before: before}})
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, ops...)), want)
		})
	}
}

func TestWriteIntentsRelogScale(t *testing.T) {
	for _, kind := range []string{"item", "recent"} {
		t.Run(kind, func(t *testing.T) {
			c := testContext()
			c.Metrics["x_old"] = Metric{Unit: "servings", Describe: "retained"}
			c.Metrics["x_new"] = Metric{Unit: "count", Describe: "new", Active: true}
			it := c.Items["i1"]
			it.Food.Custom = map[string]*float64{"x_old": ptr(12.3)}
			it.Food.Levers = &LegacyLevers{NutsG: ptr(3.3), BrewMethod: sp("filtered")}
			it.Food.SugarG = nil
			it.Dish = &Association{SpreadID: "sp_old", DishID: "d1", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}, Count: 6}
			c.Items["i1"] = it
			c.Recent["recent"] = Source{Version: "v1", Selected: true, Item: it}
			key := "i1"
			if kind == "recent" {
				key = "recent"
			}
			o := relog("r", kind, key, .5)
			p := o.Payload.(Relog)
			f := testFood("rice")
			f.PortionG = ptr(75)
			f.Nutrients = Nutrients{Kcal: 150, ProteinG: 7.5, CarbsG: 22.5, FatG: 3, SatFatG: .8, NetCarbsG: ptr(18.8), FiberG: ptr(3.8)}
			f.Custom = map[string]*float64{"x_old": ptr(6.15), "x_new": nil}
			f.Levers = &LegacyLevers{NutsG: ptr(1.7), BrewMethod: sp("filtered")}
			item := expectedNewFood(f, p.When, []string{"old_photo"})
			item.Dish = &Association{SpreadID: "sp_old", DishID: "d1", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(25)}, Count: 3}
			want := []WriteIntent{{OpID: "r", Kind: RelogKind, NewItem: &NewItemWrite{Item: item, Source: &p.Source, Duplicate: p.Duplicate}}}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, o)), want)
		})
	}
}

func TestWriteIntentsPlanThenAteIt(t *testing.T) {
	for _, purpose := range []string{"meal", "comparison"} {
		t.Run(purpose, func(t *testing.T) {
			c := testContext()
			c.Mode = "question"
			p := plan("p").Payload.(Plan)
			p.Purpose = purpose
			p.Items = []Food{testFood("beans"), testFood("bread")}
			items := []Item{expectedNewFood(p.Items[0], When{Date: c.Today}, nil), expectedNewFood(p.Items[1], When{Date: c.Today}, nil)}
			totals := Totals{Values: map[string]float64{"kcal": 400, "protein_g": 20, "carbs_g": 60, "fat_g": 8, "sat_fat_g": 2, "net_carbs_g": 50, "fiber_g": 10, "sugar_g": 4, "water_ml": 0, "caffeine_mg": 0, "alcohol_g": 0}, Unknown: map[string]int{"kcal": 0, "protein_g": 0, "carbs_g": 0, "fat_g": 0, "sat_fat_g": 0, "net_carbs_g": 0, "fiber_g": 0, "sugar_g": 0, "water_ml": 0, "caffeine_mg": 2, "alcohol_g": 2}}
			r := mustSimulate(t, mustValidate(t, c, op("p", PlanKind, p)))
			assertIntents(t, r, []WriteIntent{{OpID: "p", Kind: PlanKind, Plan: &Preview{Plan: p, Items: items, Totals: totals}}})
			if len(r.Days) != 0 {
				t.Fatal("plan wrote intake")
			}
			// The executor assigns a durable key and version to the artifact.
			c.Mode = "auto"
			c.Plans["stored_plan"] = FrozenPlan{Version: "v1", Purpose: purpose, Items: clone(WriteIntents(r)[0].Plan.Items), Selected: true, ConfirmedMeal: true}
			o := relog("eat", "plan", "stored_plan", 1)
			if purpose == "comparison" {
				wantInvalid(t, c, "plan", o)
				return
			}
			copy := o.Payload.(Relog)
			want := []WriteIntent{{OpID: "eat", Kind: RelogKind, ConsumePlan: &PlanConsumption{Key: "stored_plan", Version: "v1", ConfirmedMeal: true}}}
			for i, it := range items {
				want = append(want, WriteIntent{OpID: "eat", Kind: RelogKind, NewItem: &NewItemWrite{Index: i, Item: it, Source: &copy.Source, Duplicate: copy.Duplicate}})
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, o)), want)
			stored := c.Plans["stored_plan"]
			stored.Consumed = true
			c.Plans["stored_plan"] = stored
			wantInvalid(t, c, "plan", relog("another_client", "plan", "stored_plan", 1))
		})
	}
}

func TestWriteIntentsDishIndexes(t *testing.T) {
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		t.Run(string(rune('0'+order[0])), func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo0", "photo1", "photo2"}
			s := save("s").Payload.(SaveDishes)
			s.PhotoIndexes = []int{2, 0}
			d := clone(s.Dishes[0])
			d.Name, d.PhotoIndex = "bread", 1
			s.Dishes = append(s.Dishes, d)
			ops := []Operation{op("s", SaveDishesKind, s)}
			want := []WriteIntent{{OpID: "s", Kind: SaveDishesKind, Spread: &SpreadWrite{Title: "Lunch", PhotoIDs: []string{"photo2", "photo0"}, Dishes: []DishTemplate{{ID: "d1", Dish: s.Dishes[0]}, {ID: "d2", Dish: s.Dishes[1]}}}}}
			for _, index := range order {
				id := []string{"a", "b"}[index]
				p := add(id, s.Dishes[index].Name).Payload.(Add)
				p.Dish = &DishRef{SaveOpID: "s", DishIndex: index, UnitCount: 1}
				ops = append(ops, op(id, AddKind, p))
				item := expectedNewFood(p.Item, p.When, []string{"photo0", "photo1", "photo2"})
				item.Dish = &Association{SaveOpID: "s", DishID: []string{"d1", "d2"}[index], Unit: s.Dishes[index].Unit, Count: 1}
				want = append(want, WriteIntent{OpID: id, Kind: AddKind, NewItem: &NewItemWrite{Item: item, Duplicate: p.Duplicate}})
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, ops...)), want)
		})
	}
}

func TestWriteIntentsAskProposalAndIsolation(t *testing.T) {
	for _, purpose := range []string{"answer", "identity", "scope", "no_food", "clarify"} {
		t.Run(purpose, func(t *testing.T) {
			o := ask("q", purpose)
			if purpose == "clarify" {
				p := o.Payload.(Ask)
				p.Missing = []string{"item"}
				o.Payload = p
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, testContext(), o)), nil)
		})
	}
	c := testContext()
	c.Profile = Full
	o := proposal(t, proposalDocument())
	r := mustSimulate(t, mustValidate(t, c, o))
	p := o.Payload.(ProposeGoals)
	p.Document = sparseGoals(p.Document)
	assertIntents(t, r, []WriteIntent{{OpID: o.OpID, Kind: ProposeGoalsKind, Proposal: &p}})
	assertIntents(t, Result{}, nil)
	r = mustSimulate(t, mustValidate(t, c, add("a", "beans"), fix("f", "share", .5), plan("p")))
	want := WriteIntents(r)
	changed := WriteIntents(r)
	changed[0].NewItem.Item.Food.Custom["injected"] = ptr(1)
	changed[1].Mutation.After.Food.Kcal = 999
	changed[1].Mutation.Change.Value = ptr(4)
	changed[2].Plan.Totals.Values["kcal"] = 999
	r.NewItems[0].Item.Food.Kcal = 888
	r.Steps[0].After.Food.Kcal = 888
	assertIntents(t, r, want)
}

func TestWriteIntentsGroupMove(t *testing.T) {
	for _, order := range [][]string{{"i1", "i2"}, {"i2", "i1"}} {
		t.Run(order[0], func(t *testing.T) {
			c := testContext()
			second := clone(c.Items["i1"])
			second.ID, second.Version = "i2", "v2"
			c.Items["i2"] = second
			c.Selectors["group"] = Selector{Candidates: []string{"i1", "i2"}, Resolved: []string{"i1", "i2"}, Complete: true, Group: true}
			p := Move{When: When{Date: "2026-11-24"}}
			var want []WriteIntent
			for _, id := range order {
				before := clone(c.Items[id])
				after := clone(before)
				after.When = p.When
				p.Targets = append(p.Targets, ItemRef{ItemID: id, Version: before.Version, SelectorID: "group"})
				want = append(want, WriteIntent{OpID: "m", Kind: MoveKind, Mutation: &MutationWrite{ItemID: id, Before: before, After: &after}})
			}
			assertIntents(t, mustSimulate(t, mustValidate(t, c, op("m", MoveKind, p))), want)
		})
	}
}

func TestWriteIntentsNoPartialList(t *testing.T) {
	badDate := add("bad", "bread").Payload.(Add)
	badDate.When.Date = "2026-11-26"
	for _, last := range []Operation{op("bad", AddKind, badDate), add("duplicate", "beans"), remove("missing")} {
		t.Run(last.OpID, func(t *testing.T) {
			c := testContext()
			c.Items = nil
			n, errs := Validate(testAnswer(add("a", "beans"), last), c)
			if n != nil || len(errs) == 0 {
				t.Fatal("invalid suffix returned a normalized prefix")
			}
			r, errs := Simulate(n)
			if len(errs) == 0 || len(WriteIntents(r)) != 0 {
				t.Fatal("invalid suffix produced write intents")
			}
		})
	}
}
