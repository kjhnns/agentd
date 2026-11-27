package fuel

import (
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestButtonMatchesQuery(t *testing.T) {
	for _, tc := range []struct {
		name, item, label, query string
		want                     bool
	}{
		{"empty", "Brown rice", "Lunch", "", true},
		{"whitespace", "Brown rice", "Lunch", " \t\n", true},
		{"substring", "Brown rice", "Lunch", "ric", true},
		{"two words", "Brown rice", "Lunch", "brown rice", true},
		{"reverse order", "Brown rice", "Lunch", "rice brown", true},
		{"case", "Brown RICE", "Lunch", "RiCe", true},
		{"stored label", "Brown rice", "Quick Lunch", "quick", true},
		{"both fields", "Brown rice", "Quick Lunch", "lunch rice", true},
		{"unicode whitespace", "Brown rice", "Lunch", "\trice\u2003brown\n", true},
		{"unicode case", "Äpfel", "", "äPF", true},
		{"no accent folding", "Äpfel", "", "apfel", false},
		{"no other case folding", "Straße", "", "strasse", false},
		{"every word", "Brown rice", "Lunch", "rice soup", false},
		{"no match", "Brown rice", "Lunch", "oats", false},
		{"no joining fields", "Brown", "rice", "brownrice", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buttonMatchesQuery(tc.item, tc.label, tc.query); got != tc.want {
				t.Fatalf("buttonMatchesQuery(%q, %q, %q) = %v, want %v", tc.item, tc.label, tc.query, got, tc.want)
			}
		})
	}
}

func TestC7ButtonSearch(t *testing.T) {
	h := newConsumerHarness(t)
	seed := func(name string) string {
		h.model.fn = func(ModelInput) string { return oneItem(name, 100, 100, 10, false) }
		localCheck(t, h.logText("search-"+strings.ReplaceAll(name, " ", "-"), name))
		return recentKey("food", name, f64(100), nil)
	}
	rice := seed("Brown rice")
	oats := seed("Oats")
	hidden := seed("Hidden rice")
	c7Request(t, h, "PUT", "/fuel/buttons/"+rice, `{"label":"Quick lunch","scale":0.5}`, 200)
	c7Request(t, h, "PUT", "/fuel/buttons/"+oats, `{"pin_rank":0,"label":"Breakfast"}`, 200)
	c7Request(t, h, "PUT", "/fuel/buttons/"+hidden, `{"hidden":true}`, 200)
	c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"Run","kcal":300,"minutes":30}`, 200)
	baseline := c7Request(t, h, "GET", "/fuel/buttons", "", 200).Body.String()
	for _, query := range []string{"", " \t\n\u2003", strings.Repeat(" ", 61)} {
		got := c7Request(t, h, "GET", "/fuel/buttons?q="+url.QueryEscape(query), "", 200).Body.String()
		if got != baseline {
			t.Fatalf("empty query changed response: %s != %s", got, baseline)
		}
	}
	all := c7Buttons(t, h, "")
	if len(all.Pinned) != 1 || len(all.Suggested) != 1 {
		t.Fatalf("fixture: %+v", all)
	}
	for _, tc := range []struct {
		query     string
		pinned    bool
		suggested bool
	}{
		{"rice", false, true},
		{"brown rice", false, true},
		{"rice brown", false, true},
		{"  RiCe  ", false, true},
		{"lunch", false, true},
		{"lunch rice", false, true},
		{"oats", true, false},
		{"breakfast", true, false},
		{"hidden", false, false},
		{"absent", false, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			out := c7Buttons(t, h, "?q="+url.QueryEscape(tc.query))
			wantPinned, wantSuggested := []consumerButtonView{}, []consumerButtonView{}
			if tc.pinned {
				wantPinned = all.Pinned
			}
			if tc.suggested {
				wantSuggested = all.Suggested
			}
			if !reflect.DeepEqual(out.Pinned, wantPinned) || !reflect.DeepEqual(out.Suggested, wantSuggested) || !reflect.DeepEqual(out.Workouts, all.Workouts) {
				t.Fatalf("search changed fields or matches: %+v", out)
			}
		})
	}
}

func TestC7ButtonSearchBeforeLimit(t *testing.T) {
	h := newConsumerHarness(t)
	var keys []string
	for i := 0; i < 45; i++ {
		h.clk.Add(3 * time.Minute)
		keys = append(keys, c7SeedButton(t, h, fmt.Sprintf("Food%c%c", 'a'+i/26, 'a'+i%26)))
	}
	baseline := c7Buttons(t, h, "?limit=40")
	if len(baseline.Suggested) != 40 {
		t.Fatalf("fixture has %d slots, want 40", len(baseline.Suggested))
	}
	for _, b := range baseline.Suggested {
		if b.Key == keys[0] {
			t.Fatal("search target is already in the top 40")
		}
	}
	out := c7Buttons(t, h, "?q=foodaa&limit=1")
	if len(out.Suggested) != 1 || out.Suggested[0].Key != keys[0] {
		t.Fatalf("missing match beyond rank 40: %+v", out)
	}
	c7Request(t, h, "PUT", "/fuel/buttons/"+keys[0], `{"pin_rank":0}`, 200)
	c7Request(t, h, "PUT", "/fuel/buttons/"+keys[1], `{"pin_rank":1}`, 200)
	for _, tc := range []struct {
		query string
		limit int
	}{{"?q=food", 12}, {"?q=food&limit=1", 1}, {"?q=food&limit=40", 40}} {
		out := c7Buttons(t, h, tc.query)
		if len(out.Pinned) != 2 || out.Pinned[0].Key != keys[0] || out.Pinned[1].Key != keys[1] || len(out.Suggested) != tc.limit {
			t.Fatalf("search limit %s: %+v", tc.query, out)
		}
		if !reflect.DeepEqual(out.Suggested, baseline.Suggested[:tc.limit]) {
			t.Fatal("search changed ranking or button fields")
		}
	}
}

func TestC7ButtonSearchQueryLength(t *testing.T) {
	h := newConsumerHarness(t)
	for _, char := range []string{"a", "界", "😀"} {
		c7Request(t, h, "GET", "/fuel/buttons?q="+url.QueryEscape(" \t"+strings.Repeat(char, 60)+"\u2003"), "", 200)
		w := c7Request(t, h, "GET", "/fuel/buttons?q="+url.QueryEscape(strings.Repeat(char, 61)), "", 400)
		body := decode[struct {
			Error struct {
				Code      string `json:"code"`
				Retryable bool   `json:"retryable"`
			} `json:"error"`
		}](t, w)
		if body.Error.Code != "bad_input" || body.Error.Retryable {
			t.Fatalf("unexpected error body: %s", w.Body)
		}
	}
}

func TestC7ButtonSearchAccountReadIsolation(t *testing.T) {
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Commit = AccountCommit })
	for _, token := range []string{f.at, f.bt} {
		requireCode(t, f.do("POST", "/fuel/log", token, map[string]string{"client_id": "search-fixture", "text": "meal"}), 200)
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"beta-private", 2}, {"alpha-private", 0}} {
		w := f.do("GET", "/fuel/buttons?q="+tc.query, f.read, nil)
		requireCode(t, w, 200)
		out := decode[c7ButtonsResponse](t, w)
		if len(out.Suggested) != tc.count || len(out.Pinned) != 0 {
			t.Fatalf("account search %q: %+v", tc.query, out)
		}
	}
}

func TestC7ButtonSearchOlderFoods(t *testing.T) {
	h := newConsumerHarness(t)
	now := h.clk.Now()
	for _, f := range []struct {
		name string
		age  int
	}{{"Foodancient", 401}, {"Foodboundary", 400}, {"Foodold", 200}, {"Foodfresh", 0}} {
		h.clk.Add(now.Add(-time.Duration(f.age) * 24 * time.Hour).Sub(h.clk.Now()))
		c7SeedButton(t, h, f.name)
	}
	baseline := c7Request(t, h, "GET", "/fuel/buttons", "", 200).Body.String()
	for _, tc := range []struct {
		query string
		items []string
	}{
		{"", []string{"Foodfresh"}},
		{"?q=food", []string{"Foodfresh", "Foodold", "Foodboundary"}},
		{"?q=food&limit=1", []string{"Foodfresh"}},
		{"?q=foodold", []string{"Foodold"}},
		{"?q=foodancient", []string{}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			out := c7Buttons(t, h, tc.query)
			items := []string{}
			for _, b := range out.Suggested {
				items = append(items, b.Item)
				if b.Item == "Foodold" && (b.Score != 0 || b.LastUsedAt == nil || !b.LastUsedAt.Equal(now.Add(-200*24*time.Hour)) || b.PortionG == nil || *b.PortionG != 100) {
					t.Fatalf("old food fields: %+v", b)
				}
			}
			if !reflect.DeepEqual(items, tc.items) || out.Suggested == nil || len(out.Pinned) != 0 {
				t.Fatalf("search %q: %+v, want %v", tc.query, out, tc.items)
			}
		})
	}
	for _, query := range []string{"", "?q=", "?q=+"} {
		if got := c7Request(t, h, "GET", "/fuel/buttons"+query, "", 200).Body.String(); got != baseline {
			t.Fatalf("search changed the no-query answer: %s != %s", got, baseline)
		}
	}
}
