package turnproto

import "testing"

func TestRound18TwinAttackTable(t *testing.T) {
	for _, tc := range []struct {
		name, message, kind, value, span string
		add                              bool
		valid                            bool
	}{
		{"amount empty", "Remove rice; add 150 g yogurt.", "amount", "150 g", "", true, false},
		{"amount other clause", "Remove rice; add 150 g yogurt.", "amount", "150 g", "150 g", true, false},
		{"amount unique", "Remove 150 g rice.", "amount", "150 g", "150 g", false, true},
		{"time empty", "Remove rice; add yogurt at 09:00.", "time", "09:00", "", true, false},
		{"time other clause", "Remove rice; add yogurt at 09:00.", "time", "09:00", "09:00", true, false},
		{"time unique", "Remove rice at 09:00.", "time", "09:00", "09:00", false, true},
		{"accidental character", "Log an apple.", "order", "first", "a", false, false},
		{"substring", "Firstly add yogurt.", "order", "first", "First", false, false},
		{"other clause order", "First, log yogurt; leave the rice alone.", "order", "first", "First", false, true},
		{"unicode boundary", "αFirstβ log yogurt.", "order", "first", "First", false, false},
		{"punctuation", "(First), rice.", "order", "first", "First", false, true},
		{"empty order", "First rice.", "order", "first", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testContext()
			addTwin(&c)
			c.Message = tc.message
			ref := ItemRef{ItemID: "i1", Version: "v1", Disambiguator: &Disambiguator{Kind: tc.kind, Value: tc.value, UserSpan: tc.span}}
			ops := []Operation{op("r", RemoveKind, Remove{Target: ref})}
			if tc.add {
				a := add("a", "yogurt").Payload.(Add)
				a.Item.PortionG = ptr(150)
				a.When.Time = sp("09:00")
				ops = append(ops, op("a", AddKind, a))
			}
			_, issues := Validate(testAnswer(ops...), c)
			if (len(issues) == 0) != tc.valid {
				t.Fatal(issues)
			}
		})
	}
}
func TestRound18PhotoOperations(t *testing.T) {
	for _, kind := range []Kind{AddKind, FixKind, RemoveKind, MoveKind} {
		t.Run(string(kind), func(t *testing.T) {
			c := testContext()
			c.PhotoIDs = []string{"photo"}
			o := add("a", "Apple")
			switch kind {
			case FixKind:
				o = fix("f", "share", .5)
				p := o.Payload.(Fix)
				p.Evidence = Evidence{Basis: "photo", PhotoIDs: c.PhotoIDs}
				o.Payload = p
			case RemoveKind:
				o = remove("r")
			case MoveKind:
				o = move("m")
			}
			_, issues := Validate(testAnswer(o), c)
			want := kind == AddKind || kind == FixKind
			if (len(issues) == 0) != want {
				t.Fatal(issues)
			}
		})
	}
}

func TestRound18SingletonOrderSpan(t *testing.T) {
	for _, span := range []string{"", "a", "Fir", "First"} {
		t.Run(span, func(t *testing.T) {
			c := testContext()
			c.Message = "First, log an apple."
			target := ItemRef{ItemID: "i1", Version: "v1", Disambiguator: &Disambiguator{Kind: "order", Value: "first", UserSpan: span}}
			_, issues := Validate(testAnswer(op("r", RemoveKind, Remove{Target: target})), c)
			if (len(issues) == 0) != (span == "First") {
				t.Fatal(issues)
			}
		})
	}
}
func TestRound18TwinFixToCollision(t *testing.T) {
	for _, form := range []string{"portion_g", "portion_g_delta", "share", "revised"} {
		t.Run(form, func(t *testing.T) {
			c := testContext()
			addTwin(&c)
			c.Message = "Remove 150 g rice; change yogurt to 150 g."
			other := c.Items["i1"]
			other.ID, other.Food.Item = "other", "Yogurt"
			c.Items["other"] = other
			value := 150.0
			if form == "share" {
				value = 1.5
			}
			if form == "portion_g_delta" {
				value = 0
			}
			change := Change{Form: form, Value: &value}
			if form == "revised" {
				change.Value = nil
				food := other.Food
				change.Revised = &food
			}
			fixOp := fix("f", "share", 1)
			payload := fixOp.Payload.(Fix)
			payload.Target.ItemID, payload.Target.Version, payload.Change = other.ID, other.Version, change
			fixOp.Payload = payload
			target := ItemRef{ItemID: "i1", Version: "v1", Disambiguator: &Disambiguator{Kind: "amount", Value: "150 g", UserSpan: "150 g"}}
			_, issues := Validate(testAnswer(op("r", RemoveKind, Remove{Target: target}), fixOp), c)
			if len(issues) == 0 {
				t.Fatal("fix-to value selected a twin")
			}
		})
	}
}
