package turnproto

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const compactTextGolden = `{"context_id":"cx_0123456789abcdef0123","clinical_topic":false,"operations":[{"op_id":"a","kind":"add","payload":{"when":null,"duplicate":null,"foods":[{"item":"Rice","kind":null,"portion_g":150,"volume_ml":null,"nutrients":[195,4,43,1,0.2,42,1,0,0,0],"custom":null,"details":null,"l":[0,0,0,0,4,null]}]}}],"reply":null}`
const compactPhotoGolden = `{"context_id":"cx_0123456789abcdef0123","clinical_topic":false,"operations":[{"op_id":"a","kind":"add","payload":{"when":null,"duplicate":null,"foods":[{"item":"Rice","kind":null,"portion_g":150,"volume_ml":null,"nutrients":[195,4,43,1,0.2,42,1,0,0,0],"custom":null,"details":null,"l":[0,0,0,0,4,null]},{"item":"Chicken","kind":null,"portion_g":120,"volume_ml":null,"nutrients":[198,37,0,4.3,1.2,0,0,0,0,0],"custom":null,"details":null,"l":0},{"item":"Broccoli","kind":null,"portion_g":100,"volume_ml":null,"nutrients":[35,2.4,7,0.4,0.1,3.7,3.3,1.4,0,0],"custom":null,"details":null,"l":[0,0,0,0,2.4,null]},{"item":"Olive oil","kind":null,"portion_g":10,"volume_ml":null,"nutrients":[90,0,0,10,1.4,0,0,0,0,0],"custom":null,"details":null,"l":0}]}}],"reply":null}`
const compactFixGolden = `{"context_id":"cx_0123456789abcdef0123","clinical_topic":false,"operations":[{"op_id":"f","kind":"fix","payload":{"target":{"item_id":"it_0123456789abcdef0123","version":"v0123456789abcdef","disambiguator":null},"change":{"form":"share","value":1.5,"revised":null},"evidence":null}}],"reply":null}`

func TestCompact3GoldenSizes(t *testing.T) {
	for _, tc := range []struct {
		name, raw  string
		max, foods int
	}{{"text", compactTextGolden, 328, 1}, {"photo", compactPhotoGolden, 776, 4}, {"fix", compactFixGolden, 300, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]int{"text": 299, "photo": 706, "fix": len(compactFixGolden)}[tc.name]
			t.Logf("before=%d after=%d bytes", before, len(tc.raw))
			if len(tc.raw)*10 > before*11 {
				t.Fatal("growth exceeds ten percent")
			}
			if len(tc.raw) > tc.max {
				t.Fatalf("%d bytes exceeds %d", len(tc.raw), tc.max)
			}
			a, err := DecodeProviderAt([]byte(tc.raw), Minimum, nil, When{Date: "2026-11-25"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.foods > 0 && len(a.Operations) != tc.foods {
				t.Fatal("wrong expansion")
			}
			c := testContext()
			c.ID = a.ContextID
			if tc.name == "photo" {
				c.PhotoLog = true
				c.PhotoIDs = []string{"photo"}
			}
			if tc.foods > 0 {
				n, issues := Validate(a, c)
				if len(issues) > 0 {
					t.Fatal(issues)
				}
				r, issues := Simulate(n)
				if len(issues) > 0 || len(r.NewItems) != tc.foods {
					t.Fatalf("%+v %+v", r, issues)
				}
			}
			old := a
			if tc.name == "photo" {
				dishes := []Dish{}
				adds := []Operation{}
				for i, op := range a.Operations {
					p := op.Payload.(Add)
					dishes = append(dishes, Dish{Name: p.Item.Item, Kind: p.Item.Kind, PhotoIndex: 0, Unit: Unit{Label: "serving", Plural: "servings", G: p.Item.PortionG}, PerUnit: p.Item.Nutrients.DishValues()})
					p.Dish = &DishRef{SaveOpID: "s", DishIndex: i, UnitCount: 1}
					p.Template = &DishItem{SugarG: p.Item.SugarG, Custom: p.Item.Custom}
					op.Payload = p
					adds = append(adds, op)
				}
				old.Operations = append([]Operation{{OpID: "s", Kind: SaveDishesKind, Payload: SaveDishes{Title: "Meal", PhotoIndexes: []int{0}, Dishes: dishes}}}, adds...)
			}
			t.Logf("%s compact/2=%d compact/3=%d full internal=%d bytes", tc.name, len(providerFixture(t, old)), len(tc.raw), len(mustJSON(t, a)))
		})
	}
	for _, ids := range [][]string{nil, {"x_nuts_g"}} {
		before, _ := providerV2Schema(Minimum, ids)
		after, _ := ProviderSchema(Minimum, ids)
		t.Logf("schema %v: compact/2=%d compact/3=%d bytes", ids, len(mustJSON(t, before)), len(mustJSON(t, after)))
	}
}

func TestCompact3Rules(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(fields)
		ok   bool
	}{
		{"defaults", func(f fields) { f["l"] = nil }, true},
		{"short nutrients", func(f fields) { f["nutrients"] = []any{1} }, false},
		{"long nutrients", func(f fields) { f["nutrients"] = append(f["nutrients"].([]any), nil) }, false},
		{"null required macro", func(f fields) { f["nutrients"].([]any)[0] = nil }, false},
		{"null optional macro", func(f fields) { f["nutrients"].([]any)[7] = nil }, true},
		{"unknown field", func(f fields) { f["unused"] = nil }, false},
		{"legacy levers", func(f fields) { f["levers"] = nil }, false},
		{"missing kind", func(f fields) { delete(f, "kind") }, false},
		{"details defaults", func(f fields) {
			f["details"] = fields{"portion_basis": nil, "food_class": nil, "scale_g": nil, "staple_key": nil, "assumption": nil}
		}, true},
		{"details override", func(f fields) {
			f["details"] = fields{"portion_basis": "scale", "food_class": "grain_starch", "scale_g": 150, "staple_key": nil, "assumption": "readable scale"}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m fields
			_ = json.Unmarshal([]byte(compactTextGolden), &m)
			f := m["operations"].([]any)[0].(fields)["payload"].(fields)["foods"].([]any)[0].(fields)
			tc.edit(f)
			a, err := DecodeProviderAt(mustJSON(t, m), Minimum, nil, When{Date: "2026-11-25"})
			if (err == nil) != tc.ok {
				t.Fatalf("%v", err)
			}
			if err == nil {
				p := a.Operations[0].Payload.(Add)
				if p.When.Date != "2026-11-25" || p.Item.Kind != "food" || p.Dish != nil {
					t.Fatal(p)
				}
				if tc.name == "defaults" && (p.Item.PortionBasis != "unspecified" || p.Item.FoodClass != "other" || p.Item.Levers != nil) {
					t.Fatal(p)
				}
			}
		})
	}
}

func TestCompact3GoalsMetrics(t *testing.T) {
	for _, ids := range [][]string{nil, {"x_nuts_g"}, {"x_nuts_g", "x_psyllium_g"}} {
		t.Run(strings.Join(ids, ","), func(t *testing.T) {
			s, _ := ProviderSchema(Minimum, ids)
			if strings.Contains(string(mustJSON(t, s)), `"levers"`) || strings.Contains(string(mustJSON(t, s)), `"brew_method"`) {
				t.Fatal("legacy fields leaked")
			}
			a, err := DecodeProviderAt([]byte(compactTextGolden), Minimum, ids, When{Date: "2026-11-25"})
			if err != nil {
				t.Fatal(err)
			}
			custom := a.Operations[0].Payload.(Add).Item.Custom
			if len(custom) != len(ids) {
				t.Fatal(custom)
			}
			for _, id := range ids {
				if v, ok := custom[id]; !ok || v != nil {
					t.Fatal(custom)
				}
			}
			again, _ := ProviderSchema(Minimum, ids)
			if !reflect.DeepEqual(s, again) {
				t.Fatal("unstable")
			}
		})
	}
}

func TestCompact3OtherOperations(t *testing.T) {
	for _, kind := range []string{"plan", "revised", "later", "move", "relog"} {
		t.Run(kind, func(t *testing.T) {
			var m fields
			_ = json.Unmarshal([]byte(compactTextGolden), &m)
			operation := m["operations"].([]any)[0].(fields)
			p := operation["payload"].(fields)
			food := p["foods"].([]any)[0]
			switch kind {
			case "plan":
				operation["kind"] = "plan"
				operation["payload"] = fields{"date": "2026-11-25", "purpose": "meal", "items": []any{food}}
			case "revised":
				operation["kind"] = "fix"
				operation["payload"] = fields{"target": fields{"item_id": "i1", "version": "v1", "disambiguator": nil}, "change": fields{"form": "revised", "value": nil, "revised": food}, "evidence": nil}
			case "later":
				operation["kind"] = "save_dishes"
				operation["payload"] = fields{"photo_indexes": []any{0}, "dishes": []any{fields{"name": "Rice", "kind": nil, "photo_index": 0, "x": nil, "y": nil, "unit": fields{"label": "spoon", "plural": "spoons", "g": 50, "ml": nil}, "per_unit": []any{65, 1.3, 14.3, .3, .1, 14, .3, nil, 0, 0}}}}
			case "move":
				operation["kind"] = "move"
				operation["payload"] = fields{"when": nil, "targets": []any{fields{"item_id": "i1", "version": "v1", "disambiguator": nil}}}
			case "relog":
				operation["kind"] = "relog"
				operation["payload"] = fields{"when": nil, "source": fields{"kind": "item", "key": "i1", "version": "v1"}, "scale": 1, "duplicate": fields{"question_id": nil}}
			}
			if _, err := DecodeProviderAt(mustJSON(t, m), Minimum, nil, When{Date: "2026-11-25"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompact3BatchIdentityAndLimits(t *testing.T) {
	for _, count := range []int{1, 4, 12, 13} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var m fields
			_ = json.Unmarshal([]byte(compactTextGolden), &m)
			operations := m["operations"].([]any)
			p := operations[0].(fields)["payload"].(fields)
			food := p["foods"].([]any)[0]
			foods := []any{}
			for i := 0; i < count; i++ {
				foods = append(foods, food)
			}
			p["foods"] = foods
			p["duplicate"] = fields{"question_id": "question"}
			m["operations"] = append(operations, fields{"op_id": "food_1", "kind": "ask", "payload": fields{"purpose": "answer", "choices": []any{}, "missing": []any{}}})
			a, err := DecodeProviderAt(mustJSON(t, m), Minimum, nil, When{Date: "2026-11-25"})
			if (err == nil) != (count <= 12) {
				t.Fatal(err)
			}
			if err != nil {
				return
			}
			seen := map[string]bool{}
			for _, op := range a.Operations {
				if seen[op.OpID] {
					t.Fatal("ID collision")
				}
				seen[op.OpID] = true
				if p, ok := op.Payload.(Add); ok {
					if p.Duplicate.QuestionID == nil || *p.Duplicate.QuestionID != "question" {
						t.Fatal("duplicate evidence lost")
					}
				}
			}
		})
	}
}
