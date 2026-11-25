package fuel

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestC7EntryLifecycle(t *testing.T) {
	for _, kind := range []string{"workouts", "weights"} {
		t.Run(kind, func(t *testing.T) {
			h := newConsumerHarness(t)
			body := func(cid, sourceID string, value int) string {
				pair := ""
				if sourceID != "" {
					pair = fmt.Sprintf(`,"source":"import","source_id":%q`, sourceID)
				}
				if kind == "workouts" {
					return fmt.Sprintf(`{"client_id":%q,"label":"Run","kcal":%d,"minutes":30%s}`, cid, value, pair)
				}
				return fmt.Sprintf(`{"client_id":%q,"kg":%d%s}`, cid, value, pair)
			}
			path := "/fuel/" + kind
			var first map[string]any
			json.Unmarshal(c7Request(t, h, "POST", path, body("one", "", 80), 200).Body.Bytes(), &first)
			for _, phase := range []string{"retry", "restart"} {
				t.Run(phase, func(t *testing.T) {
					if phase == "restart" {
						h.restart()
						h.svc.Stop()
					}
					var replay map[string]any
					json.Unmarshal(c7Request(t, h, "POST", path, body("one", "", 80), 200).Body.Bytes(), &replay)
					if replay["id"] != first["id"] || replay["created_at"] != first["created_at"] {
						t.Fatalf("replay changed identity: %v vs %v", first, replay)
					}
					var listed map[string][]json.RawMessage
					json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &listed)
					if len(listed[kind]) != 1 {
						t.Fatalf("duplicate rows: %v", listed)
					}
				})
			}
			var imported, updated map[string]any
			json.Unmarshal(c7Request(t, h, "POST", path, body("two", "external", 81), 200).Body.Bytes(), &imported)
			json.Unmarshal(c7Request(t, h, "POST", path, body("three", "external", 82), 200).Body.Bytes(), &updated)
			if imported["id"] != updated["id"] {
				t.Fatalf("source pair added a row: %v vs %v", imported, updated)
			}
			number := "kg"
			if kind == "workouts" {
				number = "kcal"
			}
			if updated[number] != float64(82) {
				t.Fatalf("source pair did not update: %v", updated)
			}
			c7Request(t, h, "POST", path, body("one", "different", 80), 409)
			c7Request(t, h, "POST", path, body("one", "", 81), 409)
			h.clk.Add(24 * time.Hour)
			var late map[string]any
			json.Unmarshal(c7Request(t, h, "POST", path, body("one", "", 80), 200).Body.Bytes(), &late)
			if late["date"] != first["date"] {
				t.Fatalf("retry moved date: %v", late)
			}
			h.clk.Add(-24 * time.Hour)
			var oldImport map[string]any
			json.Unmarshal(c7Request(t, h, "POST", path, body("two", "external", 81), 200).Body.Bytes(), &oldImport)
			if oldImport[number] != float64(81) {
				t.Fatalf("retry lost original response: %v", oldImport)
			}
			var current map[string][]map[string]any
			json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &current)
			for _, entry := range current[kind] {
				if entry["id"] == imported["id"] && entry[number] != float64(82) {
					t.Fatalf("retry overwrote newer source update: %v", entry)
				}
			}
			for _, row := range []map[string]any{first, imported} {
				for i := 0; i < 2; i++ {
					c7Request(t, h, "DELETE", path+"/"+row["id"].(string), "", 200)
				}
			}
			// Repeated writes cannot revive tombstones.
			c7Request(t, h, "POST", path, body("one", "", 80), 200)
			var listed map[string][]json.RawMessage
			json.Unmarshal(c7Request(t, h, "GET", path, "", 200).Body.Bytes(), &listed)
			if len(listed[kind]) != 0 {
				t.Fatalf("deleted rows returned: %v", listed)
			}
		})
	}
}

func TestC7ConcurrentEntryRetries(t *testing.T) {
	for _, tc := range []struct{ path, body string }{{"/fuel/workouts", `{"client_id":"retry","label":"Run","kcal":1,"minutes":1}`}, {"/fuel/weights", `{"client_id":"retry","kg":80}`}} {
		t.Run(tc.path, func(t *testing.T) {
			h := newConsumerHarness(t)
			var wg sync.WaitGroup
			results := make(chan int, 6)
			for i := 0; i < 6; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results <- h.do("POST", tc.path, strings.NewReader(tc.body), "application/json").Code
				}()
			}
			wg.Wait()
			close(results)
			for code := range results {
				if code != 200 {
					t.Fatalf("retry status %d", code)
				}
			}
			var listed map[string][]json.RawMessage
			json.Unmarshal(c7Request(t, h, "GET", tc.path, "", 200).Body.Bytes(), &listed)
			for _, rows := range listed {
				if len(rows) != 1 {
					t.Fatalf("duplicate entries: %s", rows)
				}
			}
		})
	}
}
func TestC7WorkoutButtons(t *testing.T) {
	h := newConsumerHarness(t)
	button := decode[consumerWorkoutButtonView](t, c7Request(t, h, "POST", "/fuel/workout-buttons", `{"label":"Run","kcal":300,"minutes":30}`, 200))
	workout := decode[consumerWorkoutView](t, c7Request(t, h, "POST", "/fuel/workouts", fmt.Sprintf(`{"client_id":"tap","button_id":%q}`, button.ID), 200))
	if workout.ButtonID == nil || *workout.ButtonID != button.ID || workout.Label != "Run" || workout.Kcal != 300 || workout.Minutes != 30 || workout.Source != "button" {
		t.Fatalf("button defaults: %+v", workout)
	}
	c7Request(t, h, "DELETE", "/fuel/workout-buttons/"+button.ID, "", 200)
	c7Request(t, h, "POST", "/fuel/workouts", fmt.Sprintf(`{"client_id":"tap","button_id":%q}`, button.ID), 200)
	c7Request(t, h, "POST", "/fuel/workouts", fmt.Sprintf(`{"client_id":"new-tap","button_id":%q}`, button.ID), 404)
	rows := decode[struct {
		Workouts []consumerWorkoutView `json:"workouts"`
	}](t, c7Request(t, h, "GET", "/fuel/workouts", "", 200))
	if len(rows.Workouts) != 1 {
		t.Fatal("button deletion removed workout")
	}
}
func TestC7AccountDatesAndWeightWindow(t *testing.T) {
	h := newConsumerHarness(t)
	c7PutGoals(t, h, `{"schema":"fuel.goals/1","tz":"Pacific/Kiritimati"}`, nil, 200)
	// The fixture's UTC clock is October 1 at 10:00, already October 2 here.
	for _, tc := range []struct{ path, body string }{{"/fuel/workouts", `{"client_id":"zone","label":"Run","kcal":0,"minutes":0}`}, {"/fuel/weights", `{"client_id":"zone","kg":80}`}} {
		t.Run(tc.path, func(t *testing.T) {
			var out map[string]any
			json.Unmarshal(c7Request(t, h, "POST", tc.path, tc.body, 200).Body.Bytes(), &out)
			if out["date"] != "2026-10-02" {
				t.Fatalf("account date: %v", out)
			}
		})
	}
	for _, age := range []int{29, 30, 399, 400} {
		date := dateAdd("2026-10-02", -age)
		c7Request(t, h, "POST", "/fuel/weights", fmt.Sprintf(`{"client_id":"age%d","date":%q,"kg":80}`, age, date), 200)
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"", 2}, {"?days=1", 1}, {"?days=30", 2}, {"?days=400", 4}} {
		t.Run(tc.query, func(t *testing.T) {
			out := decode[struct {
				Weights []consumerWeightView `json:"weights"`
			}](t, c7Request(t, h, "GET", "/fuel/weights"+tc.query, "", 200))
			if len(out.Weights) != tc.count {
				t.Fatalf("window: %+v", out)
			}
		})
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"", 1}, {"?date=2026-10-01", 0}, {"?date=2026-10-02", 1}} {
		out := decode[struct {
			Workouts []consumerWorkoutView `json:"workouts"`
		}](t, c7Request(t, h, "GET", "/fuel/workouts"+tc.query, "", 200))
		if len(out.Workouts) != tc.count {
			t.Fatalf("date filter %s: %+v", tc.query, out)
		}
	}
	h.clk.Add(time.Second)
}

func c7SQL(t *testing.T, h *harness, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", h.svc.o.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func TestC7EntryCrashSequences(t *testing.T) {
	for _, kind := range []string{"workouts", "weights"} {
		for _, boundary := range []string{"before receipt", "after commit"} {
			for _, sequence := range []string{"midnight", "source updated by Y"} {
				t.Run(kind+"/"+boundary+"/"+sequence, func(t *testing.T) {
					h := newConsumerHarness(t)
					loc := time.UTC
					targets, _ := h.svc.loadTargets()
					if targets != nil {
						loc = targets.loc
					}
					midnight, err := time.ParseInLocation("2006-01-02 15:04", h.svc.today()+" 23:59", loc)
					if err != nil {
						t.Fatal(err)
					}
					h.clk.Add(midnight.Sub(h.clk.Now()))
					before := h.svc.today()
					path := "/fuel/" + kind
					body := func(id string, value int) string {
						if kind == "weights" {
							return fmt.Sprintf(`{"client_id":%q,"kg":%d,"source":"import","source_id":"pair"}`, id, value)
						}
						return fmt.Sprintf(`{"client_id":%q,"label":"Run","kcal":%d,"minutes":30,"source":"import","source_id":"pair"}`, id, value)
					}
					status := 200
					if boundary == "before receipt" {
						c7SQL(t, h, `CREATE TRIGGER fail_receipt BEFORE INSERT ON store_metadata WHEN NEW.key LIKE 'consumer.receipt/%' BEGIN SELECT RAISE(ABORT,'injected receipt failure'); END`)
						status = 503
					}
					first := c7Request(t, h, "POST", path, body("X", 80), status).Body.String()
					h.restart()
					h.svc.Stop()
					if boundary == "before receipt" {
						c7SQL(t, h, `DROP TRIGGER fail_receipt`)
						listed := decode[map[string][]json.RawMessage](t, c7Request(t, h, "GET", path, "", 200))
						if len(listed[kind]) != 0 {
							t.Fatalf("row survived failed receipt: %s", listed[kind])
						}
					}
					if sequence == "source updated by Y" {
						// X must have either no effect or a durable receipt before Y can commit.
						if boundary == "before receipt" {
							first = c7Request(t, h, "POST", path, body("X", 80), 200).Body.String()
						}
						c7Request(t, h, "POST", path, body("Y", 82), 200)
					} else {
						h.clk.Add(2 * time.Minute)
						if h.svc.today() == before {
							t.Fatal("fixture did not cross midnight")
						}
					}
					replay := c7Request(t, h, "POST", path, body("X", 80), 200)
					if boundary == "after commit" || sequence == "source updated by Y" {
						if replay.Body.String() != first {
							t.Fatalf("receipt changed: %s versus %s", replay.Body, first)
						}
					} else {
						row := decode[map[string]any](t, replay)
						if row["date"] != h.svc.today() {
							t.Fatalf("uncommitted retry date: %v", row)
						}
					}
					query := "?days=2"
					field := "kg"
					if kind == "workouts" {
						query = "?date=" + before
						field = "kcal"
					}
					if kind == "workouts" && boundary == "before receipt" && sequence == "midnight" {
						query = "?date=" + h.svc.today()
					}
					listed := decode[map[string][]map[string]any](t, c7Request(t, h, "GET", path+query, "", 200))
					want := float64(80)
					if sequence == "source updated by Y" {
						want = 82
					}
					if len(listed[kind]) != 1 || listed[kind][0][field] != want {
						t.Fatalf("retry changed source row: %v", listed)
					}
				})
			}
		}
	}
}
