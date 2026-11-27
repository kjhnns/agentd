package fuel

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

type c7ButtonsResponse struct {
	Pinned    []consumerButtonView        `json:"pinned"`
	Suggested []consumerButtonView        `json:"suggested"`
	Workouts  []consumerWorkoutButtonView `json:"workouts"`
}

func c7Buttons(t *testing.T, h *harness, query string) c7ButtonsResponse {
	t.Helper()
	return decode[c7ButtonsResponse](t, c7Request(t, h, "GET", "/fuel/buttons"+query, "", 200))
}
func TestC7ButtonRankingEffectiveUses(t *testing.T) {
	h := newConsumerHarness(t)
	now := h.clk.Now()
	fixtures := []struct {
		name                   string
		age                    int
		portion, kcal, protein float64
	}{
		{"Ancient food", 401, 100, 100, 10},
		{"Old soup", 399, 100, 100, 10},
		{"Stale bread", 61, 100, 200, 10},
		{"Skyr", 2, 250, 160, 27},
		{"Skyr", 1, 500, 320, 54},
		{"Pizza", 0, 400, 800, 30},
		{"Walnuts", 0, 30, 196, 5},
	}
	var logged []LogResponse
	for i, f := range fixtures {
		h.clk.Add(now.Add(-time.Duration(f.age) * 24 * time.Hour).Sub(h.clk.Now()))
		h.model.fn = func(ModelInput) string { return oneItem(f.name, f.portion, f.kcal, f.protein, false) }
		logged = append(logged, decode[LogResponse](t, h.logText(fmt.Sprintf("c7000001-%04d", i), f.name)))
	}
	localCheck(t, h.fix("c7000001-fix1", logged[5].Items[0].ItemID, map[string]any{"share": 0.5}))
	localCheck(t, h.mutate("undo", "c7000001-undo", logged[6].Items[0].ItemID, nil))
	// The old portion is available to a pin; a use beyond 400 days is not.
	for _, f := range fixtures[:2] {
		key := recentKey("food", f.name, &f.portion, nil)
		c7Request(t, h, "PUT", "/fuel/buttons/"+key, `{"pin_rank":0}`, 200)
	}
	out := c7Buttons(t, h, "")
	if len(out.Pinned) != 2 || len(out.Suggested) != 2 {
		t.Fatalf("ranked buttons: %+v", out)
	}
	for _, p := range out.Pinned {
		switch p.Item {
		case "Old soup":
			if p.PortionG == nil || *p.PortionG != 100 {
				t.Fatalf("old pin portion: %+v", p)
			}
		case "":
			if p.PortionG != nil || p.Kcal != nil || p.ProteinG != nil || p.LastUsedAt != nil || p.Scale != 1 || !p.Pinned {
				t.Fatalf("expired use leaked: %+v", p)
			}
		default:
			t.Fatalf("unexpected pin: %+v", p)
		}
	}
	skyr, pizza := out.Suggested[0], out.Suggested[1]
	wantScore := math.Pow(0.5, 2.0/21) + math.Pow(0.5, 1.0/21)
	if skyr.Item != "Skyr" || skyr.PortionG == nil || *skyr.PortionG != 500 || math.Abs(skyr.Score-wantScore) > 1e-9 {
		t.Fatalf("family score: %+v", skyr)
	}
	if pizza.Item != "Pizza" || pizza.PortionG == nil || *pizza.PortionG != 200 || pizza.Key != recentKey("food", "Pizza", f64(200), nil) {
		t.Fatalf("effective portion: %+v", pizza)
	}
	// Preferences on an older variant apply to the entire family.
	oldSkyrKey := recentKey("food", "Skyr", f64(250), nil)
	c7Request(t, h, "PUT", "/fuel/buttons/"+oldSkyrKey, `{"pin_rank":1,"label":"Breakfast","scale":0.5}`, 200)
	out = c7Buttons(t, h, "")
	var found bool
	for _, p := range out.Pinned {
		if p.Label == "Breakfast" {
			found = true
			if p.Item != "Skyr" || p.PortionG == nil || *p.PortionG != 250 {
				t.Fatalf("scaled family: %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("missing family preference")
	}
	c7Request(t, h, "PUT", "/fuel/buttons/"+oldSkyrKey, `{"hidden":true}`, 200)
	out = c7Buttons(t, h, "")
	for _, p := range append(out.Pinned, out.Suggested...) {
		if p.Item == "Skyr" {
			t.Fatal("hidden family returned")
		}
	}
	if got := h.day(""); len(got.Items) == 0 {
		t.Fatal("preferences changed logged data")
	}
}
func c7SeedButton(t *testing.T, h *harness, name string) string {
	t.Helper()
	h.model.fn = func(ModelInput) string { return oneItem(name, 100, 100, 10, false) }
	localCheck(t, h.logText("button-"+name, name))
	return recentKey("food", name, f64(100), nil)
}

func TestC7ButtonPreferencePatch(t *testing.T) {
	h := newConsumerHarness(t)
	key := c7SeedButton(t, h, "Rice")
	tests := []struct {
		body         string
		pin          any
		hidden       bool
		label, scale any
	}{
		{`{"pin_rank":2,"hidden":true,"label":"Name","scale":2}`, float64(2), true, "Name", float64(2)},
		{`{}`, float64(2), true, "Name", float64(2)},
		{`{"label":"Other"}`, float64(2), true, "Other", float64(2)},
		{`{"hidden":null}`, float64(2), false, "Other", float64(2)},
		{`{"pin_rank":null,"label":null,"scale":null}`, nil, false, nil, nil},
		{`{"pin_rank":0,"scale":0.01}`, float64(0), false, nil, float64(0.01)},
	}
	for _, tc := range tests {
		t.Run(tc.body, func(t *testing.T) {
			out := decode[map[string]any](t, c7Request(t, h, "PUT", "/fuel/buttons/"+key, tc.body, 200))
			if out["pin_rank"] != tc.pin || out["hidden"] != tc.hidden || out["label"] != tc.label || out["scale"] != tc.scale {
				t.Fatalf("patch: %v", out)
			}
		})
	}
	h.restart()
	h.svc.Stop()
	out := c7Buttons(t, h, "")
	if len(out.Pinned) != 1 || out.Pinned[0].Key != key {
		t.Fatalf("preferences after restart: %+v", out)
	}
}
func TestC7ButtonLimitsAndWorkouts(t *testing.T) {
	h := newConsumerHarness(t)
	empty := c7Buttons(t, h, "")
	if empty.Pinned == nil || empty.Suggested == nil || empty.Workouts == nil {
		t.Fatalf("null arrays: %+v", empty)
	}
	for i := 0; i < 41; i++ {
		h.clk.Add(3 * time.Minute)
		key := c7SeedButton(t, h, fmt.Sprintf("Food%c%c", 'a'+i/26, 'a'+i%26))
		c7Request(t, h, "PUT", "/fuel/buttons/"+key, fmt.Sprintf(`{"pin_rank":%d}`, i), 200)
	}
	for _, tc := range []struct {
		query string
		limit int
	}{{"", 12}, {"?limit=1", 1}, {"?limit=40", 40}} {
		t.Run(tc.query, func(t *testing.T) {
			out := c7Buttons(t, h, tc.query)
			if len(out.Pinned) != tc.limit {
				t.Fatalf("limit: %d", len(out.Pinned))
			}
			for i, p := range out.Pinned {
				if p.PinRank == nil || *p.PinRank != i {
					t.Fatalf("pin order: %+v", out)
				}
			}
		})
	}
	b := decode[consumerWorkoutButtonView](t, c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"Run","kcal":300,"minutes":30}`, 200))
	for _, tc := range []struct {
		body  string
		count int
		label string
	}{{`{}`, 1, "Run"}, {`{"label":"Morning run"}`, 1, "Morning run"}, {`{"hidden":true}`, 0, ""}, {`{"hidden":null,"label":null}`, 1, "Run"}} {
		t.Run(tc.body, func(t *testing.T) {
			c7Request(t, h, "PUT", "/fuel/buttons/workout:"+b.ID, tc.body, 200)
			out := c7Buttons(t, h, "")
			if len(out.Workouts) != tc.count || (tc.count > 0 && out.Workouts[0].Label != tc.label) {
				t.Fatalf("workout preferences: %+v", out)
			}
		})
	}
	c7Request(t, h, "DELETE", "/fuel/workout-buttons/"+b.ID, "", 200)
	if len(c7Buttons(t, h, "").Workouts) != 0 {
		t.Fatal("deleted button returned")
	}
}
func TestC7LeavesExistingResponsesUnchanged(t *testing.T) {
	h := newConsumerHarness(t)
	paths := []string{"/fuel/snapshot", "/fuel/recent", "/fuel/frequent", "/fuel/day"}
	before := map[string]any{}
	for _, path := range paths {
		var out any
		json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &out)
		before[path] = out
	}
	c7PutGoals(t, h, `{"schema":"fuel.goals/1","energy":{"mode":"fixed","baseline_kcal":3000}}`, nil, 200)
	c7Request(t, h, "POST", "/fuel/workouts", `{"client_id":"unchanged","label":"Run","kcal":300,"minutes":30}`, 200)
	c7Request(t, h, "POST", "/fuel/weights", `{"client_id":"unchanged","kg":90}`, 200)
	for _, path := range paths {
		for _, consumer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/consumer=%v", path, consumer), func(t *testing.T) {
				h.svc.o.Consumer = consumer
				defer func() { h.svc.o.Consumer = true }()
				var after any
				json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &after)
				if consumer && (path == "/fuel/snapshot" || path == "/fuel/day") {
					snapshot := after.(map[string]any)
					if path == "/fuel/day" {
						snapshot = snapshot["snapshot"].(map[string]any)
					}
					if snapshot["energy"].(map[string]any)["target"] != float64(3000) {
						t.Fatal("consumer goals missing", snapshot["energy"])
					}
					// Consumer snapshots now project goals; other route fields stay unchanged.
					if path == "/fuel/snapshot" {
						return
					}
					after.(map[string]any)["snapshot"] = before[path].(map[string]any)["snapshot"]
				}
				if !reflect.DeepEqual(before[path], after) {
					t.Fatalf("existing response changed: %v vs %v", before[path], after)
				}
			})
		}
	}
}

func TestC7WorkoutButtonPins(t *testing.T) {
	h := newConsumerHarness(t)
	first := decode[consumerWorkoutButtonView](t, c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"First","kcal":1,"minutes":1}`, 200))
	h.clk.Add(time.Second)
	second := decode[consumerWorkoutButtonView](t, c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"Second","kcal":1,"minutes":1}`, 200))
	for _, tc := range []struct{ body, firstID string }{{`{"pin_rank":0}`, second.ID}, {`{"pin_rank":null}`, first.ID}} {
		t.Run(tc.body, func(t *testing.T) {
			c7Request(t, h, "PUT", "/fuel/buttons/workout:"+second.ID, tc.body, 200)
			out := c7Buttons(t, h, "")
			if len(out.Workouts) != 2 || out.Workouts[0].ID != tc.firstID {
				t.Fatalf("workout pin order: %+v", out)
			}
		})
	}
}

func TestC7ButtonOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		age                                       int
		undo, existing, workout, deleted, foreign bool
		want                                      int
	}{
		{name: "unknown", want: 422},
		{name: "other account", foreign: true, want: 422},
		{name: "current item", age: 1, want: 200},
		{name: "outside score window", age: 61, want: 200},
		{name: "outside listing window", age: 500, want: 200},
		{name: "undone item", age: 1, undo: true, want: 200},
		{name: "existing preference ages out", age: 1, existing: true, want: 200},
		{name: "workout", workout: true, want: 200},
		{name: "deleted workout", workout: true, deleted: true, want: 422},
		{name: "existing deleted workout preference", workout: true, existing: true, deleted: true, want: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			key := "ffffffffffffffff"
			if tc.age > 0 || tc.foreign {
				owner := h
				if tc.foreign {
					owner = newConsumerHarness(t)
				}
				now := owner.clk.Now()
				owner.clk.Add(-time.Duration(tc.age) * 24 * time.Hour)
				key = c7SeedButton(t, owner, "Rice")
				if tc.undo {
					items := owner.day("").Items
					localCheck(t, owner.mutate("undo", "undo-button", items[0]["item_id"].(string), nil))
				}
				owner.clk.Add(now.Sub(owner.clk.Now()))
			}
			var id string
			if tc.workout {
				b := decode[consumerWorkoutButtonView](t, c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"Run","kcal":1,"minutes":1}`, 200))
				id, key = b.ID, "workout:"+b.ID
			}
			if tc.existing {
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, `{"pin_rank":0}`, 200)
			}
			if tc.deleted {
				c7Request(t, h, "DELETE", "/fuel/workout-buttons/"+id, "", 200)
			}
			if tc.existing {
				h.clk.Add(501 * 24 * time.Hour)
			}
			c7Request(t, h, "PUT", "/fuel/buttons/"+key, `{"label":"Saved","pin_rank":0}`, tc.want)
			if tc.existing && !tc.workout {
				out := c7Buttons(t, h, "")
				if len(out.Pinned) != 1 || out.Pinned[0].Key != key {
					t.Fatalf("expired preference lost: %+v", out)
				}
			}
		})
	}
}

func c7SeedButtonItem(t *testing.T, h *harness, id string, at time.Time, portion, volume *float64, macros Macros) Item {
	t.Helper()
	targets, err := h.svc.loadTargets()
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{ID: "en_" + id, ClientID: "seed-" + id, Date: at.In(targets.loc).Format("2006-01-02"), EatenAt: at, CreatedAt: at, Intent: "log", ItemIDs: []string{id}, PhotoIDs: []string{}}
	it := Item{ID: id, EntryID: entry.ID, Date: entry.Date, Name: "Oats", PortionG: portion, Basis: "stated", EatenAt: at, Kind: "food", Orig: macros,
		ItemMetrics: ItemMetrics{SugarG: f64(2), Custom: map[string]*float64{"x_nuts_g": f64(3)}}}
	if volume != nil {
		it.Kind = "drink"
		it.Orig.VolumeML = tenthFromPtr(volume)
	}
	op := Op{ID: "op_" + id, Kind: "original", EntryID: entry.ID, ItemID: id, RowItemID: id, Date: entry.Date, Data: originalRowData(it, "op_"+id, ""), Macros: it.Orig, CreatedAt: at, State: OpPending}
	if err := h.svc.journal.AppendCtx(context.Background(), journalRec{T: "txn", Entry: &entry, Items: []Item{it}, Ops: []Op{op}}); err != nil {
		t.Fatal(err)
	}
	return it
}

func c7ButtonMacros() Macros {
	return Macros{Kcal: known(1575), Protein: known(275), Carbs: known(100), NetCarbs: known(90), Fat: known(20), SatFat: known(10), Fiber: known(10)}
}

func TestC7ButtonFieldsAndNewestUse(t *testing.T) {
	for _, tc := range []struct {
		name, preference, mutation string
		drink, unknown             bool
		kcal, protein, portion     *float64
		scale                      float64
	}{
		{name: "plain", kcal: f64(157.5), protein: f64(27.5), portion: f64(200), scale: 1},
		{name: "drink", drink: true, kcal: f64(157.5), protein: f64(27.5), scale: 1},
		{name: "scaled", preference: `{"scale":0.5}`, kcal: f64(78.8), protein: f64(13.8), portion: f64(100), scale: .5},
		{name: "renamed", preference: `{"label":"Breakfast","pin_rank":2}`, kcal: f64(157.5), protein: f64(27.5), portion: f64(200), scale: 1},
		{name: "corrected", mutation: "fix", kcal: f64(78.8), protein: f64(13.8), portion: f64(100), scale: 1},
		{name: "removed newest", mutation: "undo", kcal: f64(80), protein: f64(8), portion: f64(50), scale: 1},
		{name: "unknown", unknown: true, portion: f64(200), scale: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			at := h.clk.Now()
			old := c7ButtonMacros()
			old.Kcal, old.Protein = known(800), known(80)
			c7SeedButtonItem(t, h, "it_older", at.Add(-time.Hour), f64(50), nil, old)
			macros := c7ButtonMacros()
			if tc.unknown {
				macros.Kcal, macros.Protein = tenth{}, tenth{}
			}
			portion, volume := f64(200), (*float64)(nil)
			if tc.drink {
				portion, volume = nil, f64(250)
			}
			it := c7SeedButtonItem(t, h, "it_newer", at, portion, volume, macros)
			if tc.mutation == "fix" {
				localCheck(t, h.fix("button-fix-test", it.ID, map[string]any{"share": .5}))
			} else if tc.mutation == "undo" {
				localCheck(t, h.mutate("undo", "button-undo-test", it.ID, nil))
			}
			out := c7Buttons(t, h, "")
			if len(out.Suggested) != 1 {
				t.Fatalf("slots: %+v", out)
			}
			key := out.Suggested[0].Key
			if tc.preference != "" {
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, tc.preference, 200)
				out = c7Buttons(t, h, "")
			}
			b := append(out.Pinned, out.Suggested...)[0]
			if !reflect.DeepEqual(b.Kcal, tc.kcal) || !reflect.DeepEqual(b.ProteinG, tc.protein) || !reflect.DeepEqual(b.PortionG, tc.portion) || b.Scale != tc.scale {
				t.Fatalf("fields: %+v", b)
			}
			wantAt := at
			if tc.mutation == "undo" {
				wantAt = at.Add(-time.Hour)
			}
			if b.Item != "Oats" || b.LastUsedAt == nil || !b.LastUsedAt.Equal(wantAt) || b.Key != key {
				t.Fatalf("identity: %+v", b)
			}
			if tc.name == "renamed" {
				if b.Label != "Breakfast" || !b.Pinned || b.PinRank == nil || *b.PinRank != 2 {
					t.Fatalf("preference: %+v", b)
				}
			} else if b.Label != b.Item || b.Pinned || b.PinRank != nil {
				t.Fatalf("default preference: %+v", b)
			}
			if tc.drink && (b.Kind != "drink" || b.VolumeML == nil || *b.VolumeML != 250) {
				t.Fatalf("drink: %+v", b)
			}
			if tc.unknown {
				raw := c7Request(t, h, "GET", "/fuel/buttons", "", 200).Body.String()
				for _, field := range []string{`"kcal":null`, `"protein_g":null`, `"volume_ml":null`, `"pin_rank":null`} {
					if !strings.Contains(raw, field) {
						t.Fatalf("missing %s in %s", field, raw)
					}
				}
			}
		})
	}
}

func TestC7ButtonLogEqualsRepeat(t *testing.T) {
	for _, tc := range []struct {
		name             string
		scale            float64
		drink, corrected bool
	}{
		{"food", 1, false, false}, {"drink", 1, true, false}, {"scaled", .5, false, false}, {"corrected", 1.5, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses []LogResponse
			var rows []map[string]any
			var entries []Entry
			var feeds [][]FeedItem
			for _, tap := range []bool{false, true} {
				h := newConsumerHarness(t)
				portion, volume := f64(200), (*float64)(nil)
				if tc.drink {
					portion, volume = nil, f64(250)
				}
				it := c7SeedButtonItem(t, h, "it_source", h.clk.Now(), portion, volume, c7ButtonMacros())
				if tc.corrected {
					localCheck(t, h.fix("button-source-fix", it.ID, map[string]any{"share": .5}))
				}
				key := c7Buttons(t, h, "").Suggested[0].Key
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, fmt.Sprintf(`{"scale":%g,"label":"Display only"}`, tc.scale), 200)
				h.clk.Add(time.Minute)
				calls := h.model.calls
				var resp LogResponse
				if tap {
					resp = decode[LogResponse](t, c7Request(t, h, "POST", "/fuel/buttons/"+key+"/log", `{"client_id":"button-compare"}`, 200))
				} else {
					resp = decode[LogResponse](t, h.relog("button-compare", key, &tc.scale))
				}
				if h.model.calls != calls {
					t.Fatal("repeat called the model")
				}
				if resp.Intent != "log" || resp.Status != StatusDone || len(resp.Items) != 1 || resp.Items[0].PortionBasis != "repeat" {
					t.Fatalf("response: %+v", resp)
				}
				ops := h.svc.journal.ItemOps(resp.Items[0].ItemID)
				if len(ops) != 1 {
					t.Fatalf("operations: %+v", ops)
				}
				row := ops[0].Data
				for _, k := range []string{"item_id", "entry_id", "op_id"} {
					delete(row, k)
				}
				rows = append(rows, row)
				entry, _ := h.svc.journal.Entry(resp.EntryID)
				entry.ID, entry.ReqHash, entry.ItemIDs = "", "", nil
				entries = append(entries, entry)
				feed, _ := h.svc.feed.Page(0, 100)
				for i := range feed {
					feed[i].EntryID, feed[i].Key = nil, ""
				}
				feeds = append(feeds, feed)
				resp.EntryID, resp.LatencyMs = "", nil
				resp.Items[0].ItemID, resp.Items[0].EntryID, resp.Items[0].ValueID = "", "", nil
				responses = append(responses, resp)
				day := h.day("")
				want := 157.5
				if tc.corrected {
					want = 78.8
				}
				want += resp.Items[0].Kcal.float()
				for _, m := range day.Snapshot.Macros {
					if m.Key == "kcal" && math.Abs(m.Consumed-want) > .00001 {
						t.Fatalf("day kcal %v want %v", m.Consumed, want)
					}
				}
			}
			for name, pair := range map[string][2]any{"response": {responses[0], responses[1]}, "row": {rows[0], rows[1]}, "journal": {entries[0], entries[1]}, "feed": {feeds[0], feeds[1]}} {
				if !reflect.DeepEqual(pair[0], pair[1]) {
					a, _ := json.Marshal(pair[0])
					b, _ := json.Marshal(pair[1])
					t.Fatalf("%s differs:\n%s\n%s", name, a, b)
				}
			}
		})
	}
}

func TestC7ButtonLogWindowAndVisibility(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		age                    time.Duration
		pref                   string
		missing, unknownMacros bool
		status                 int
	}{
		{name: "current", status: 200},
		{name: "arbitrary stored scale", pref: `{"scale":1.25}`, status: 200},
		{name: "hidden", pref: `{"hidden":true}`, status: 404},
		{name: "unknown", missing: true, status: 404},
		{name: "old unpinned", age: 61 * 24 * time.Hour, status: 404},
		{name: "old pinned", age: 61 * 24 * time.Hour, pref: `{"pin_rank":0}`, status: 200},
		{name: "400 day boundary", age: 400 * 24 * time.Hour, pref: `{"pin_rank":0}`, status: 200},
		{name: "past 400 days", age: 400*24*time.Hour + time.Second, pref: `{"pin_rank":0}`, status: 404},
		{name: "unknown required macros", unknownMacros: true, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			macros := c7ButtonMacros()
			if tc.unknownMacros {
				macros.Kcal = tenth{}
			}
			c7SeedButtonItem(t, h, "it_source", h.clk.Now().Add(-tc.age), f64(200), nil, macros)
			key := recentKey("food", "Oats", f64(200), nil)
			if tc.pref != "" {
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, tc.pref, 200)
			}
			if tc.missing {
				key = "missing-key"
			}
			before := localStats(t, h)
			w := c7Request(t, h, "POST", "/fuel/buttons/"+key+"/log", `{"client_id":"button-window"}`, tc.status)
			if tc.status != 200 {
				if after := localStats(t, h); after.Pending != before.Pending {
					t.Fatal("refused tap wrote rows")
				}
				return
			}
			resp := decode[LogResponse](t, w)
			want := 157.5
			if tc.name == "arbitrary stored scale" {
				want = 196.9
			}
			if resp.Items[0].Kcal.float() != want {
				t.Fatalf("kcal: %+v", resp.Items[0])
			}
		})
	}
}

func TestC7ButtonLogReplay(t *testing.T) {
	for _, change := range []string{"same request", "preference changed", "hidden", "removed", "restart", "local time aged"} {
		t.Run(change, func(t *testing.T) {
			h := newConsumerHarness(t)
			c7SeedButtonItem(t, h, "it_source", h.clk.Now(), f64(200), nil, c7ButtonMacros())
			key := c7Buttons(t, h, "").Suggested[0].Key
			body := fmt.Sprintf(`{"client_id":"button-replay","local_time":%q}`, h.clk.Now().Format(time.RFC3339))
			path := "/fuel/buttons/" + key + "/log"
			first := c7Request(t, h, "POST", path, body, 200)
			switch change {
			case "preference changed":
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, `{"scale":2}`, 200)
			case "hidden":
				c7Request(t, h, "PUT", "/fuel/buttons/"+key, `{"hidden":true}`, 200)
			case "removed":
				localCheck(t, h.mutate("undo", "button-remove-source", "it_source", nil))
			case "restart":
				h.restart()
				h.svc.Stop()
			case "local time aged":
				h.clk.Add(49 * time.Hour)
			}
			before := localStats(t, h)
			replay := c7Request(t, h, "POST", path, body, 200)
			if first.Body.String() != replay.Body.String() {
				t.Fatalf("replay differs:\n%s\n%s", first.Body, replay.Body)
			}
			if after := localStats(t, h); after.Pending != before.Pending {
				t.Fatal("replay wrote rows")
			}
			c7Request(t, h, "POST", "/fuel/buttons/missing/log", body, 409)
			c7Request(t, h, "POST", path, `{"client_id":"button-replay","local_time":"2026-10-01T09:00:00Z"}`, 409)
		})
	}
}

func TestC7ButtonLogLocalTime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  time.Duration
		literal string
		status  int
	}{
		{name: "default", status: 200},
		{name: "yesterday", offset: -24 * time.Hour, status: 200},
		{name: "48 hours", offset: -48 * time.Hour, status: 200},
		{name: "too old", offset: -48*time.Hour - time.Second, status: 400},
		{name: "five minutes", offset: 5 * time.Minute, status: 200},
		{name: "too future", offset: 5*time.Minute + time.Second, status: 400},
		{name: "bad format", literal: "yesterday", status: 400},
		{name: "no zone", literal: "2026-10-01T10:00:00", status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsumerHarness(t)
			c7SeedButtonItem(t, h, "it_source", h.clk.Now(), f64(200), nil, c7ButtonMacros())
			key := c7Buttons(t, h, "").Suggested[0].Key
			at := h.clk.Now().Add(tc.offset)
			local := tc.literal
			if tc.name != "default" && local == "" {
				local = at.Format(time.RFC3339)
			}
			body, _ := json.Marshal(map[string]string{"client_id": "button-time-test", "local_time": local})
			w := c7Request(t, h, "POST", "/fuel/buttons/"+key+"/log", string(body), tc.status)
			if tc.status == 200 {
				resp := decode[LogResponse](t, w)
				targets, _ := h.svc.loadTargets()
				if resp.Snapshot.Date != at.In(targets.loc).Format("2006-01-02") {
					t.Fatalf("date: %+v", resp)
				}
				day := h.day("?date=" + resp.Snapshot.Date)
				for _, m := range day.Snapshot.Macros {
					want := 157.5
					if resp.Snapshot.Date == h.clk.Now().In(targets.loc).Format("2006-01-02") {
						want *= 2
					}
					if m.Key == "kcal" && m.Consumed != want {
						t.Fatalf("day kcal %v want %v", m.Consumed, want)
					}
				}
			}
		})
	}
}

func TestC7ButtonLogNoTurnQuota(t *testing.T) {
	for _, token := range []string{"full", "read"} {
		t.Run(token, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
			f.h.cfg.QuotaTurnsDay = 1
			requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "button-quota-seed", "text": "food"}), 200)
			buttons := decode[c7ButtonsResponse](t, f.do("GET", "/fuel/buttons", f.bt, nil))
			if len(buttons.Suggested) == 0 {
				t.Fatal("no buttons")
			}
			day := time.Now().UTC().Format("2006-01-02")
			before, err := f.store.GetUsage(context.Background(), f.b.ID, day)
			if err != nil {
				t.Fatal(err)
			}
			credential, status := f.bt, 200
			if token == "read" {
				credential, status = f.read, 403
			}
			for i := 0; i < 2; i++ {
				requireCode(t, f.do("POST", "/fuel/buttons/"+buttons.Suggested[0].Key+"/log", credential, map[string]string{"client_id": "button-quota-tap"}), status)
			}
			after, err := f.store.GetUsage(context.Background(), f.b.ID, day)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("usage changed: %+v %+v %v", before, after, err)
			}
		})
	}
}

func TestC7ButtonLogProtocolDate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, tc := range []struct{ name, tz, local, want string }{
			{"client offset", "", "2026-10-02T00:00:00+14:00", "2026-10-02"},
			{"phone before goals zone", "Europe/Zurich", "2026-10-02T00:00:00+14:00", "2026-10-02"},
			{"goals fallback", "Europe/Zurich", "", "2026-10-01"},
			{"saved offset", "", "", "2026-10-02"},
		} {
			t.Run(fmt.Sprintf("%s/protocol=%v", tc.name, enabled), func(t *testing.T) {
				f := newAccountFixture(t, func(o *Options) { o.Consumer = true })
				requireCode(t, f.do("POST", "/fuel/log", f.bt, map[string]string{"client_id": "button-date-seed", "text": "food"}), 200)
				buttons := decode[c7ButtonsResponse](t, f.do("GET", "/fuel/buttons", f.bt, nil))
				svc, release := f.service(t, f.b.ID)
				defer release()
				svc.o.Now = func() time.Time { return time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC) }
				svc.o.TurnProtocolEnabled = enabled
				if tc.name == "saved offset" {
					f.ownerWrite(t, svc, func() error { return svc.local.db.SetLocalMeta(context.Background(), "protocol.utc_offset", "50400") })
				}
				if tc.tz != "" {
					requireCode(t, f.do("PUT", "/fuel/goals", f.bt, map[string]any{"base_revision": nil, "goals": map[string]string{"schema": "fuel.goals/1", "tz": tc.tz}}), 200)
				}
				resp := decode[LogResponse](t, f.do("POST", "/fuel/buttons/"+buttons.Suggested[0].Key+"/log", f.bt, map[string]string{"client_id": "button-date-tap", "local_time": tc.local}))
				entry, ok := svc.journal.Entry(resp.EntryID)
				if !ok || entry.Date != tc.want {
					t.Fatalf("entry date %q, want %q", entry.Date, tc.want)
				}
				today, err := svc.accountToday(context.Background())
				if err != nil || today != tc.want {
					t.Fatalf("shared calendar %s: %v", today, err)
				}
				if tc.local != "" {
					offset, err := svc.local.db.LocalMeta(context.Background(), "protocol.utc_offset")
					if err != nil || offset != "50400" {
						t.Fatalf("offset %s: %v", offset, err)
					}
				}
			})
		}
	}
}

func TestC7ButtonLogValidation(t *testing.T) {
	h := newConsumerHarness(t)
	for _, body := range []string{
		`{}`, `null`, `[]`, `{"client_id":"short"}`, `{"client_id":42}`,
		`{"client_id":"button-test","text":"food"}`, `{"client_id":"button-test","scale":2}`,
		`{"client_id":"button-test","local_time":42}`, `{"client_id":"button-test"} {}`,
	} {
		t.Run(body, func(t *testing.T) {
			c7Request(t, h, "POST", "/fuel/buttons/missing/log", body, 400)
		})
	}
}

func TestC7ButtonLogRequiredMacros(t *testing.T) {
	for _, metric := range []string{"kcal", "protein_g", "carbs_g", "fat_g", "sat_fat_g", "fiber_g"} {
		t.Run(metric, func(t *testing.T) {
			h := newConsumerHarness(t)
			macros := c7ButtonMacros()
			for i, k := range AllKeys {
				if k == metric {
					*macros.fields()[i] = tenth{}
				}
			}
			c7SeedButtonItem(t, h, "it_source", h.clk.Now(), f64(200), nil, macros)
			status := 400
			if metric == "fiber_g" {
				status = 200
			}
			key := recentKey("food", "Oats", f64(200), nil)
			c7Request(t, h, "POST", "/fuel/buttons/"+key+"/log", `{"client_id":"button-macros"}`, status)
		})
	}
}
