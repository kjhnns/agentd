package turnproto

import (
	"encoding/json"
	"testing"
)

func proposalDocument() map[string]any {
	return map[string]any{"schema": "fuel.goals/1", "updated": nil, "tz": nil, "eating_window": nil, "profile": nil, "energy": nil, "metrics": nil, "targets": nil, "notes": nil}
}
func proposal(t *testing.T, doc map[string]any) Operation {
	return op("g", ProposeGoalsKind, ProposeGoals{BaseRevision: "g1", Document: mustJSON(t, doc)})
}
func goalTarget(metric, form string, v float64) map[string]any {
	value := map[string]any{"abs": nil, "per_kg": nil, "energy_frac": nil, "per_1000kcal": nil, "of_energy": nil}
	value[form] = v
	return map[string]any{"metric": metric, "kind": "floor", "value": value, "tolerance": nil, "period": nil, "when": nil}
}
func TestProposalProfilesAndNormalization(t *testing.T) {
	for _, p := range []Profile{Minimum, Full} {
		t.Run(string(p), func(t *testing.T) {
			c := testContext()
			c.Profile = p
			o := proposal(t, proposalDocument())
			if p == Minimum {
				wantInvalid(t, c, "union", o)
				return
			}
			n := mustValidate(t, c, o)
			r := mustSimulate(t, n)
			if string(r.Proposals["g"].Document) != `{"schema":"fuel.goals/1"}` {
				t.Fatalf("wrong normalized C2 doc: %s", r.Proposals["g"].Document)
			}
			part := textPart("note", "goal_proposal", ClaimRef{Kind: "proposal", Key: "g", Field: "name"})
			reply, errs := DecodeReply(replyRaw(t, part), n, ReplyContext{})
			if len(reply.Parts) != 1 || len(errs) != 0 {
				t.Fatal(errs)
			}
		})
	}
	c := testContext()
	c.Profile = Full
	o := proposal(t, proposalDocument())
	p := o.Payload.(ProposeGoals)
	p.BaseRevision = "old"
	wantInvalid(t, c, "stale", op("g", ProposeGoalsKind, p))
}
func TestProposalC2Validation(t *testing.T) {
	cases := []struct {
		name string
		edit func(map[string]any, *Context)
		ok   bool
	}{
		{"UTC", func(d map[string]any, c *Context) { d["tz"] = "UTC" }, true},
		{"validated IANA zone", func(d map[string]any, c *Context) { d["tz"] = "Europe/Zurich" }, true},
		{"unvalidated zone", func(d map[string]any, c *Context) { d["tz"] = "invalid" }, false},
		{"window", func(d map[string]any, c *Context) {
			d["eating_window"] = map[string]any{"start": "07:00", "end": "20:00"}
		}, true},
		{"reverse window", func(d map[string]any, c *Context) {
			d["eating_window"] = map[string]any{"start": "20:00", "end": "07:00"}
		}, false},
		{"bad time", func(d map[string]any, c *Context) {
			d["eating_window"] = map[string]any{"start": "24:00", "end": "07:00"}
		}, false},
		{"future birth", func(d map[string]any, c *Context) {
			d["profile"] = map[string]any{"sex": nil, "birth_year": 2027, "height_cm": nil, "weight_kg": nil, "reference_weight_kg": nil}
		}, false},
		{"bad weight", func(d map[string]any, c *Context) {
			d["profile"] = map[string]any{"sex": nil, "birth_year": nil, "height_cm": nil, "weight_kg": 29, "reference_weight_kg": nil}
		}, false},
		{"energy", func(d map[string]any, c *Context) {
			d["energy"] = map[string]any{"mode": "fixed", "baseline_kcal": 2000, "basis": ""}
		}, true},
		{"energy bounds", func(d map[string]any, c *Context) {
			d["energy"] = map[string]any{"mode": "fixed", "baseline_kcal": 7000, "basis": nil}
		}, false},
		{"required baseline", func(d map[string]any, c *Context) {
			d["energy"] = map[string]any{"mode": "fixed", "baseline_kcal": nil, "basis": nil}
		}, false},
		{"unknown key", func(d map[string]any, c *Context) { d["extra"] = 1 }, false},
		{"unknown metric", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("unknown", "abs", 1)} }, false},
		{"multiple forms", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 100)
			t["value"].(map[string]any)["per_kg"] = 2
			d["targets"] = []any{t}
		}, false},
		{"empty value", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 100)
			t["value"].(map[string]any)["abs"] = nil
			d["targets"] = []any{t}
		}, false},
		{"wrong energy metric", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("water_ml", "energy_frac", .2)} }, false},
		{"wrong of energy metric", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("protein_g", "of_energy", 1)} }, false},
		{"valid energy fraction", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("protein_g", "energy_frac", .2)} }, true},
		{"valid energy", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("kcal", "of_energy", 1)} }, true},
		{"bad energy fraction", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("protein_g", "energy_frac", 1.1)} }, false},
		{"bad per kg", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("protein_g", "per_kg", 11)} }, false},
		{"bad per kcal", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("fiber_g", "per_1000kcal", 201)} }, false},
		{"negative absolute", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("kcal", "abs", -1)} }, false},
		{"absolute kcal limit", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("kcal", "abs", 8001)} }, false},
		{"absolute gram limit", func(d map[string]any, c *Context) { d["targets"] = []any{goalTarget("protein_g", "abs", 1001)} }, false},
		{"week multiplier", func(d map[string]any, c *Context) {
			t := goalTarget("protein_g", "abs", 7000)
			t["period"] = "week"
			d["targets"] = []any{t}
		}, true},
		{"week overflow", func(d map[string]any, c *Context) {
			t := goalTarget("protein_g", "abs", 7001)
			t["period"] = "week"
			d["targets"] = []any{t}
		}, false},
		{"tolerance with floor", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 2000)
			t["tolerance"] = .1
			d["targets"] = []any{t}
		}, false},
		{"range tolerance", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 2000)
			t["kind"] = "range"
			t["tolerance"] = .1
			d["targets"] = []any{t}
		}, true},
		{"conditional week", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 2000)
			t["period"] = "week"
			t["when"] = map[string]any{"workout_minutes_min": 45}
			d["targets"] = []any{t}
		}, false},
		{"conditional daily", func(d map[string]any, c *Context) {
			t := goalTarget("kcal", "abs", 2000)
			t["when"] = map[string]any{"workout_minutes_min": 45}
			d["targets"] = []any{t}
		}, true},
		{"duplicate target", func(d map[string]any, c *Context) {
			d["targets"] = []any{goalTarget("kcal", "abs", 2000), goalTarget("kcal", "abs", 2200)}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Profile = Full
			d := proposalDocument()
			tc.edit(d, &c)
			o := proposal(t, d)
			if tc.ok {
				mustValidate(t, c, o)
			} else {
				wantInvalid(t, c, "", o)
			}
		})
	}
}
func TestProposalMetricIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, unit, describe string
		ok                   bool
	}{{"retained", "g", "nuts", true}, {"new unit", "mg", "nuts", false}, {"new meaning", "g", "peanuts", false}, {"missing metadata", "g", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.Profile = Full
			c.Metrics["x_nuts"] = Metric{Unit: "g", Describe: tc.describe}
			d := proposalDocument()
			d["metrics"] = []any{map[string]any{"id": "x_nuts", "label": "New label", "unit": tc.unit, "describe": "nuts"}}
			o := proposal(t, d)
			if tc.ok {
				mustValidate(t, c, o)
			} else {
				wantInvalid(t, c, "", o)
			}
		})
	}
}
func TestGoalsSparseKeepsKnownZeros(t *testing.T) {
	raw := json.RawMessage(`{"schema":"fuel.goals/1","targets":[{"metric":"alcohol_g","kind":"cap","value":{"abs":0,"per_kg":null},"when":null}]}`)
	got := string(sparseGoals(raw))
	if got != `{"schema":"fuel.goals/1","targets":[{"kind":"cap","metric":"alcohol_g","value":{"abs":0}}]}` {
		t.Fatal(got)
	}
}
