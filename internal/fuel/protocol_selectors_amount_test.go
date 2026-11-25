package fuel

import (
	"strings"
	"testing"
	"time"
)

func TestProtocolSelectorAmountsAfterOtherConstraints(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	rice100 := protocolTestItem("rice100", "rice", "2026-11-25", at.Add(-time.Hour))
	rice100.Aliases = []string{"Reis"}
	rice100.Effective = ProtocolAmount{PortionG: protocolNumber(100), UnitCount: protocolNumber(1)}
	rice200 := rice100
	rice200.ItemID, rice200.RowKey, rice200.EntryID = "rice200", "rice200", "entry200"
	rice200.EatenAt, rice200.CreatedAt = at, at
	rice200.Effective = ProtocolAmount{PortionG: protocolNumber(200), UnitCount: protocolNumber(2)}
	yesterday := rice200
	yesterday.ItemID, yesterday.RecordDate = "yesterday", "2026-11-24"
	yesterday.EatenAt = at.AddDate(0, 0, -1)
	chicken := rice200
	chicken.ItemID, chicken.Name, chicken.Aliases = "chicken", "chicken", nil
	water250 := protocolTestItem("water250", "water", "2026-11-25", at.Add(-time.Hour))
	water250.Kind, water250.Effective = "drink", ProtocolAmount{VolumeML: protocolNumber(250)}
	water500 := water250
	water500.ItemID, water500.Effective.VolumeML, water500.EatenAt = "water500", protocolNumber(500), at
	rices := []ProtocolItem{rice100, rice200}
	for _, tc := range []struct {
		name, text, ids string
		items           []ProtocolItem
		exact, complete bool
	}{
		{"new grams", "the rice was 50 g", "rice100", []ProtocolItem{rice100}, false, true},
		{"new grams before name", "correct 50 g rice", "rice100", []ProtocolItem{rice100}, false, true},
		{"new grams removal", "remove 50 g rice", "rice100", []ProtocolItem{rice100}, false, true},
		{"matched grams", "the rice was 200 g", "rice200", rices, true, true},
		{"unmatched grams tie", "the rice was 50 g", "rice100,rice200", rices, false, true},
		{"effective not base", "the rice was 200 g", "rice100", []ProtocolItem{rice100}, false, true},
		{"other food matches", "the rice was 200 g", "rice100", []ProtocolItem{rice100, chicken}, false, true},
		{"other date matches", "the rice today was 200 g", "rice100", []ProtocolItem{rice100, yesterday}, false, true},
		{"date matches", "the rice yesterday was 200 g", "yesterday", []ProtocolItem{rice100, yesterday}, true, true},
		{"other time matches", "the rice at 11:00 was 200 g", "rice100", rices, false, true},
		{"first before amount", "the first rice was 200 g", "rice100", rices, false, true},
		{"last before amount", "the last rice was 100 g", "rice200", rices, false, true},
		{"last matches amount", "the last rice was 200 g", "rice200", rices, true, true},
		{"newest matches amount", "the newest rice was 200 g", "rice200", rices, true, true},
		{"alias", "der Reis war 200 g", "rice200", rices, true, true},
		{"kilograms", "the rice was 0.2 kg", "rice200", rices, true, true},
		{"comma kilograms", "der Reis war 0,2 kg", "rice200", rices, true, true},
		{"unknown comma grams", "der Reis war 12,5 g", "rice100", []ProtocolItem{rice100}, false, true},
		{"remove volume", "remove 250 ml water", "water250", []ProtocolItem{water250, water500}, true, true},
		{"litres", "the water was 0.5 l", "water500", []ProtocolItem{water250, water500}, true, true},
		{"new volume", "the water was 300 ml", "water250,water500", []ProtocolItem{water250, water500}, false, true},
		{"count", "the rice was 2x", "rice200", rices, true, true},
		{"new count", "the rice was 3x", "rice100", []ProtocolItem{rice100}, false, true},
		{"missing dimension", "the rice was 250 ml", "rice100", []ProtocolItem{rice100}, false, true},
		{"old and new amount", "correct 100 g rice to 50 g", "rice100", rices, true, true},
		{"two new amounts", "correct 50 g rice to 75 g", "rice100,rice200", rices, false, true},
		{"two matching amounts", "correct 100 g rice to 200 g", "rice100,rice200", rices, false, false},
		{"same amount repeated", "correct 100 g rice to 100 g", "rice100", rices, true, true},
		{"same amount converted", "correct 200 g rice to 0.2 kg", "rice200", rices, true, true},
		{"alternative amounts", "100 g rice or 200 g rice", "rice100,rice200", rices, false, false},
		{"malformed new amount", "the rice was 1,,5 g", "rice100", []ProtocolItem{rice100}, false, false},
		{"ambiguous new amount", "the rice was 1,250 g", "rice100", []ProtocolItem{rice100}, false, false},
		{"negative new amount", "the rice was -50 g", "rice100", []ProtocolItem{rice100}, false, false},
		{"unsupported milligrams", "the rice was 50 mg", "rice100", []ProtocolItem{rice100}, false, false},
		{"new amount with negation", "the rice was not 50 g", "rice100", []ProtocolItem{rice100}, false, false},
		{"new amount with ordinal", "the second rice was 50 g", "rice100,rice200", rices, false, false},
		{"new amount substring", "the brown rice was 50 g", "rice100", []ProtocolItem{rice100}, false, false},
		{"explicit description", "the chicken was 265 g pure meat", "chicken", []ProtocolItem{chicken}, false, true},
		{"English only", "the rice only 50 g", "rice100", []ProtocolItem{rice100}, false, true},
		{"German only", "der Reis nur 50 g", "rice100", []ProtocolItem{rice100}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, complete := range []bool{true, false} {
				sets, err := BuildProtocolSelectors(tc.items, ProtocolTextSelectors(tc.text, tc.items, at, time.UTC), complete, time.UTC)
				if err != nil || len(sets.Items) != 1 {
					t.Fatalf("sets %+v: %v", sets, err)
				}
				sel := sets.Items[0]
				if strings.Join(sel.CandidateItemIDs, ",") != tc.ids || sel.Complete != (complete && tc.complete) || strings.Contains(sel.Rule, "exact_amount") != tc.exact {
					t.Fatalf("unexpected selector: %+v", sel)
				}
				_, authorized := sel.AuthorizedItem()
				if authorized != (complete && tc.complete && !strings.Contains(tc.ids, ",")) {
					t.Fatalf("unexpected authorization: %+v", sel)
				}
			}
		})
	}
}
