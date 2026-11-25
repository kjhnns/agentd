package turnproto

import (
	"encoding/json"
	"testing"
)

func sp(v string) *string { return &v }
func ip(v int) *int       { return &v }
func testFood(name string) Food {
	return Food{Item: name, Kind: "food", PortionG: ptr(100), PortionBasis: "stated", FoodClass: "other", Nutrients: Nutrients{Kcal: 200, ProteinG: 10, CarbsG: 30, FatG: 4, SatFatG: 1, FiberG: ptr(5), NetCarbsG: ptr(25), SugarG: ptr(2)}, Custom: map[string]*float64{}, Assumption: "none"}
}
func testContext() Context {
	f := testFood("rice")
	it := Item{ID: "i1", Version: "v1", When: When{Date: "2026-11-25"}, Base: clone(f), Food: scaleFood(f, 1.5), Share: 1.5, FuelOwned: true, PhotoIDs: []string{"old_photo"}}
	return Context{Message: "request", ID: "ctx", Profile: Minimum, Mode: "auto", Today: "2026-11-25", GoalsRevision: "g1", Items: map[string]Item{"i1": it}, Dates: map[string]DateContext{"2026-11-25": {TargetsAvailable: true}, "2026-11-24": {TargetsAvailable: true}, "2026-11-26": {TargetsAvailable: true, Projected: true}}, Metrics: map[string]Metric{}, Recent: map[string]Source{}, Plans: map[string]FrozenPlan{}, Staples: map[string]Staple{}, TimeZones: map[string]bool{"Europe/Zurich": true}}
}
func testAnswer(ops ...Operation) Answer {
	return Answer{Schema: AnswerSchema, ContextID: "ctx", Operations: ops, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
}
func op(id string, k Kind, p any) Operation { return Operation{OpID: id, Kind: k, Payload: p} }
func add(id, name string) Operation {
	return op(id, AddKind, Add{When: When{Date: "2026-11-25"}, Item: testFood(name), Duplicate: DuplicateEvidence{}})
}
func fix(id, form string, value float64) Operation {
	return op(id, FixKind, Fix{Target: ItemRef{ItemID: "i1", Version: "v1"}, Change: Change{Form: form, Value: ptr(value)}, Evidence: Evidence{Basis: "stored_amount", PhotoIDs: []string{}}})
}
func move(id string) Operation {
	return op(id, MoveKind, Move{Targets: []ItemRef{{ItemID: "i1", Version: "v1"}}, When: When{Date: "2026-11-24"}})
}
func remove(id string) Operation {
	return op(id, RemoveKind, Remove{Target: ItemRef{ItemID: "i1", Version: "v1"}})
}
func ask(id, purpose string) Operation {
	return op(id, AskKind, Ask{Purpose: purpose, Choices: []Choice{}, Missing: []string{}})
}
func plan(id string) Operation {
	return op(id, PlanKind, Plan{Label: "Dinner", Date: "2026-11-25", Purpose: "meal", Items: []Food{testFood("beans")}})
}
func save(id string) Operation {
	return op(id, SaveDishesKind, SaveDishes{Title: "Lunch", PhotoIndexes: []int{0}, Dishes: []Dish{{Name: "beans", Kind: "food", Unit: Unit{Label: "spoon", Plural: "spoons", G: ptr(100)}, PerUnit: testFood("beans").Nutrients.DishValues()}}})
}
func relog(id, kind, key string, scale float64) Operation {
	return op(id, RelogKind, Relog{Source: RelogSource{Kind: kind, Key: key, Version: "v1"}, Scale: scale, When: When{Date: "2026-11-25"}, Duplicate: DuplicateEvidence{}})
}
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func mustValidate(t *testing.T, c Context, ops ...Operation) *Normalized {
	t.Helper()
	n, errs := Validate(testAnswer(ops...), c)
	if len(errs) > 0 {
		t.Fatalf("Validate: %v", errs)
	}
	return n
}
func mustSimulate(t *testing.T, n *Normalized) Result {
	t.Helper()
	r, errs := Simulate(n)
	if len(errs) > 0 {
		t.Fatalf("Simulate: %v", errs)
	}
	return r
}
func wantInvalid(t *testing.T, c Context, code string, ops ...Operation) {
	t.Helper()
	n, errs := Validate(testAnswer(ops...), c)
	if n != nil || len(errs) == 0 {
		t.Fatalf("want no partial list and an error; got %v %v", n, errs)
	}
	if code != "" && errs[0].Code != code {
		t.Fatalf("want %q, got %v", code, errs)
	}
}
