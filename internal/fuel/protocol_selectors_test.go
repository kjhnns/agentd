package fuel

import (
	"strings"
	"testing"
	"time"
)

func protocolNumber(n float64) *float64 { return &n }
func protocolTestItem(id, name, date string, at time.Time) ProtocolItem {
	return ProtocolItem{ItemID: id, RowKey: id, EntryID: "entry_" + id, PhotoEntryID: "entry_" + id, Version: "v1", Name: name, Kind: "food", RecordDate: date, EatenAt: at, CreatedAt: at, Effective: ProtocolAmount{PortionG: protocolNumber(100), VolumeML: protocolNumber(250), UnitCount: protocolNumber(2)}, Base: ProtocolAmount{PortionG: protocolNumber(200)}, Nutrients: map[string]*float64{"kcal": protocolNumber(123)}, Custom: map[string]*float64{"x_servings": protocolNumber(0.04)}, PhotoIDs: []string{}, Aliases: []string{}, Changes: protocolCollection([]string{})}
}
func TestProtocolSelectors(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a := protocolTestItem("a", "Rice", "2026-11-25", now.Add(-time.Hour))
	a.Aliases = []string{"risotto"}
	b := protocolTestItem("b", "Rice", "2026-11-25", now)
	b.Effective.PortionG = protocolNumber(200)
	c := protocolTestItem("c", "Tea", "2026-11-24", now.Add(-24*time.Hour))
	c.Kind = "drink"
	for _, tc := range []struct {
		name                 string
		q                    ProtocolSelectorQuery
		ids                  string
		authorized, complete bool
		bad                  bool
	}{
		{name: "explicit", q: ProtocolSelectorQuery{ItemID: "a"}, ids: "a", authorized: true, complete: true},
		{name: "unknown id", q: ProtocolSelectorQuery{ItemID: "unknown"}, complete: true},
		{name: "name tie", q: ProtocolSelectorQuery{Name: " rice "}, ids: "a,b", complete: true},
		{name: "alias", q: ProtocolSelectorQuery{Name: "RISOTTO"}, ids: "a", authorized: true, complete: true},
		{name: "no fuzzy", q: ProtocolSelectorQuery{Name: "rices"}, complete: true},
		{name: "grams intersection", q: ProtocolSelectorQuery{Name: "Rice", PortionG: protocolNumber(200)}, ids: "b", authorized: true, complete: true},
		{name: "volume intersection", q: ProtocolSelectorQuery{Name: "Tea", VolumeML: protocolNumber(250)}, ids: "c", authorized: true, complete: true},
		{name: "count", q: ProtocolSelectorQuery{Name: "Tea", Count: protocolNumber(2)}, ids: "c", authorized: true, complete: true},
		{name: "different amount", q: ProtocolSelectorQuery{Name: "Rice", PortionG: protocolNumber(201)}, complete: true},
		{name: "date", q: ProtocolSelectorQuery{Date: "2026-11-24"}, ids: "c", authorized: true, complete: true},
		{name: "clock", q: ProtocolSelectorQuery{Name: "Rice", Time: "11:00"}, ids: "a", authorized: true, complete: true},
		{name: "first", q: ProtocolSelectorQuery{Name: "Rice", Order: "first"}, ids: "a", authorized: true, complete: true},
		{name: "last", q: ProtocolSelectorQuery{Name: "Rice", Order: "last"}, ids: "b", authorized: true, complete: true},
		{name: "newest food entry", q: ProtocolSelectorQuery{Order: "newest_entry"}, ids: "b", authorized: true, complete: true},
		{name: "incomplete", q: ProtocolSelectorQuery{ItemID: "a"}, ids: "a", complete: false},
		{name: "conflicting constraints", q: ProtocolSelectorQuery{ItemID: "a", Name: "Tea"}, complete: true},
		{name: "unnamed first", q: ProtocolSelectorQuery{Order: "first"}, bad: true},
		{name: "bad order", q: ProtocolSelectorQuery{Order: "any"}, bad: true},
		{name: "bad date", q: ProtocolSelectorQuery{Date: "2026-02-30"}, bad: true},
		{name: "bad time", q: ProtocolSelectorQuery{Time: "25:00"}, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildProtocolSelectors([]ProtocolItem{c, b, a}, []ProtocolSelectorQuery{tc.q}, tc.complete, time.UTC)
			if tc.bad {
				if err == nil {
					t.Fatal("wanted error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Items) != 1 {
				t.Fatal(got)
			}
			sel := got.Items[0]
			_, ok := sel.AuthorizedItem()
			if strings.Join(sel.CandidateItemIDs, ",") != tc.ids || ok != tc.authorized {
				t.Fatalf("%+v authorized %v", sel, ok)
			}
		})
	}
	for _, order := range []string{"first", "last", "newest_entry"} {
		t.Run("tie_"+order, func(t *testing.T) {
			b.EatenAt = a.EatenAt
			b.CreatedAt = a.CreatedAt
			got, err := BuildProtocolSelectors([]ProtocolItem{b, a}, []ProtocolSelectorQuery{{Name: "rice", Order: order}}, true, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := got.Items[0].AuthorizedItem(); ok {
				t.Fatal("tie authorized")
			}
		})
	}
}
func TestProtocolAlternativeConstraintsCannotSelect(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a := protocolTestItem("a", "rice", "2026-11-25", at)
	a.Aliases = []string{"Reis"}
	b := protocolTestItem("b", "rice", "2026-11-24", at.Add(-time.Hour))
	b.Aliases = []string{"Reis"}
	b.Effective.PortionG = protocolNumber(200)
	c := protocolTestItem("c", "toast", "2026-11-25", at)
	for _, text := range []string{
		"remove 100 g rice or 200 g rice", "entferne 100 g Reis oder 200 g Reis",
		"remove 100 g rice and 200 g rice", "entferne 100 g Reis und 200 g Reis",
		"remove rice or toast", "entferne Reis oder Toast",
		"remove rice and toast", "entferne Reis und Toast",
		"remove 100 g rice; remove 200 g rice", "entferne 100 g Reis; entferne 200 g Reis",

		"remove the first or the second", "entferne den ersten oder den zweiten",
		"remove rice yesterday or today", "entferne Reis gestern oder heute",
		"remove rice on 2026-11-24 and 2026-11-25", "entferne Reis am 2026-11-24 und 2026-11-25",
	} {
		t.Run(text, func(t *testing.T) {
			for _, items := range [][]ProtocolItem{{a, b, c}, {a}} {
				qs := ProtocolTextSelectors(text, items, at, time.UTC)
				sels, err := BuildProtocolSelectors(items, qs, true, time.UTC)
				if err != nil {
					t.Fatal(err)
				}
				if len(sels.Items) == 0 {
					t.Fatal("lost unresolved candidates")
				}
				for _, s := range sels.Items {
					if _, ok := s.AuthorizedItem(); ok {
						t.Fatalf("authorized: %+v", s)
					}
					if len(items) > 1 && len(s.CandidateItemIDs) < 2 {
						t.Fatalf("narrowed candidates: %+v", s)
					}
				}
			}
		})
	}
}

func TestProtocolTextSelectors(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	rice := protocolTestItem("a", "Rice", "2026-11-25", now)
	rice.Aliases = []string{"risotto"}
	for _, tc := range []struct {
		text, name, order, date string
		amount                  *float64
		count                   int
	}{
		{text: "remove first rice", name: "rice", order: "first", count: 1},
		{text: "move last rice to yesterday", name: "rice", order: "last", count: 1},
		{text: "correct 100 g rice", name: "rice", amount: protocolNumber(100), count: 1},
		{text: "rice to 200 g", name: "rice", count: 1},
		{text: "licorice", count: 0},
		{text: "risotto", name: "risotto", count: 1},
		{text: "only half", order: "newest_entry", count: 1},
		{text: "that", order: "newest_entry", count: 1},
		{text: "rice on 2026-11-23", name: "rice", date: "2026-11-23", count: 1},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got := ProtocolTextSelectors(tc.text, []ProtocolItem{rice}, now, time.UTC)
			if len(got) != tc.count {
				t.Fatal(got)
			}
			if tc.count == 0 {
				return
			}
			q := got[0]
			if q.Name != tc.name || q.Order != tc.order || q.Date != tc.date || !protocolAmountMatches(tc.amount, q.PortionG) || (tc.amount == nil && q.PortionG != nil) {
				t.Fatalf("%+v", q)
			}
		})
	}
}
func TestProtocolDates(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Zurich")
	at := time.Date(2026, 3, 29, 22, 30, 0, 0, time.UTC)
	for _, tc := range []struct{ text, want string }{
		{"today yesterday", "2026-03-30,2026-03-29"},
		{"last monday", "2026-03-23"},
		{"this monday", "2026-03-30"},
		{"last sunday", "2026-03-29"},
		{"monday", ""},
		{"2026-02-30", "2026-02-30"},
		{"2026-03-28 2026-03-28", "2026-03-28"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := strings.Join(protocolDates(tc.text, at, loc), ","); got != tc.want {
				t.Fatalf("%s != %s", got, tc.want)
			}
		})
	}
}
func TestProtocolSelectorLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		span int
		bad  bool
	}{{"24", 24, 0, false}, {"25", 25, 0, true}, {"bytes", 1, 17 * 1024, true}} {
		t.Run(tc.name, func(t *testing.T) {
			qs := []ProtocolSelectorQuery{}
			for i := 0; i < tc.n; i++ {
				qs = append(qs, ProtocolSelectorQuery{ItemID: string(rune('a' + i)), TextSpan: strings.Repeat("x", tc.span)})
			}
			_, err := BuildProtocolSelectors(nil, qs, true, time.UTC)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
		})
	}
}

func TestProtocolExplicitTextAndMoveDates(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	item := protocolTestItem("it_12345678", "Rice", "2026-11-24", at)
	for _, tc := range []struct{ text, id, date, order string }{
		{"remove it_12345678", "it_12345678", "", ""},
		{"move rice from yesterday to today", "", "2026-11-24", ""},
		{"move rice to yesterday", "", "", ""},
		{"remove first or last rice", "", "", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			qs := ProtocolTextSelectors(tc.text, []ProtocolItem{item}, at, time.UTC)
			if len(qs) != 1 || qs[0].ItemID != tc.id || qs[0].Date != tc.date || qs[0].Order != tc.order {
				t.Fatal(qs)
			}
		})
	}
}

func TestProtocolUnresolvedDatesCannotSelect(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	items := []ProtocolItem{protocolTestItem("it_12345678", "rice", "2026-11-25", at)}
	for _, text := range []string{"remove rice on monday", "remove rice last week", "remove rice yesterday or today"} {
		t.Run(text, func(t *testing.T) {
			q := ProtocolTextSelectors(text, items, at, time.UTC)
			s, err := BuildProtocolSelectors(items, q, true, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Items) != 1 {
				t.Fatal(s)
			}
			if _, ok := s.Items[0].AuthorizedItem(); ok {
				t.Fatal("unresolved date authorized a target")
			}
		})
	}
}
