package fuel

import (
	"reflect"
	"testing"
	"time"
)

func TestRankSearchButtons(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	use := func(key, name string, days int) ButtonUse {
		return ButtonUse{Key: key, Item: name, At: now.Add(-time.Duration(days) * 24 * time.Hour)}
	}
	for _, tc := range []struct {
		name  string
		uses  []ButtonUse
		prefs []ButtonPreference
		keys  []string
	}{
		{name: "empty", keys: []string{}},
		{name: "old unpinned", uses: []ButtonUse{use("a", "apple", 200)}, keys: []string{"a"}},
		{name: "scored first", uses: []ButtonUse{use("a", "apple", 200), use("b", "banana", 0), use("c", "carrot", 21), use("c", "carrot", 21), use("c", "carrot", 21)}, keys: []string{"c", "b", "a"}},
		{name: "zero scores by newest then key", uses: []ButtonUse{use("a", "apple", 400), use("c", "carrot", 61), use("b", "banana", 61), use("d", "dates", 200)}, keys: []string{"b", "c", "d", "a"}},
		{name: "hidden old slot", uses: []ButtonUse{use("a", "apple", 200)}, prefs: []ButtonPreference{{Key: "a", Hidden: true}}, keys: []string{}},
		{name: "old family", uses: []ButtonUse{use("a", "water", 200), use("b", "sparkling water", 100)}, keys: []string{"b"}},
		{name: "hidden old variant", uses: []ButtonUse{use("a", "water", 200), use("b", "sparkling water", 100)}, prefs: []ButtonPreference{{Key: "a", Hidden: true}}, keys: []string{}},
		{name: "pins first", uses: []ButtonUse{use("a", "apple", 200), use("b", "banana", 0), use("c", "carrot", 100)}, prefs: []ButtonPreference{{Key: "a", PinRank: buttonTestPtr(0)}}, keys: []string{"a", "b", "c"}},
		{name: "future ignored", uses: []ButtonUse{use("a", "apple", -1)}, keys: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				uses := append([]ButtonUse(nil), tc.uses...)
				if reverse {
					for i, j := 0, len(uses)-1; i < j; i, j = i+1, j-1 {
						uses[i], uses[j] = uses[j], uses[i]
					}
				}
				before := append([]ButtonUse(nil), uses...)
				keys := []string{}
				for _, b := range rankSearchButtons(uses, tc.prefs, now) {
					keys = append(keys, b.Key)
					if b.LastUsedAt.Before(now.Add(-60*24*time.Hour)) && b.Score != 0 {
						t.Fatalf("old slot gained a score: %+v", b)
					}
				}
				if !reflect.DeepEqual(keys, tc.keys) {
					t.Fatalf("keys %v, want %v", keys, tc.keys)
				}
				if !reflect.DeepEqual(uses, before) {
					t.Fatal("search mutated uses")
				}
			}
		})
	}
}
