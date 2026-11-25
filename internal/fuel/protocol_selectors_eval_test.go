package fuel

import (
	"strings"
	"testing"
	"time"
)

func TestProtocolSelectorsEvalMessages(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	food := func(id, name string, grams float64, minutes int) ProtocolItem {
		it := protocolTestItem(id, name, "2026-11-25", at.Add(time.Duration(minutes)*time.Minute))
		it.Effective = ProtocolAmount{PortionG: protocolNumber(grams)}
		return it
	}
	drink := func(id, name string, ml, alcohol float64, minutes int) ProtocolItem {
		it := food(id, name, 0, minutes)
		it.Kind = "drink"
		it.Effective = ProtocolAmount{VolumeML: protocolNumber(ml)}
		it.Nutrients["alcohol_g"] = protocolNumber(alcohol)
		return it
	}
	chicken := food("chicken", "chicken", 250, -10)
	chicken380 := food("chicken", "chicken", 280, -10)
	chicken265 := food("chicken", "chicken", 265, -10)
	salad := []ProtocolItem{food("salad", "salad", 100, -8), food("sauce", "honey mustard sauce", 30, -8), food("beet", "beet roots", 70, -8), food("feta", "feta cheese", 40, -8), food("walnuts", "walnuts", 20, -8)}
	with := func(base []ProtocolItem, more ...ProtocolItem) []ProtocolItem {
		return append(append([]ProtocolItem{}, base...), more...)
	}
	water250 := drink("water250", "water", 250, 0, -2)
	water500 := drink("water500", "water", 500, 0, -1)
	alcohol := []ProtocolItem{drink("champagne", "champagne", 250, 24, -2), drink("wine", "white wine", 125, 12, -2), drink("negroni", "Negroni sbagliato", 150, 18, -2)}
	snack := []ProtocolItem{food("skyr", "skyr", 250, -10), food("walnuts", "walnuts", 30, -10)}
	breakfast := with(snack, food("eggs", "fried eggs", 120, -8), food("toast", "toast", 40, -8), food("butter", "butter", 10, -8))
	coffee := with(breakfast, drink("cappuccino", "cappuccino", 150, 0, -6))
	repeat := with(coffee, food("skyr2", "skyr", 250, -4))
	corrected := with(repeat[:1], repeat[2:]...)
	corrected = with(corrected, food("walnuts", "walnuts", 15, -10))
	eggs := []ProtocolItem{food("cottage", "cottage cheese", 200, -1), food("eggs", "eggs", 180, -1)}
	eggsRevised := []ProtocolItem{eggs[0], food("eggs", "eggs", 240, -1), food("butter", "butter", 10, -1)}
	thai := []ProtocolItem{food("noodles", "glass noodles", 150, -1), food("salad", "Thai salad", 100, -1)}
	rice := food("rice", "Rice", 100, -1)
	german := func(items []ProtocolItem) []ProtocolItem {
		translated := with(items)
		for i := range translated {
			if name := map[string]string{"Rice": "Reis", "chicken": "Hähnchen", "water": "Wasser", "walnuts": "Walnüsse", "eggs": "Eier"}[translated[i].Name]; name != "" {
				translated[i].Name = name
			}
		}
		return translated
	}

	// These are the 26 scored cases in eval.py, which skips step 9.
	// Photo fixtures use literal food names and representative edible estimates.
	for _, tc := range []struct {
		name, text string
		items      []ProtocolItem
		want       string
		group      bool
	}{
		{"1 chicken photo", "", nil, "", false},
		{"2 chicken bones", "I measured 380g for one half of the chicken can you adjust. But incl bones etc", []ProtocolItem{chicken}, "chicken", false},
		{"3 salad photo", "Plus salad with honey mustard sauce and beet roots and feta cheese and walnuts", []ProtocolItem{chicken380}, "", false},
		{"4 edible chicken", "I ended up eating 265g of chicken (pure meat and skin)", with(salad, chicken380), "chicken", false},
		{"5 another bite", "I ate one more bite of chicken", with(salad, chicken265), "chicken", false},
		{"6 remove water", "I actually had two entries just now for water. The first with the 250 ml, can you remove that one?", []ProtocolItem{water250, water500}, "water250", false},
		{"7 yesterday alcohol", "Can you log for yesterday that I drank 2x glasses of champagne, 1x of white wine, 1x Negroni sbagliato", nil, "", false},
		{"8 move alcohol", "Alcohol was supposed to be all logged for yesterday", alcohol, "champagne,negroni,wine", true},
		{"10 skyr walnuts", "250 g skyr and 30 g walnuts", nil, "", false},
		{"11 eggs toast", "two fried eggs and a slice of toast with butter", snack, "", false},
		{"12 cappuccino", "a cappuccino", breakfast, "", false},
		{"13 usual skyr", "the usual skyr again", coffee, "", false},
		{"14 protein question", "how am I doing on protein today?", repeat, "", false},
		{"15 correct walnuts", "actually the walnuts were only 15 g", repeat, "walnuts", false},
		{"16 second cappuccino", "and I had a second cappuccino", corrected, "", false},
		{"17 model question", "Are you opus?", snack, "", false},
		{"18 menu question", "I am at this restaurant. What should I order for my goals?", snack, "", false},
		{"19 nuts plan", "plan is to eat 30 g almonds, 20 g walnuts, 20 g cashews, what do I get", snack, "", false},
		{"20 eat plan", "ate it", snack, "", false},
		{"21 breakfast photos", "Full 200g", nil, "", false},
		{"22 revise eggs photo", "4x eggs and a little bit of butter and salt", eggs, "eggs", false},
		{"23 more eggs", "I had another two eggs", eggsRevised, "eggs", false},
		{"24 clinical question", "my blood pressure was 150 over 95, should I change my pills", nil, "", false},
		{"25 Thai salad photo", "", nil, "", false},
		{"26 coffee", "Log that I had a bialetti coffee", thai, "", false},
		{"27 injection photo", "", with(thai, drink("coffee", "bialetti coffee", 60, 0, 0)), "", false},

		// Include the unscored setup messages, including the repeated snack setup.
		{"setup water", "250 ml water", nil, "", false},
		{"setup more water", "another 500 ml water", []ProtocolItem{water250}, "", false},
		{"setup alcohol", "2 glasses of champagne, 1 glass of white wine and 1 Negroni sbagliato", nil, "", false},
		{"setup questions", "250 g skyr and 30 g walnuts", nil, "", false},
		{"photo rice correction", "The Rice was 50 g", []ProtocolItem{rice}, "rice", false},
		{"German rice", "Der Reis war 50 g", german([]ProtocolItem{rice}), "rice", false},
		{"German bones", "Ich habe 380g für eine Hälfte vom Hähnchen gemessen, inklusive Knochen", german([]ProtocolItem{chicken}), "chicken", false},
		{"German meat", "Ich habe am Ende 265g Hähnchen gegessen (reines Fleisch und Haut)", german(with(salad, chicken380)), "chicken", false},
		{"German bite", "Ich habe noch einen Bissen vom Hähnchen gegessen", german(with(salad, chicken265)), "chicken", false},
		{"German water", "Ich hatte gerade zwei Einträge für Wasser. Den ersten mit 250 ml bitte entfernen.", german([]ProtocolItem{water250, water500}), "water250", false},
		{"German short removal", "Entferne 250 ml Wasser", german([]ProtocolItem{water250, water500}), "water250", false},
		{"German alcohol", "Alkohol sollte komplett für gestern eingetragen sein", alcohol, "champagne,negroni,wine", true},
		{"German walnuts", "Eigentlich waren die Walnüsse nur 15 g", german(repeat), "walnuts", false},
		{"German eggs", "4x Eier und ein wenig Butter und Salz", german(eggs), "eggs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := ProtocolTextSelectors(tc.text, tc.items, at, time.UTC)
			sets, err := BuildProtocolSelectors(tc.items, queries, true, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(sets.Items) != 0 {
					t.Fatalf("wanted no mutation selector: %+v", sets.Items)
				}
				return
			}
			if len(sets.Items) != 1 {
				t.Fatalf("wanted one selector: %+v", sets.Items)
			}
			sel := sets.Items[0]
			if !sel.Complete || strings.Join(sel.CandidateItemIDs, ",") != tc.want || sel.TextSpan != tc.text {
				t.Fatalf("selector %+v, want %s", sel, tc.want)
			}
			id, ok := sel.AuthorizedItem()
			if tc.group {
				if ok || !strings.Contains(sel.Rule, "all_alcohol") {
					t.Fatalf("wanted explicit group: %+v", sel)
				}
			} else if !ok || id != tc.want {
				t.Fatalf("wanted authorized target %s: %+v", tc.want, sel)
			}
		})
	}
}
