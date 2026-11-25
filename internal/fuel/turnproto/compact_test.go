package turnproto

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCompactDishItems(t *testing.T) {
	for _, tc := range []struct {
		name           string
		count          float64
		drink, details bool
	}{
		{"food", 2, false, false}, {"drink", 1.5, true, false}, {"provenance", 3, false, true}, {"fractional", .333, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			c.Metrics = map[string]Metric{"x_test": {Unit: "g", Describe: "Test amount", Active: true}}
			s := save("s").Payload.(SaveDishes)
			d := &s.Dishes[0]
			d.PerUnit.Kcal = 200.04
			d.Levers = &LegacyLevers{NutsG: ptr(1.03)}
			if tc.drink {
				d.Kind = "drink"
				d.Unit.ML, d.Unit.G = d.Unit.G, nil
			}
			compact := Add{When: When{Date: c.Today}, Dish: &DishRef{SaveOpID: "s", UnitCount: tc.count}, Template: &DishItem{SugarG: ptr(3.2), Custom: map[string]*float64{"x_test": ptr(.1234567890123)}}, Duplicate: DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}
			if tc.details {
				compact.Template.Details = &DishItemDetails{PortionBasis: "stated", FoodClass: "other", Assumption: "all_eaten"}
			}
			n := mustValidate(t, c, op("s", SaveDishesKind, s), op("a", AddKind, compact))
			result := mustSimulate(t, n)
			food := result.NewItems[0].Item.Food
			if food.Kcal != round(200.04*tc.count) || val(food.SugarG) != 3.2 || val(food.Custom["x_test"]) != .1234567890123 || val(food.Levers.NutsG) != round(1.03*tc.count) {
				t.Fatalf("lost values: %+v", food)
			}
			if food.Item != d.Name || food.Kind != d.Kind || val(food.PortionG)+val(food.VolumeML) != round(100*tc.count) {
				t.Fatalf("wrong template identity or amount: %+v", food)
			}
			full := compact
			f := Food{Item: d.Name, Kind: d.Kind, PortionG: d.Unit.G, VolumeML: d.Unit.ML, PortionBasis: "photo_estimate", FoodClass: "other", Assumption: "portion_estimate", Nutrients: d.PerUnit.nutrients(), Levers: d.Levers}
			f = scaleFood(f, tc.count)
			f.Custom, f.SugarG = compact.Template.Custom, compact.Template.SugarG
			if tc.details {
				f.PortionBasis, f.Assumption = "stated", "all_eaten"
			}
			full.Item, full.Template = f, nil
			old := mustSimulate(t, mustValidate(t, c, op("s", SaveDishesKind, s), op("a", AddKind, full)))
			if !reflect.DeepEqual(result, old) {
				t.Fatalf("compact and full differ:\n%+v\n%+v", result, old)
			}
			if !reflect.DeepEqual(WriteIntents(result), WriteIntents(old)) {
				t.Fatal("write intents differ")
			}
			if tc.details && food.PortionBasis != "stated" {
				t.Fatal("lost provenance")
			}
		})
	}
}

func TestCompactPhotoAnswerSize(t *testing.T) {
	c := testContext()
	c.PhotoIDs = []string{"photo"}
	s := save("s").Payload.(SaveDishes)
	s.Dishes = nil
	old, compact := []Operation{}, []Operation{}
	for i, name := range []string{"Roast chicken, edible meat and skin", "Roasted lemon, edible pulp", "Roasting oil"} {
		f := testFood(name)
		f.Levers = &LegacyLevers{PsylliumG: ptr(0), BetaGlucanG: ptr(0), NutsG: ptr(0), PulsesG: ptr(0), PlantProteinG: ptr(0)}
		f.PortionBasis, f.Assumption = "photo_estimate", "portion_estimate"
		s.Dishes = append(s.Dishes, Dish{Name: name, Kind: f.Kind, Unit: Unit{Label: "piece", Plural: "pieces", G: f.PortionG}, PerUnit: f.Nutrients.DishValues(), Levers: f.Levers})
		a := Add{When: When{Date: c.Today}, Item: f, Dish: &DishRef{SaveOpID: "s", DishIndex: i, UnitCount: 1}, Duplicate: DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}
		id := []string{"chicken", "lemon", "oil"}[i]
		old = append(old, op(id, AddKind, a))
		a.Template = &DishItem{SugarG: f.SugarG, Custom: f.Custom}
		compact = append(compact, op(id, AddKind, a))
	}
	old = append([]Operation{op("s", SaveDishesKind, s)}, old...)
	compact = append([]Operation{op("s", SaveDishesKind, s)}, compact...)
	a, b := mustJSON(t, testAnswer(old...)), mustJSON(t, testAnswer(compact...))
	t.Logf("three-dish answer: old=%d bytes compact=%d bytes (%.1f%%)", len(a), len(b), 100*float64(len(b))/float64(len(a)))
	if len(b)*100 > len(a)*60 {
		t.Fatalf("compact answer exceeds 60%%")
	}
	if _, err := Decode(b, Minimum, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCompactDishGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Context, *Add)
	}{
		{"missing binding", func(c *Context, a *Add) { a.Dish = nil }},
		{"forward reference", func(c *Context, a *Add) { a.Dish.SaveOpID = "later" }},
		{"bad index", func(c *Context, a *Add) { a.Dish.DishIndex = 2 }},
		{"zero count", func(c *Context, a *Add) { a.Dish.UnitCount = 0 }},
		{"negative count", func(c *Context, a *Add) { a.Dish.UnitCount = -1 }},
		{"overflow", func(c *Context, a *Add) { a.Dish.UnitCount = 100 }},
		{"scale exceeded", func(c *Context, a *Add) {
			a.Template.Details = &DishItemDetails{PortionBasis: "scale", ScaleG: ptr(10), FoodClass: "other", Assumption: "edible_part"}
		}},
		{"unknown custom", func(c *Context, a *Add) { a.Template.Custom["x_bad"] = ptr(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			a := Add{When: When{Date: c.Today}, Dish: &DishRef{SaveOpID: "s", UnitCount: 1}, Template: &DishItem{Custom: map[string]*float64{}}, Duplicate: DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}
			tc.edit(&c, &a)
			wantInvalid(t, c, "", save("s"), op("a", AddKind, a))
		})
	}
}

func TestPhotoTextAdditionGuards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named bool
		save  bool
		valid bool
	}{
		{"caption salt", true, false, true}, {"unnamed salt", false, false, false}, {"caption with spread", true, true, true}, {"covered by template", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			c.PhotoLog = true
			if tc.named {
				c.TextFoods = []string{"salt"}
			}
			ops := []Operation{}
			if tc.save {
				spread := save("s")
				if tc.name == "covered by template" {
					payload := spread.Payload.(SaveDishes)
					payload.Dishes[0].Name = "salt"
					spread.Payload = payload
				}
				ops = append(ops, spread)
			}
			ops = append(ops, add("a", "salt"))
			_, issues := Validate(testAnswer(ops...), c)
			if (len(issues) == 0) != tc.valid {
				t.Fatal(issues)
			}
		})
	}
}

// Keep malformed compact item fields subject to strict decoding.
func TestCompactDishStrictShape(t *testing.T) {
	a := add("a", "beans").Payload.(Add)
	a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
	a.Template = &DishItem{Custom: map[string]*float64{}}
	raw := mustJSON(t, testAnswer(save("s"), op("a", AddKind, a)))
	for _, key := range []string{"kcal", "item", "kind", "portion_g"} {
		t.Run(key, func(t *testing.T) {
			var wire map[string]any
			_ = json.Unmarshal(raw, &wire)
			item := wire["operations"].([]any)[1].(map[string]any)["payload"].(map[string]any)["item"].(map[string]any)
			item[key] = 1
			b, _ := json.Marshal(wire)
			if _, err := Decode(b, Minimum, nil); err == nil {
				t.Fatal("accepted repeated field")
			}
		})
	}
}
