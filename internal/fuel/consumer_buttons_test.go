package fuel

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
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
			if p.PortionG != nil {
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
