package fuel

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func buttonTestPtr[T any](v T) *T { return &v }

func TestRankButtons(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	use := func(key, name string, days float64) ButtonUse {
		return ButtonUse{Key: key, Item: name, Kind: "food", PortionG: buttonTestPtr(100.0), At: now.Add(-time.Duration(days * 24 * float64(time.Hour)))}
	}
	tests := []struct {
		name   string
		uses   []ButtonUse
		prefs  []ButtonPreference
		limit  int
		keys   []string
		scores []float64
	}{
		{name: "empty", limit: 5, keys: []string{}, scores: []float64{}},
		{name: "zero limit", uses: []ButtonUse{use("a", "apple", 0)}, keys: []string{}, scores: []float64{}},
		{name: "negative limit", limit: -1, keys: []string{}, scores: []float64{}},
		{name: "score", uses: []ButtonUse{use("a", "apple", 21), use("b", "banana", 0), use("a", "apple", 21), use("a", "apple", 42)}, limit: 5, keys: []string{"a", "b"}, scores: []float64{1.25, 1}},
		{name: "decay", uses: []ButtonUse{use("a", "apple", 0), use("a", "apple", 21), use("a", "apple", 42), use("b", "banana", 10.5)}, limit: 5, keys: []string{"a", "b"}, scores: []float64{1.75, 0.7071067811865476}},
		{name: "newest tie", uses: []ButtonUse{use("a", "apple", 21), use("a", "apple", 21), use("b", "banana", 0)}, limit: 5, keys: []string{"b", "a"}, scores: []float64{1, 1}},
		{name: "key tie", uses: []ButtonUse{use("b", "banana", 0), use("a", "apple", 0)}, limit: 5, keys: []string{"a", "b"}, scores: []float64{1, 1}},
		{name: "pins", uses: []ButtonUse{use("a", "apple", 0), use("b", "banana", 21), use("c", "carrot", 42)}, prefs: []ButtonPreference{{Key: "c", PinRank: buttonTestPtr(0)}, {Key: "b", PinRank: buttonTestPtr(1)}}, limit: 5, keys: []string{"c", "b", "a"}, scores: []float64{0.25, 0.5, 1}},
		{name: "pin ties", uses: []ButtonUse{use("a", "apple", 21), use("b", "banana", 0)}, prefs: []ButtonPreference{{Key: "a", PinRank: buttonTestPtr(0)}, {Key: "b", PinRank: buttonTestPtr(0)}}, limit: 5, keys: []string{"b", "a"}, scores: []float64{1, 0.5}},
		{name: "hidden pin", uses: []ButtonUse{use("a", "apple", 0), use("b", "banana", 0)}, prefs: []ButtonPreference{{Key: "a", PinRank: buttonTestPtr(0), Hidden: true}}, limit: 1, keys: []string{"b"}, scores: []float64{1}},
		{name: "unused pin", prefs: []ButtonPreference{{Key: "p", PinRank: buttonTestPtr(0)}, {Key: "q"}, {Key: "hidden", PinRank: buttonTestPtr(1), Hidden: true}}, limit: 5, keys: []string{"p"}, scores: []float64{0}},
		{name: "old pin", uses: []ButtonUse{use("a", "apple", 61), use("b", "banana", 61)}, prefs: []ButtonPreference{{Key: "a", PinRank: buttonTestPtr(0)}}, limit: 5, keys: []string{"a"}, scores: []float64{0}},
		{name: "window", uses: []ButtonUse{use("a", "apple", 60), use("b", "banana", 60+1.0/86400), use("c", "carrot", -1.0/86400)}, limit: 5, keys: []string{"a"}, scores: []float64{0.13801118920922656}},
		{name: "family details", uses: []ButtonUse{use("a", "Lime juice, half a lime", 21), use("b", "lime juice (fresh)", 0)}, limit: 5, keys: []string{"b"}, scores: []float64{1.5}},
		{name: "family subset", uses: []ButtonUse{use("a", "water", 21), use("b", "sparkling water", 0)}, limit: 5, keys: []string{"b"}, scores: []float64{1.5}},
		{name: "family candidates use count before score", uses: []ButtonUse{use("a", "water lime", 42), use("a", "water lime", 42), use("b", "water lemon", 0), use("c", "water", 21)}, limit: 5, keys: []string{"b", "c"}, scores: []float64{1, 1}},
		{name: "empty key is ignored", uses: []ButtonUse{use("", "apple", 0)}, limit: 5, keys: []string{}, scores: []float64{}},
		{name: "unnamed keys stay distinct", uses: []ButtonUse{use("a", "", 0), use("b", "", 0)}, limit: 5, keys: []string{"a", "b"}, scores: []float64{1, 1}},
		{name: "shared word is insufficient", uses: []ButtonUse{use("a", "moka coffee", 0), use("b", "filter coffee", 0)}, limit: 5, keys: []string{"a", "b"}, scores: []float64{1, 1}},
		{name: "hidden variant", uses: []ButtonUse{use("a", "water", 21), use("b", "sparkling water", 0)}, prefs: []ButtonPreference{{Key: "a", Hidden: true}}, limit: 5, keys: []string{}, scores: []float64{}},
		{name: "pin variant", uses: []ButtonUse{use("a", "water", 21), use("b", "sparkling water", 0)}, prefs: []ButtonPreference{{Key: "a", PinRank: buttonTestPtr(2)}, {Key: "b", PinRank: buttonTestPtr(1)}}, limit: 5, keys: []string{"b"}, scores: []float64{1.5}},
		{name: "preference key tie", uses: []ButtonUse{use("a", "water", 21), use("b", "sparkling water", 0)}, prefs: []ButtonPreference{{Key: "b"}, {Key: "a"}}, limit: 5, keys: []string{"a"}, scores: []float64{1.5}},
		{name: "workout keys stay distinct", uses: []ButtonUse{use("workout:a", "run", 0), use("workout:b", "run", 0), use("c", "run", 0)}, limit: 5, keys: []string{"c", "workout:a", "workout:b"}, scores: []float64{1, 1, 1}},
		{name: "limit", uses: []ButtonUse{use("a", "apple", 0), use("b", "banana", 21)}, limit: 1, keys: []string{"a"}, scores: []float64{1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				uses := append([]ButtonUse(nil), tt.uses...)
				if reverse {
					for i, j := 0, len(uses)-1; i < j; i, j = i+1, j-1 {
						uses[i], uses[j] = uses[j], uses[i]
					}
				}
				got := RankButtons(uses, tt.prefs, now, tt.limit)
				keys := []string{}
				for i, b := range got {
					keys = append(keys, b.Key)
					if i < len(tt.scores) && math.Abs(b.Score-tt.scores[i]) > 1e-14 {
						t.Errorf("score %s=%.17g want %.17g", b.Key, b.Score, tt.scores[i])
					}
				}
				if !reflect.DeepEqual(keys, tt.keys) {
					t.Fatalf("keys %v want %v", keys, tt.keys)
				}
			}
		})
	}
}

func TestRankButtonsDisplayAndPurity(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		old   bool
		scale *float64
		want  float64
	}{
		{"default", false, nil, 200}, {"scaled", false, buttonTestPtr(1.5), 300}, {"old pinned portion", true, buttonTestPtr(2.0), 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			at := now
			if tt.old {
				at = now.Add(-61 * 24 * time.Hour)
			}
			uses := []ButtonUse{{Key: "old", Item: "water", At: at.Add(-time.Hour), VolumeML: buttonTestPtr(100.0)}, {Key: "new", Item: "sparkling water", Kind: "drink", At: at, VolumeML: buttonTestPtr(200.0), PortionG: buttonTestPtr(200.0)}}
			prefs := []ButtonPreference{{Key: "old", PinRank: buttonTestPtr(0), Label: buttonTestPtr("My drink"), Scale: tt.scale}}
			got := RankButtons(uses, prefs, now, 5)
			if len(got) != 1 {
				t.Fatalf("buttons=%v", got)
			}
			b := got[0]
			if b.Key != "old" || b.Item != "sparkling water" || b.Label != "My drink" || b.Kind != "drink" || !b.LastUsedAt.Equal(at) || *b.PortionG != tt.want || *b.VolumeML != tt.want {
				t.Fatalf("button=%+v", b)
			}
			*b.VolumeML = 1
			*b.PortionG = 1
			*b.PinRank = 9
			if *uses[1].VolumeML != 200 || *uses[1].PortionG != 200 || *prefs[0].PinRank != 0 || uses[1].Item != "sparkling water" {
				t.Fatal("mutated input")
			}
		})
	}
	for _, label := range []*string{nil, buttonTestPtr("Run")} {
		got := RankButtons(nil, []ButtonPreference{{Key: "workout:run", PinRank: buttonTestPtr(0), Label: label}}, now, 1)[0]
		want := "workout:run"
		if label != nil {
			want = *label
		}
		if got.Label != want || got.PortionG != nil || got.VolumeML != nil || !got.LastUsedAt.IsZero() {
			t.Fatalf("unknown pin=%+v", got)
		}
	}
}

func TestRankButtonsNutrition(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		value, scale, want *float64
	}{
		{"unknown", nil, nil, nil},
		{"known zero", buttonTestPtr(0.0), nil, buttonTestPtr(0.0)},
		{"default", buttonTestPtr(157.5), nil, buttonTestPtr(157.5)},
		{"scaled and rounded", buttonTestPtr(157.5), buttonTestPtr(0.5), buttonTestPtr(78.8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			use := ButtonUse{Key: "food", Item: "Oats", At: now, Kcal: tc.value, ProteinG: tc.value}
			prefs := []ButtonPreference{{Key: "food", Scale: tc.scale}}
			b := RankButtons([]ButtonUse{use}, prefs, now, 1)[0]
			if !reflect.DeepEqual(b.Kcal, tc.want) || !reflect.DeepEqual(b.ProteinG, tc.want) {
				t.Fatalf("nutrition: %+v", b)
			}
			scale := 1.0
			if tc.scale != nil {
				scale = *tc.scale
			}
			if b.Scale != scale || b.Pinned {
				t.Fatalf("preference: %+v", b)
			}
			if b.Kcal != nil {
				*b.Kcal = -1
				*b.ProteinG = -2
				if *tc.value < 0 {
					t.Fatal("mutated use")
				}
			}
		})
	}
}
