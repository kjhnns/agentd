package turnproto

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestDishToleranceBeforeRounding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		amount float64
		ok     bool
	}{{"exact", 100, true}, {"boundary", 101, true}, {"just outside rounds inside", 101.01, false}, {"under boundary", 99, true}, {"just under rounds inside", 98.99, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			a := add("a", "beans").Payload.(Add)
			a.Item.PortionG = ptr(tc.amount)
			a.Dish = &DishRef{SaveOpID: "s", UnitCount: 1}
			ops := []Operation{save("s"), op("a", AddKind, a)}
			if tc.ok {
				n := mustValidate(t, c, ops...)
				mustSimulate(t, n)
			} else {
				wantInvalid(t, c, "dish", ops...)
			}
		})
	}
}
func TestExplicitNewScaleReading(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorized bool
		reading    float64
		ok         bool
	}{{"model span insufficient", false, 120, false}, {"checked new measurement", true, 120, true}, {"different measurement", true, 121, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			it := c.Items["i1"]
			it.Food.ScaleG = ptr(80)
			c.Items["i1"] = it
			c.Message = "new measurement 120 g"
			f := fix("f", "share", 1).Payload.(Fix)
			food := testFood("rice")
			food.ScaleG = ptr(120)
			f.Change = Change{Form: "revised", Revised: &food}
			f.Evidence = Evidence{Basis: "user_description", UserSpan: sp(c.Message), PhotoIDs: []string{}}
			if tc.authorized {
				c.NewMeasurements = map[string]float64{"i1": tc.reading}
			}
			if tc.ok {
				mustValidate(t, c, op("f", FixKind, f))
			} else {
				wantInvalid(t, c, "scale", op("f", FixKind, f))
			}
		})
	}
}
func TestRetainedPlanMetadata(t *testing.T) {
	for _, describe := range []string{"", "retained meaning"} {
		c := testContext()
		c.Metrics["x_old"] = Metric{Unit: "g", Describe: describe}
		it := c.Items["i1"]
		it.Food.Custom = map[string]*float64{"x_old": ptr(10)}
		c.Plans["p1"] = FrozenPlan{Version: "v1", Purpose: "meal", Selected: true, Items: []Item{it}}
		if describe == "" {
			wantInvalid(t, c, "integrity", relog("r", "plan", "p1", 1))
		} else {
			mustValidate(t, c, relog("r", "plan", "p1", 1))
		}
	}
}
func TestAliasAndZeroNormalized(t *testing.T) {
	c := testContext()
	it := c.Items["i1"]
	it.Food.Kcal = 50
	c.Items["alias"] = it
	wantInvalid(t, c, "alias", remove("r"))
	for _, n := range []*Normalized{nil, {}} {
		if _, e := Simulate(n); len(e) == 0 {
			t.Fatal("unvalidated list accepted")
		}
		if _, e := DecodeReply(json.RawMessage(`{"parts":[],"widgets":[]}`), n, ReplyContext{}); len(e) == 0 {
			t.Fatal("unvalidated reply accepted")
		}
	}
}
func TestCodeOwnedReplyPurposesAndAliases(t *testing.T) {
	for _, purpose := range []string{"scope", "identity", "no_food"} {
		n := mustValidate(t, testContext(), ask("q", purpose))
		r, e := DecodeReply(replyRaw(t, textPart("note", "missing_source")), n, ReplyContext{UnavailableSource: true})
		if len(r.Parts) != 0 || len(e) != 1 {
			t.Fatal("model wording on code-owned purpose")
		}
	}
	c := testContext()
	c.Items["alias"] = c.Items["i1"]
	n := mustValidate(t, c, ask("q", "answer"))
	part := textPart("advice", "compare", ClaimRef{Kind: "item", Key: "i1", Field: "name"}, ClaimRef{Kind: "item", Key: "alias", Field: "name"})
	r, e := DecodeReply(replyRaw(t, part), n, ReplyContext{RecommendationRequested: true})
	if len(r.Parts) != 0 || len(e) != 1 {
		t.Fatal("aliases made a false comparison")
	}
}
func TestProposalRawSizeAndNumericThresholds(t *testing.T) {
	a := testAnswer(proposal(t, proposalDocument()))
	raw := mustJSON(t, a)
	raw = bytes.Replace(raw, []byte(`"document":{`), []byte(`"document":{`+strings.Repeat(" ", 64*1024)), 1)
	if _, e := Decode(raw, Full, nil); e == nil {
		t.Fatal("oversized original document accepted")
	}
	c := testContext()
	c.Profile = Full
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		ok   bool
	}{
		{"nil energy mode", func(d map[string]any) { d["energy"] = map[string]any{"mode": nil, "baseline_kcal": 2000, "basis": nil} }, false},
		{"numeric-equivalent thresholds", func(d map[string]any) {
			a := goalTarget("kcal", "abs", 2000)
			a["when"] = map[string]any{"workout_minutes_min": json.Number("45")}
			b := goalTarget("kcal", "abs", 2200)
			b["when"] = map[string]any{"workout_minutes_min": json.Number("45e0")}
			d["targets"] = []any{a, b}
		}, false},
		{"decimal future birth", func(d map[string]any) {
			d["profile"] = map[string]any{"sex": nil, "birth_year": json.Number("2027.0"), "height_cm": nil, "weight_kg": nil, "reference_weight_kg": nil}
		}, false},
		{"local zone", func(d map[string]any) { d["tz"] = "Local" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) { d := proposalDocument(); tc.edit(d); wantInvalid(t, c, "", proposal(t, d)) })
	}
}

func TestMoveClockAndLargeDishCount(t *testing.T) {
	for _, clock := range []*string{nil, sp("18:30")} {
		c := testContext()
		it := c.Items["i1"]
		it.When.Time = sp("12:45")
		c.Items["i1"] = it
		m := move("m").Payload.(Move)
		m.When.Time = clock
		r := mustSimulate(t, mustValidate(t, c, op("m", MoveKind, m)))
		want := "12:45"
		if clock != nil {
			want = *clock
		}
		if *r.Items["i1"].When.Time != want {
			t.Fatal("move lost clock")
		}
	}
	c := testContext()
	c.PhotoIDs = []string{"photo"}
	s := save("s").Payload.(SaveDishes)
	s.Dishes[0].Unit.G = ptr(.1)
	s.Dishes[0].PerUnit = DishNutrients{}
	a := add("a", "beans").Payload.(Add)
	a.Item.Nutrients = Nutrients{}
	a.Item.PortionG = ptr(1000)
	a.Dish = &DishRef{SaveOpID: "s", UnitCount: 10000}
	r := mustSimulate(t, mustValidate(t, c, op("s", SaveDishesKind, s), op("a", AddKind, a)))
	if r.NewItems[0].Item.Dish.Count != 10000 {
		t.Fatal("unbounded positive count was truncated")
	}
}

func TestLaterSingleAnswerAndPhotoRelog(t *testing.T) {
	c := testContext()
	c.Mode = "later"
	c.PhotoIDs = []string{"photo"}
	wantInvalid(t, c, "mode", save("s"), ask("q", "answer"), ask("q2", "answer"))
	c.Mode = "auto"
	c.PhotoLog = true
	wantInvalid(t, c, "photo", relog("r", "item", "i1", 1))
	mustValidate(t, c, save("s"), relog("r", "item", "i1", 1))
}
func TestComparisonMayRepeatFoodAtDifferentPortions(t *testing.T) {
	c := testContext()
	p := plan("p").Payload.(Plan)
	p.Purpose = "comparison"
	p.Items = append(p.Items, scaleFood(p.Items[0], .5))
	r := mustSimulate(t, mustValidate(t, c, op("p", PlanKind, p)))
	if r.Plans["p"].Items[0].Food.Kcal != 200 || r.Plans["p"].Items[1].Food.Kcal != 100 || r.Plans["p"].Totals.Values["protein_g"] != 15 {
		t.Fatal("comparison portions changed")
	}
	p.Purpose = "meal"
	wantInvalid(t, c, "duplicate_name", op("p", PlanKind, p))
}

func TestResultTimeDoesNotAliasNormalized(t *testing.T) {
	c := testContext()
	p := add("a", "beans").Payload.(Add)
	p.When.Time = sp("12:00")
	n := mustValidate(t, c, op("a", AddKind, p))
	r := mustSimulate(t, n)
	*r.NewItems[0].Item.When.Time = "23:59"
	again := mustSimulate(t, n)
	if *again.NewItems[0].Item.When.Time != "12:00" {
		t.Fatal("result time aliases normalized data")
	}
}
func TestJSONSchemaIntegerSpellings(t *testing.T) {
	for _, number := range []string{"0", "0.0", "0e0"} {
		raw := mustJSON(t, testAnswer(save("s")))
		raw = bytes.Replace(raw, []byte(`"photo_index":0`), []byte(`"photo_index":`+number), 1)
		if _, err := Decode(raw, Minimum, nil); err != nil {
			t.Fatal(err)
		}
	}
	p := plan("p").Payload.(Plan)
	p.Purpose = "comparison"
	p.Items = append(p.Items, testFood("second"))
	p.Items[1].Assumption = "portion_estimate"
	n := mustValidate(t, testContext(), op("p", PlanKind, p))
	for _, number := range []string{"1", "1.0", "1e0"} {
		raw := json.RawMessage(`{"parts":[{"kind":"assumption","template":"food_assumption","text":null,"refs":[{"kind":"plan","key":"p","item_index":` + number + `,"metric":null,"field":"assumption"}]}],"widgets":[]}`)
		reply, errs := DecodeReply(raw, n, ReplyContext{})
		if len(errs) != 0 || len(reply.Parts) != 1 {
			t.Fatalf("%s: %v", number, errs)
		}
		part := reply.Parts[0].(TextPart)
		if *part.Refs[0].ItemIndex != 1 {
			t.Fatal("numeric spelling changed selected item")
		}
	}
}

func TestZeroVolumeAndSchemaIsolation(t *testing.T) {
	c := testContext()
	it := c.Items["i1"]
	it.Base.VolumeML = ptr(0)
	it.Food.VolumeML = ptr(0)
	c.Items["i1"] = it
	r := mustSimulate(t, mustValidate(t, c, fix("f", "share", .5)))
	if r.Items["i1"].Food.VolumeML == nil || *r.Items["i1"].Food.VolumeML != 0 {
		t.Fatal("known zero volume changed")
	}
	a, _ := Schema(Minimum, nil)
	defs := a["$defs"].(fields)
	widgets := defs["reply"].(fields)["properties"].(fields)["widgets"].(fields)["items"].(fields)["enum"].([]string)
	widgets[0] = "corrupted"
	b, _ := Schema(Minimum, nil)
	if bytes.Contains(mustJSON(t, b), []byte("corrupted")) {
		t.Fatal("schema mutation changed future schemas")
	}
}
