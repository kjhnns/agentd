package turnproto

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func providerFixture(t *testing.T, answer Answer) []byte {
	t.Helper()
	var compact fields
	if err := json.Unmarshal(mustJSON(t, answer), &compact); err != nil {
		t.Fatal(err)
	}
	delete(compact, "schema")
	compact["reply"] = nil
	for _, raw := range compact["operations"].([]any) {
		op := raw.(fields)
		payload := op["payload"].(fields)
		switch op["kind"] {
		case "save_dishes":
			delete(payload, "title")
		case "plan":
			delete(payload, "label")
		}
	}
	return mustJSON(t, compact)
}

func TestProviderSchemaAndExpansion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		operation Operation
	}{
		{"add", add("a", "beans")}, {"save", save("s")}, {"plan", plan("p")},
		{"fix", fix("f", "share", .5)}, {"relog", relog("r", "item", "i1", .5)}, {"ask", ask("a", "answer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := testAnswer(tc.operation)
			raw := providerFixture(t, old)
			schema, err := ProviderSchema(Minimum, nil)
			if err != nil {
				t.Fatal(err)
			}
			v, err := parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := check(v, schema, schema["$defs"].(fields), "$"); err != nil {
				t.Fatal(err)
			}
			got, err := DecodeProvider(raw, Minimum, nil)
			if err != nil {
				t.Fatal(err)
			}
			if p, ok := old.Operations[0].Payload.(Plan); ok {
				p.Label = "Meal"
				old.Operations[0].Payload = p
			}
			if p, ok := old.Operations[0].Payload.(SaveDishes); ok {
				p.Title = "Meal"
				old.Operations[0].Payload = p
			}
			if !reflect.DeepEqual(got, old) {
				t.Fatalf("expansion\ngot %+v\nwant %+v", got, old)
			}
			if _, err := DecodeProvider(mustJSON(t, old), Minimum, nil); err != nil {
				t.Fatal("old wire", err)
			}
		})
	}
}

func TestProviderSchemaSize(t *testing.T) {
	for _, ids := range [][]string{nil, {"x_nuts_g"}} {
		old, err := Schema(Minimum, ids)
		if err != nil {
			t.Fatal(err)
		}
		compact, err := ProviderSchema(Minimum, ids)
		if err != nil {
			t.Fatal(err)
		}
		before, after := mustJSON(t, old), mustJSON(t, compact)
		if len(after) >= len(before) {
			t.Fatal("schema did not shrink")
		}
		again, _ := ProviderSchema(Minimum, ids)
		if !bytes.Equal(after, mustJSON(t, again)) {
			t.Fatal("unstable schema")
		}
		t.Logf("metrics %v: schema %d -> %d bytes", ids, len(before), len(after))
	}
	c := testContext()
	a := Add{When: When{Date: c.Today}, Dish: &DishRef{SaveOpID: "s", UnitCount: 1}, Template: &DishItem{SugarG: ptr(2), Custom: map[string]*float64{}}, Duplicate: DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}}
	answer := testAnswer(save("s"), op("a", AddKind, a))
	before, after := mustJSON(t, answer), providerFixture(t, answer)
	if len(after) >= len(before) {
		t.Fatal("answer did not shrink")
	}
	t.Logf("one-dish photo answer %d -> %d bytes", len(before), len(after))
}

func TestProviderStrictFaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(fields)
	}{
		{"missing safety", func(m fields) { delete(m, "clinical_topic") }},
		{"unknown", func(m fields) { m["total"] = 100 }},
		{"missing context", func(m fields) { delete(m, "context_id") }},
		{"missing operation", func(m fields) { delete(m, "operations") }},
		{"missing nutrients", func(m fields) {
			delete(m["operations"].([]any)[0].(fields)["payload"].(fields)["item"].(fields), "kcal")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m fields
			if err := json.Unmarshal(providerFixture(t, testAnswer(add("a", "beans"))), &m); err != nil {
				t.Fatal(err)
			}
			tc.edit(m)
			if _, err := DecodeProvider(mustJSON(t, m), Minimum, nil); err == nil {
				t.Fatal("accepted invalid answer")
			}
		})
	}
}
