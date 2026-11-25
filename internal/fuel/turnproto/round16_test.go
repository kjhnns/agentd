package turnproto

import "testing"

func TestRound16StoredRounding(t *testing.T) {
	for _, tc := range []struct{ input, scale, want float64 }{{3.3, 1.5, 5}, {4.1, 1.5, 6.2}, {1.7, 1.5, 2.6}, {-3.3, 1.5, -5}, {.1, .5, .1}, {33.3, 1.5, 50}} {
		f := testFood("Food")
		f.FatG = tc.input
		if got := scaleFood(f, tc.scale).FatG; got != tc.want {
			t.Fatalf("%g * %g = %g, want %g", tc.input, tc.scale, got, tc.want)
		}
	}
}

func TestRound16RevisionRepresentation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*Food, *Food)
		valid bool
	}{
		{"known nutrients", func(*Food, *Food) {}, true},
		{"unknown fiber becomes known", func(b, a *Food) { b.FiberG = nil }, false},
		{"known fiber becomes unknown", func(b, a *Food) { a.FiberG = nil }, true},
		{"unknown volume becomes known", func(b, a *Food) { b.VolumeML = nil; a.VolumeML = ptr(100) }, false},
		{"unknown caffeine becomes known", func(b, a *Food) { b.CaffeineMG = nil; a.CaffeineMG = ptr(10) }, false},
		{"unknown alcohol becomes known", func(b, a *Food) { b.AlcoholG = nil; a.AlcoholG = ptr(10) }, false},
		{"erase weight base", func(b, a *Food) { a.PortionG = nil }, false},
		{"erase lever base", func(b, a *Food) { b.Levers = &LegacyLevers{NutsG: ptr(3)}; a.Levers = nil }, false},
		{"erase brew method", func(b, a *Food) { v := "filtered"; b.Levers = &LegacyLevers{BrewMethod: &v}; a.Levers = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, a := testFood("Food"), testFood("Food")
			tc.edit(&b, &a)
			if err := revisionRepresentable(b, a); (err == nil) != tc.valid {
				t.Fatal(err)
			}
		})
	}
}

func TestRound16RevisionKeepsUnrequestedLevers(t *testing.T) {
	for _, amount := range []float64{0, 5} {
		c := testContext()
		it := c.Items["i1"]
		it.Food.Levers = &LegacyLevers{NutsG: ptr(amount)}
		it.Base = it.Food
		c.Items["i1"] = it
		p := fix("f", "revised", 0).Payload.(Fix)
		f := it.Food
		f.Levers = nil
		p.Change = Change{Form: "revised", Revised: &f}
		r := mustSimulate(t, mustValidate(t, c, op("f", FixKind, p)))
		if got := r.Items["i1"].Food.Levers; got == nil || got.NutsG == nil || *got.NutsG != amount {
			t.Fatal(got)
		}
	}
}
