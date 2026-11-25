package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/turnproto"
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
		{name: "plural tie", q: ProtocolSelectorQuery{Name: "rices"}, ids: "a,b", complete: true},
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

func TestProtocolLocaleAmounts(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		text   string
		value  float64
		volume bool
		valid  bool
	}{
		{"remove 12,5 g rice", 12.5, false, true},
		{"entferne 12,5 g Reis", 12.5, false, true},
		{"remove 12.5 g rice", 12.5, false, true},
		{"entferne 12.5 g Reis", 12.5, false, true},
		{"remove 0,5 l rice", 500, true, true},
		{"entferne 0,5 l Reis", 500, true, true},
		{"remove 0.5 l rice", 500, true, true},
		{"entferne 0.5 l Reis", 500, true, true},
		{"remove 1.250,5 g rice", 1250.5, false, true},
		{"entferne 1.250,5 g Reis", 1250.5, false, true},
		{"remove 1,250.5 g rice", 1250.5, false, true},
		{"entferne 1,250.5 g Reis", 1250.5, false, true},
		{"remove 1,5 g rice", 1.5, false, true},
		{"entferne 1,5g Reis", 1.5, false, true},
		{"remove 1,250 g rice", 1250, false, false},
		{"entferne 1.250 g Reis", 1250, false, false},
		{"remove 1,25.5 g rice", 5, false, false},
		{"entferne 1.25,5 g Reis", 5, false, false},
		{"remove 1,,5 g rice", 5, false, false},
		{"entferne 1..5 g Reis", 5, false, false},
		{"remove -1,5 g rice", 5, false, false},
		{"entferne +1,5 g Reis", 5, false, false},
		{"remove 1/5 g rice", 5, false, false},
		{"entferne .5 g Reis", 5, false, false},
		{"remove 5, g rice", 5, false, false},
		{"entferne 5 mg Reis", 5, false, false},
		{"entferne 1'250,5 g Reis", 250.5, false, false},
		{"remove 1 250,5 g rice", 250.5, false, false},
		{"remove 5 g toast, rice", 5, false, false},
		{"entferne 5 g Toast, Reis", 5, false, false},
		{"remove 0,5 l toast, rice", 500, true, false},
		{"entferne 0,5 l Toast, Reis", 500, true, false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			wanted := protocolTestItem("wanted", "rice", "2026-11-25", at)
			wanted.Aliases = []string{"Reis"}
			decoy := wanted
			decoy.ItemID = "decoy"
			wanted.Effective.PortionG, decoy.Effective.PortionG = protocolNumber(tc.value), protocolNumber(5)
			if tc.volume {
				wanted.Effective.VolumeML, decoy.Effective.VolumeML = protocolNumber(tc.value), protocolNumber(5)
			}
			for _, items := range [][]ProtocolItem{{wanted, decoy}, {decoy}} {
				qs := ProtocolTextSelectors(tc.text, items, at, time.UTC)
				sels, err := BuildProtocolSelectors(items, qs, true, time.UTC)
				if err != nil || len(sels.Items) != 1 {
					t.Fatalf("selectors %+v: %v", sels, err)
				}
				id, authorized := sels.Items[0].AuthorizedItem()
				if tc.valid && len(items) == 2 {
					if !authorized || id != "wanted" {
						t.Fatalf("wrong amount: %+v", sels.Items[0])
					}
				} else if tc.valid {
					// An unmatched valid amount leaves the named candidate unchanged.
					if !authorized || id != "decoy" {
						t.Fatalf("unmatched amount constrained the target: %+v", sels.Items[0])
					}
				} else if authorized || !tc.valid && sels.Items[0].Complete {
					t.Fatalf("ambiguous amount authorized: %+v", sels.Items[0])
				}
			}
		})
	}
}

func TestProtocolAmbiguousSelectorWording(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	rice := protocolTestItem("it_12345678", "rice", "2026-11-25", at)
	rice.Aliases = []string{"Reis"}
	pudding := protocolTestItem("pudding", "rice pudding", "2026-11-25", at)
	for _, tc := range []struct {
		text string
		want string
	}{
		{"remove first rice", rice.ItemID}, {"remove last rice", rice.ItemID},
		{"remove second rice", ""}, {"remove third rice", ""},
		{"remove the 2nd rice", ""}, {"remove 2 rice", ""},
		{"remove the first serving of rice", ""}, {"remove rice first", ""},
		{"entferne den zweiten Reis", ""}, {"entferne den 2. Reis", ""},
		{"remove both rice", ""}, {"remove all rice", ""},
		{"entferne beide Reis", ""}, {"entferne allen Reis", ""},
		{"remove not the rice", ""}, {"do not remove rice", ""},
		{"don't remove rice", ""}, {"remove everything except rice", ""},
		{"entferne nicht den Reis", ""}, {"entferne keinen Reis", ""},
		{"remove rice pudding", pudding.ItemID},
		{"remove rice, rice pudding", ""}, {"remove rice pudding, rice", ""},
		{"remove brown rice", ""}, {"remove rice cakes", ""},
		{"remove rice pudding rice pudding", ""},
		{"remove 100 g toast, rice", ""},
		{"remove 200 g rice item it_12345678", ""},
		{"remove not item it_12345678", ""},
		{"remove both item it_12345678", ""},
		{"remove the 2nd item it_12345678", ""},
		{"remove first item it_12345678", ""},
		{"remove last item it_12345678", ""},
		{"remove newest item it_12345678", ""},
		{"remove 200 g item it_12345678", ""},
		{"don’t remove rice", ""},
		{"move rice to yesterday, not rice", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			for _, items := range [][]ProtocolItem{{rice, pudding}, {rice}} {
				qs := ProtocolTextSelectors(tc.text, items, at, time.UTC)
				sels, err := BuildProtocolSelectors(items, qs, true, time.UTC)
				if err != nil {
					t.Fatal(err)
				}
				want := tc.want
				if want == pudding.ItemID && len(items) == 1 {
					want = ""
				}
				got := ""
				for _, sel := range sels.Items {
					if id, ok := sel.AuthorizedItem(); ok {
						got = id
					}
				}
				if got != want {
					t.Fatalf("authorized %q, want %q: %+v", got, want, sels)
				}
			}
		})
	}
}

func TestProtocolNewestEntryGroupAuthorization(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, text := range []string{"move that to yesterday", "move the last one to yesterday", "move the newest to yesterday"} {
		for _, sameEntry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/same_entry=%v", text, sameEntry), func(t *testing.T) {
				a := protocolTestItem("a", "rice", "2026-11-25", at)
				b := protocolTestItem("b", "beans", "2026-11-25", at)
				if sameEntry {
					b.EntryID = a.EntryID
				}
				items := []ProtocolItem{a, b}
				sels, err := BuildProtocolSelectors(items, ProtocolTextSelectors(text, items, at, time.UTC), true, time.UTC)
				if err != nil || len(sels.Items) != 1 || sels.Items[0].Complete != sameEntry {
					t.Fatalf("selectors %+v: %v", sels, err)
				}
				_, req := protocolFixture()
				_, executor := executorHarness(t)
				c := ProtocolContext{Turn: req.Turn, Message: ProtocolMessage{Text: text}, Selectors: sels, Days: protocolCollection([]ProtocolDay{{Date: "2026-11-25", ProtocolCollection: protocolCollection(items)}})}
				v, err := executor.validationContext(context.Background(), ProtocolContextResult{Context: c})
				if err != nil {
					t.Fatal(err)
				}
				v.Dates["2026-11-24"] = turnproto.DateContext{}
				refs := []turnproto.ItemRef{}
				for _, it := range items {
					food := executorFood(it.Name)
					v.Items[it.ItemID] = turnproto.Item{ID: it.ItemID, Version: it.Version, Food: food, Base: food, Share: 1, When: turnproto.When{Date: it.RecordDate}, FuelOwned: true, CanMove: true}
					refs = append(refs, turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: sels.Items[0].SelectorID})
				}
				answer := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: v.ID, Operations: []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: refs, When: turnproto.When{Date: "2026-11-24"}}}}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
				n, issues := turnproto.Validate(answer, v)
				if (n != nil) != sameEntry {
					t.Fatalf("group validation: %+v", issues)
				}
				if !sameEntry && (len(issues) == 0 || issues[0].Code != "selector") {
					t.Fatalf("wrong refusal: %+v", issues)
				}
			})
		}
	}
}

func TestProtocolAmountScanner(t *testing.T) {
	for _, tc := range []struct {
		text  string
		value float64
		valid bool
	}{
		{"0 g", 0, true}, {"100 g", 100, true},
		{"12,5 ml", 12.5, true}, {"1,5 x", 1.5, true},
		{"1.5 kg", 1500, true}, {"0.5 l", 500, true},
		{"1.250.000,5 g", 1250000.5, true},
		{"1,250,000.5 g", 1250000.5, true},
		{"1.250 g", 0, false}, {"1,250 g", 0, false},
		{"1.250.000 g", 0, false}, {"1,250,000 g", 0, false},
		{"1.2.3,4 g", 0, false}, {"1,2,3.4 g", 0, false},
		{"1250,000.5 g", 0, false}, {"1.250, g", 0, false},
		{"1.250,5,6 g", 0, false}, {"x12,5 g", 0, false},
		{". g", 0, false}, {"1 mg", 0, false},
		{strings.Repeat("9", 310) + " g", 0, false},
		{strings.Repeat("9", 308) + " kg", 0, false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got := protocolTextAmounts(tc.text)
			if len(got) != 1 || got[0].valid != tc.valid || tc.valid && got[0].value != tc.value {
				t.Fatalf("amount: %+v", got)
			}
		})
	}
}

func TestProtocolAlcoholGroupAuthorization(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, text string
		complete   bool
		targets    []int
		want       bool
	}{
		{"whole group", "Alcohol was supposed to be all logged for yesterday", true, []int{0, 1}, true},
		{"explicit group", "move all alcohol to yesterday", true, []int{0, 1}, true},
		{"German group", "verschiebe den gesamten Alkohol auf gestern", true, []int{0, 1}, true},
		{"subset", "move all alcohol to yesterday", true, []int{0}, false},
		{"includes water", "move all alcohol to yesterday", true, []int{0, 1, 2}, false},
		{"includes yesterday", "move all alcohol to yesterday", true, []int{0, 1, 3}, false},
		{"incomplete source", "move all alcohol to yesterday", false, []int{0, 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []ProtocolItem{
				protocolTestItem("wine", "wine", "2026-11-25", at),
				protocolTestItem("beer", "beer", "2026-11-25", at.Add(-time.Hour)),
				protocolTestItem("water", "water", "2026-11-25", at),
				protocolTestItem("old", "wine", "2026-11-24", at.AddDate(0, 0, -1)),
				protocolTestItem("unknown", "unknown", "2026-11-25", at),
			}
			for i := range items {
				items[i].Kind = "drink"
				items[i].Nutrients["alcohol_g"] = protocolNumber(10)
			}
			items[2].Nutrients["alcohol_g"] = protocolNumber(0)
			items[4].Nutrients["alcohol_g"] = nil
			sets, err := BuildProtocolSelectors(items, ProtocolTextSelectors(tc.text, items, at, time.UTC), tc.complete, time.UTC)
			if err != nil || len(sets.Items) != 1 || strings.Join(sets.Items[0].CandidateItemIDs, ",") != "beer,wine" {
				t.Fatalf("group %+v: %v", sets, err)
			}
			_, req := protocolFixture()
			_, executor := executorHarness(t)
			c := ProtocolContext{Turn: req.Turn, Message: ProtocolMessage{Text: tc.text}, Selectors: sets, Days: protocolCollection([]ProtocolDay{{Date: "2026-11-25", ProtocolCollection: protocolCollection(items)}})}
			v, err := executor.validationContext(context.Background(), ProtocolContextResult{Context: c})
			if err != nil {
				t.Fatal(err)
			}
			v.Dates["2026-11-24"] = turnproto.DateContext{}
			for _, it := range items {
				food := executorFood(it.Name)
				v.Items[it.ItemID] = turnproto.Item{ID: it.ItemID, Version: it.Version, Food: food, Base: food, Share: 1, When: turnproto.When{Date: it.RecordDate}, FuelOwned: true, CanMove: true}
			}
			refs := []turnproto.ItemRef{}
			for _, i := range tc.targets {
				it := items[i]
				refs = append(refs, turnproto.ItemRef{ItemID: it.ItemID, Version: it.Version, SelectorID: sets.Items[0].SelectorID})
			}
			answer := turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: v.ID, Operations: []turnproto.Operation{{OpID: "move", Kind: turnproto.MoveKind, Payload: turnproto.Move{Targets: refs, When: turnproto.When{Date: "2026-11-24"}}}}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
			n, issues := turnproto.Validate(answer, v)
			if (n != nil) != tc.want {
				t.Fatalf("group validation: %+v", issues)
			}
		})
	}
}

func TestProtocolConversationalSelectorGuards(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	chicken := protocolTestItem("chicken", "chicken", "2026-11-25", at)
	chicken.Aliases = []string{"Hähnchen"}
	water := protocolTestItem("water", "water", "2026-11-25", at)
	water.Aliases = []string{"Wasser"}
	items := []ProtocolItem{chicken, water}
	for _, text := range []string{
		"I measured 380g for one half of the brown chicken can you adjust. But incl bones etc",
		"I measured 380g for one half of the chicken can you adjust. But incl bones etc, not that one",
		"I ended up eating 265g of chicken or water (pure meat and skin)",
		"I ended up eating 265g of chicken nuggets (pure meat and skin)",
		"I ended up eating -265g of chicken (pure meat and skin)",
		"I ate one more bite of chicken or water",
		"I ate one more bite of the second chicken",
		"I actually had two entries just now for water. The first with the 250 ml or 500 ml, can you remove that one?",
		"Ich habe 380g für eine Hälfte vom zweiten Hähnchen gemessen, inklusive Knochen",
		"Ich habe am Ende 265g Hähnchen oder Wasser gegessen (reines Fleisch und Haut)",
		"Ich habe noch einen Bissen vom zweiten Hähnchen gegessen",
		"Ich hatte gerade zwei Einträge für Wasser. Den ersten mit 250 ml oder 500 ml bitte entfernen.",
		"Do not move all alcohol to yesterday",
		"Verschiebe nicht den gesamten Alkohol auf gestern",
	} {
		t.Run(text, func(t *testing.T) {
			sets, err := BuildProtocolSelectors(items, ProtocolTextSelectors(text, items, at, time.UTC), true, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			for _, sel := range sets.Items {
				if sel.Complete {
					t.Fatalf("ambiguous conversational selector: %+v", sel)
				}
			}
		})
	}
}

func TestProtocolSelectorWholeWords(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, text string
		names      []string
		want       string
	}{
		{"walnuts", "actually the walnuts were only 15 g", []string{"Walnut kernels"}, "0"},
		{"skyr", "correct Skyr to 200 g", []string{"Plain low-fat skyr"}, "0"},
		{"German inflection", "korrigiere Eier to 200 g", []string{"Rührei aus 4 Eiern"}, "0"},
		{"German head precedence", "korrigiere Eier to 200 g", []string{"Rührei aus 4 Eiern", "Gekochte Eier"}, "1"},
		{"German head tie", "korrigiere Eier to 200 g", []string{"Gebratene Eier", "Gekochte Eier"}, ""},
		{"English tie", "correct walnuts to 15 g", []string{"Walnut kernels", "Walnut pieces"}, ""},
		{"exact first", "correct Skyr to 200 g", []string{"Plain low-fat skyr", "Skyr"}, "1"},
		{"whole words only", "remove rice", []string{"Licorice"}, ""},
		{"German walnuts", "korrigiere Walnüsse to 15 g", []string{"Walnuss Kerne"}, "0"},
		{"unsupported modifier", "remove fresh walnuts", []string{"Walnut kernels"}, ""},
		{"negation", "do not remove walnuts", []string{"Walnut kernels"}, ""},
		{"alternative", "remove walnuts or skyr", []string{"Walnut kernels", "Plain low-fat skyr"}, ""},
		{"unsupported ordinal", "remove second walnuts", []string{"Walnut kernels"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []ProtocolItem{}
			for i, name := range tc.names {
				items = append(items, protocolTestItem(fmt.Sprint(i), name, "2026-11-25", at))
			}
			queries := ProtocolTextSelectors(tc.text, items, at, time.UTC)
			sets, err := BuildProtocolSelectors(items, queries, true, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, sel := range sets.Items {
				if id, ok := sel.AuthorizedItem(); ok {
					got = id
				}
			}
			if got != tc.want {
				t.Fatalf("selected %q, want %q: %+v", got, tc.want, sets)
			}
		})
	}
}
