package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func openConsumerTest(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fuel.sqlite")
	s, err := Open(path, WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, WithConsumerSchema())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func consumerPtr[T any](v T) *T { return &v }

func TestConsumerMigration(t *testing.T) {
	for _, version := range []int{0, 6, 7} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fuel.sqlite")
			if version > 0 {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				for _, migration := range migrations[:version] {
					if _, err := db.Exec(migration); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO store_metadata(key,value) VALUES('sentinel','unchanged')`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO spreads(id,created_at,body) VALUES('old','2026-11-25','{"old":true}')`); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				s, err := Open(path, WithConsumerSchema())
				if err != nil {
					t.Fatal(err)
				}
				var got int
				if err := s.db.QueryRow("PRAGMA user_version").Scan(&got); err != nil || got != len(migrations) {
					t.Fatalf("version=%d err=%v", got, err)
				}
				for _, table := range []string{"buttons", "workout_buttons", "workouts", "weights"} {
					if n := count(t, s, table); n != 0 {
						t.Errorf("%s count=%d", table, n)
					}
				}
				if version > 0 {
					var value string
					if err := s.db.QueryRow(`SELECT value FROM store_metadata WHERE key='sentinel'`).Scan(&value); err != nil || value != "unchanged" {
						t.Fatalf("sentinel=%q %v", value, err)
					}
					if err := s.db.QueryRow(`SELECT body FROM spreads WHERE id='old'`).Scan(&value); err != nil || value != `{"old":true}` {
						t.Fatalf("spread=%q %v", value, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Run the same identity and tombstone cases against both source-keyed tables.
func TestConsumerSourceIdentity(t *testing.T) {
	ctx := context.Background()
	for _, table := range []string{"workouts", "weights"} {
		t.Run(table, func(t *testing.T) {
			for _, tt := range []struct {
				name         string
				sourceID     *string
				secondSource string
				secondID     string
				wantCount    int
				conflict     bool
			}{
				{"source replay", consumerPtr("remote"), "import", "new", 1, false},
				{"empty source id is not null", consumerPtr(""), "import", "new", 1, false},
				{"null source ids are independent", nil, "import", "new", 2, false},
				{"different sources", consumerPtr("remote"), "api", "new", 2, false},
				{"same row id", nil, "import", "first", 1, false},
				{"id cannot change source", consumerPtr("remote"), "api", "first", 1, true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s := openConsumerTest(t)
					upsert := func(id, source string, sourceID *string, value float64) (string, time.Time, *time.Time, error) {
						if table == "workouts" {
							w, err := s.UpsertWorkout(ctx, Workout{ID: id, RecordDate: "2026-11-25", Label: "Run", Kcal: value, Minutes: 30, Source: source, SourceID: sourceID, ButtonID: consumerPtr("run"), CreatedAt: testTime.Add(time.Hour)})
							return w.ID, w.CreatedAt, w.DeletedAt, err
						}
						w, err := s.UpsertWeight(ctx, Weight{ID: id, RecordDate: "2026-11-25", Kg: value, Source: source, SourceID: sourceID, CreatedAt: testTime.Add(time.Hour)})
						return w.ID, w.CreatedAt, w.DeletedAt, err
					}
					if _, _, _, err := upsert("first", "import", tt.sourceID, 80); err != nil {
						t.Fatal(err)
					}
					id, _, _, err := upsert(tt.secondID, tt.secondSource, tt.sourceID, 81)
					if tt.conflict {
						if !errors.Is(err, ErrConflict) {
							t.Fatalf("want conflict: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					wantID := tt.secondID
					if tt.wantCount == 1 {
						wantID = "first"
					}
					if id != wantID || count(t, s, table) != tt.wantCount {
						t.Fatalf("id=%s count=%d", id, count(t, s, table))
					}
					column := "kg"
					if table == "workouts" {
						column = "kcal"
					}
					var value float64
					if err := s.db.QueryRow("SELECT "+column+" FROM "+table+" WHERE id=?", id).Scan(&value); err != nil || value != 81 {
						t.Fatalf("value=%g err=%v", value, err)
					}
					del := s.DeleteWeight
					if table == "workouts" {
						del = s.DeleteWorkout
					}
					for _, at := range []time.Time{testTime, testTime.Add(time.Hour)} {
						if err := del(ctx, id, at); err != nil {
							t.Fatal(err)
						}
					}
					if err := del(ctx, "missing", testTime); err != nil {
						t.Fatal(err)
					}
					_, created, deleted, err := upsert(id, tt.secondSource, tt.sourceID, 82)
					if err != nil || deleted == nil || !deleted.Equal(testTime) || !created.Equal(testTime.Add(time.Hour)) {
						t.Fatalf("replay deleted=%v created=%v err=%v", deleted, created, err)
					}
					var active int
					if err := s.db.QueryRow("SELECT count(*) FROM "+table+" WHERE deleted_at IS NULL AND id=?", id).Scan(&active); err != nil || active != 0 {
						t.Fatalf("resurrected: %d %v", active, err)
					}
				})
			}
		})
	}
}

func TestConsumerListsAndDates(t *testing.T) {
	ctx := context.Background()
	s := openConsumerTest(t)
	for _, w := range []Weight{
		{ID: "early", RecordDate: "2026-11-23", Kg: 78, Source: "api", CreatedAt: testTime},
		{ID: "a", RecordDate: "2026-11-24", Kg: 79, Source: "api", CreatedAt: testTime},
		{ID: "b", RecordDate: "2026-11-24", Kg: 80, Source: "api", CreatedAt: testTime.Add(time.Hour)},
		{ID: "c", RecordDate: "2026-11-24", Kg: 81, Source: "api", CreatedAt: testTime.Add(time.Hour)},
		{ID: "deleted", RecordDate: "2026-11-25", Kg: 82, Source: "api", CreatedAt: testTime},
		{ID: "future", RecordDate: "2026-11-26", Kg: 83, Source: "api", CreatedAt: testTime},
	} {
		if _, err := s.UpsertWeight(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteWeight(ctx, "deleted", testTime); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		date, id string
		noRows   bool
	}{
		{"2026-11-22", "", true}, {"2026-11-23", "early", false}, {"2026-11-24", "c", false}, {"2026-11-25", "c", false}, {"2026-11-26", "future", false},
	} {
		t.Run(tt.date, func(t *testing.T) {
			w, err := s.NewestWeight(ctx, tt.date)
			if tt.noRows {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("missing=%v", err)
				}
				return
			}
			if err != nil || w.ID != tt.id {
				t.Fatalf("weight=%+v err=%v", w, err)
			}
		})
	}
	for _, w := range []Workout{
		{ID: "a", RecordDate: "2026-11-24", Label: "Run", Kcal: 123.5, Minutes: 20, Source: "button", ButtonID: consumerPtr("run"), CreatedAt: testTime},
		{ID: "b", RecordDate: "2026-11-24", Kcal: 200, Minutes: 30, Source: "api", CreatedAt: testTime},
		{ID: "deleted", RecordDate: "2026-11-24", Kcal: 900, Minutes: 60, Source: "import", CreatedAt: testTime},
		{ID: "next", RecordDate: "2026-11-25", Kcal: 400, Minutes: 40, Source: "api", CreatedAt: testTime},
	} {
		if _, err := s.UpsertWorkout(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteWorkout(ctx, "deleted", testTime); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		date    string
		count   int
		kcal    float64
		minutes int
	}{
		{"2026-11-23", 0, 0, 0}, {"2026-11-24", 2, 323.5, 50}, {"2026-11-25", 1, 400, 40},
	} {
		t.Run("workouts "+tt.date, func(t *testing.T) {
			day, err := s.WorkoutsOfDate(ctx, tt.date)
			if err != nil || len(day.Workouts) != tt.count || day.Kcal != tt.kcal || day.Minutes != tt.minutes {
				t.Fatalf("day=%+v err=%v", day, err)
			}
		})
	}
	for _, tt := range []struct {
		from, through     string
		weights, workouts []string
	}{
		{"2026-11-24", "2026-11-24", []string{"a", "b", "c"}, []string{"a", "b"}},
		{"2026-11-23", "2026-11-26", []string{"early", "a", "b", "c", "future"}, []string{"a", "b", "next"}},
		{"2026-11-22", "2026-11-22", []string{}, []string{}},
	} {
		t.Run(tt.from+"/"+tt.through, func(t *testing.T) {
			weights, err := s.ListWeights(ctx, tt.from, tt.through)
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{}
			for _, w := range weights {
				ids = append(ids, w.ID)
			}
			if !reflect.DeepEqual(ids, tt.weights) {
				t.Fatalf("weights=%v", ids)
			}
			workouts, err := s.ListWorkouts(ctx, tt.from, tt.through)
			if err != nil {
				t.Fatal(err)
			}
			ids = []string{}
			for _, w := range workouts {
				ids = append(ids, w.ID)
			}
			if !reflect.DeepEqual(ids, tt.workouts) {
				t.Fatalf("workouts=%v", ids)
			}
		})
	}
}

func TestConsumerButtons(t *testing.T) {
	ctx := context.Background()
	for _, hidden := range []bool{false, true} {
		t.Run(fmt.Sprint(hidden), func(t *testing.T) {
			s := openConsumerTest(t)
			p := ButtonPreference{Key: "food", PinRank: consumerPtr(0), Hidden: hidden, Label: consumerPtr("Snack"), Scale: consumerPtr(1.5), UpdatedAt: testTime}
			for i := 0; i < 2; i++ {
				if err := s.UpsertButton(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.ListButtons(ctx)
			if err != nil || len(got) != 1 || got[0].Key != p.Key || got[0].Hidden != hidden || *got[0].PinRank != 0 || *got[0].Label != "Snack" || *got[0].Scale != 1.5 || !got[0].UpdatedAt.Equal(testTime) {
				t.Fatalf("prefs=%+v err=%v", got, err)
			}
			for _, key := range []string{"food", "missing"} {
				if err := s.DeleteButton(ctx, key, testTime); err != nil {
					t.Fatal(err)
				}
			}
			got, err = s.ListButtons(ctx)
			if err != nil || len(got) != 2 || !got[0].Hidden || !got[1].Hidden || got[0].Label == nil {
				t.Fatalf("hidden=%+v err=%v", got, err)
			}
			if err := s.UpsertButton(ctx, ButtonPreference{Key: "food", UpdatedAt: testTime}); err != nil {
				t.Fatal(err)
			}
			got, err = s.ListButtons(ctx)
			if err != nil || got[0].Hidden || got[0].PinRank != nil || got[0].Label != nil || got[0].Scale != nil {
				t.Fatalf("reset=%+v err=%v", got, err)
			}
		})
	}
	for _, deleted := range []bool{false, true} {
		t.Run("workout "+fmt.Sprint(deleted), func(t *testing.T) {
			s := openConsumerTest(t)
			b := WorkoutButton{ID: "run", Label: "Run", Kcal: 200, Minutes: 20, CreatedAt: testTime}
			if _, err := s.UpsertWorkoutButton(ctx, b); err != nil {
				t.Fatal(err)
			}
			if deleted {
				for _, at := range []time.Time{testTime, testTime.Add(time.Hour)} {
					if err := s.DeleteWorkoutButton(ctx, b.ID, at); err != nil {
						t.Fatal(err)
					}
				}
			}
			b.Kcal = 300
			b.Minutes = 30
			b.Label = "Long run"
			b.CreatedAt = testTime.Add(time.Hour)
			got, err := s.UpsertWorkoutButton(ctx, b)
			if err != nil || got.Kcal != 300 || got.Minutes != 30 || got.Label != b.Label || !got.CreatedAt.Equal(testTime) || (got.DeletedAt != nil) != deleted {
				t.Fatalf("button=%+v err=%v", got, err)
			}
			if deleted && !got.DeletedAt.Equal(testTime) {
				t.Fatal("changed tombstone")
			}
			rows, err := s.ListWorkoutButtons(ctx)
			want := 1
			if deleted {
				want = 0
			}
			if err != nil || len(rows) != want || count(t, s, "workout_buttons") != 1 {
				t.Fatalf("list=%v err=%v", rows, err)
			}
		})
	}
}

func TestConsumerValidation(t *testing.T) {
	ctx := context.Background()
	s := openConsumerTest(t)
	for _, tt := range []struct {
		name   string
		change func(*Workout)
	}{
		{"id", func(w *Workout) { w.ID = "" }},
		{"date", func(w *Workout) { w.RecordDate = "2026-02-30" }},
		{"source", func(w *Workout) { w.Source = "unknown" }},
		{"created", func(w *Workout) { w.CreatedAt = time.Time{} }},
		{"negative kcal", func(w *Workout) { w.Kcal = -1 }},
		{"nan kcal", func(w *Workout) { w.Kcal = math.NaN() }},
		{"infinite kcal", func(w *Workout) { w.Kcal = math.Inf(1) }},
		{"minutes", func(w *Workout) { w.Minutes = -1 }},
		{"tombstone", func(w *Workout) { w.DeletedAt = &testTime }},
	} {
		t.Run("workout "+tt.name, func(t *testing.T) {
			w := Workout{ID: "w", RecordDate: "2026-11-25", Source: "api", CreatedAt: testTime}
			tt.change(&w)
			if _, err := s.UpsertWorkout(ctx, w); err == nil {
				t.Fatal("accepted invalid workout")
			}
		})
	}
	for _, tt := range []struct {
		name   string
		change func(*Weight)
	}{
		{"id", func(w *Weight) { w.ID = "" }},
		{"date", func(w *Weight) { w.RecordDate = "2026-1-1" }},
		{"source", func(w *Weight) { w.Source = "unknown" }},
		{"created", func(w *Weight) { w.CreatedAt = time.Time{} }},
		{"negative kg", func(w *Weight) { w.Kg = -1 }},
		{"zero kg", func(w *Weight) { w.Kg = 0 }},
		{"nan kg", func(w *Weight) { w.Kg = math.NaN() }},
		{"infinite kg", func(w *Weight) { w.Kg = math.Inf(1) }},
		{"tombstone", func(w *Weight) { w.DeletedAt = &testTime }},
	} {
		t.Run("weight "+tt.name, func(t *testing.T) {
			w := Weight{ID: "w", RecordDate: "2026-11-25", Kg: 80, Source: "api", CreatedAt: testTime}
			tt.change(&w)
			if _, err := s.UpsertWeight(ctx, w); err == nil {
				t.Fatal("accepted invalid weight")
			}
		})
	}
	for _, tt := range []struct {
		name   string
		change func(*WorkoutButton)
	}{
		{"id", func(b *WorkoutButton) { b.ID = "" }},
		{"created", func(b *WorkoutButton) { b.CreatedAt = time.Time{} }},
		{"negative kcal", func(b *WorkoutButton) { b.Kcal = -1 }},
		{"nan kcal", func(b *WorkoutButton) { b.Kcal = math.NaN() }},
		{"infinite kcal", func(b *WorkoutButton) { b.Kcal = math.Inf(1) }},
		{"minutes", func(b *WorkoutButton) { b.Minutes = -1 }},
		{"tombstone", func(b *WorkoutButton) { b.DeletedAt = &testTime }},
	} {
		t.Run("workout button "+tt.name, func(t *testing.T) {
			b := WorkoutButton{ID: "b", CreatedAt: testTime}
			tt.change(&b)
			if _, err := s.UpsertWorkoutButton(ctx, b); err == nil {
				t.Fatal("accepted invalid workout button")
			}
		})
	}
	for _, tt := range []struct {
		name   string
		change func(*ButtonPreference)
	}{
		{"key", func(p *ButtonPreference) { p.Key = "" }},
		{"updated", func(p *ButtonPreference) { p.UpdatedAt = time.Time{} }},
		{"zero scale", func(p *ButtonPreference) { p.Scale = consumerPtr(0.0) }},
		{"negative scale", func(p *ButtonPreference) { p.Scale = consumerPtr(-1.0) }},
		{"nan scale", func(p *ButtonPreference) { p.Scale = consumerPtr(math.NaN()) }},
		{"infinite scale", func(p *ButtonPreference) { p.Scale = consumerPtr(math.Inf(1)) }},
	} {
		t.Run("button "+tt.name, func(t *testing.T) {
			p := ButtonPreference{Key: "b", UpdatedAt: testTime}
			tt.change(&p)
			if err := s.UpsertButton(ctx, p); err == nil {
				t.Fatal("accepted invalid button")
			}
		})
	}
	for _, tt := range []struct{ from, through string }{{"bad", "2026-11-25"}, {"2026-11-25", "bad"}, {"2026-11-25", "2026-11-24"}} {
		if _, err := s.ListWeights(ctx, tt.from, tt.through); err == nil {
			t.Error("accepted weight range")
		}
		if _, err := s.ListWorkouts(ctx, tt.from, tt.through); err == nil {
			t.Error("accepted workout range")
		}
	}
	for _, date := range []string{"", "2026-02-30", "2026-1-1"} {
		if _, err := s.NewestWeight(ctx, date); err == nil {
			t.Error("accepted weight date")
		}
		if _, err := s.WorkoutsOfDate(ctx, date); err == nil {
			t.Error("accepted workout date")
		}
	}
	for _, del := range []func(context.Context, string, time.Time) error{s.DeleteButton, s.DeleteWorkoutButton, s.DeleteWorkout, s.DeleteWeight} {
		for _, tt := range []struct {
			id string
			at time.Time
		}{{"", testTime}, {"id", time.Time{}}} {
			if err := del(ctx, tt.id, tt.at); err == nil {
				t.Error("accepted invalid deletion")
			}
		}
	}
	for _, table := range []string{"buttons", "workout_buttons", "workouts", "weights"} {
		if n := count(t, s, table); n != 0 {
			t.Errorf("invalid writes left %d rows in %s", n, table)
		}
	}
}

func TestConsumerUniqueIndexes(t *testing.T) {
	for _, table := range []string{"workouts", "weights"} {
		t.Run(table, func(t *testing.T) {
			for _, sourceID := range []*string{nil, consumerPtr(""), consumerPtr("remote")} {
				t.Run(fmt.Sprint(sourceID), func(t *testing.T) {
					s := openConsumerTest(t)
					for i := 0; i < 2; i++ {
						_, err := s.db.Exec("INSERT INTO "+table+"(id,source,source_id) VALUES(?,?,?)", fmt.Sprint(i), "import", sourceID)
						wantErr := i == 1 && sourceID != nil
						if (err != nil) != wantErr {
							t.Fatalf("insert %d err=%v wantErr=%v", i, err, wantErr)
						}
					}
				})
			}
		})
	}
}

func TestConsumerUpdates(t *testing.T) {
	ctx := context.Background()
	for _, table := range []string{"workouts", "weights"} {
		t.Run(table, func(t *testing.T) {
			s := openConsumerTest(t)
			if table == "workouts" {
				w := Workout{ID: "first", RecordDate: "2026-11-24", Label: "Run", Source: "import", SourceID: consumerPtr("remote"), CreatedAt: testTime}
				if _, err := s.UpsertWorkout(ctx, w); err != nil {
					t.Fatal(err)
				}
				w.ID = "new"
				w.CreatedAt = testTime.Add(time.Hour)
				w.RecordDate = "2026-11-25"
				w.Label = "Walk"
				w.Kcal = 50
				w.Minutes = 10
				w.ButtonID = consumerPtr("walk")
				got, err := s.UpsertWorkout(ctx, w)
				if err != nil || got.ID != "first" || !got.CreatedAt.Equal(testTime) || got.RecordDate != w.RecordDate || got.Label != w.Label || got.Kcal != 50 || got.Minutes != 10 || got.ButtonID == nil || *got.ButtonID != "walk" {
					t.Fatalf("update=%+v %v", got, err)
				}
				w.ID = "first"
				w.SourceID = consumerPtr("other")
				if _, err := s.UpsertWorkout(ctx, w); !errors.Is(err, ErrConflict) {
					t.Fatalf("identity change=%v", err)
				}
			} else {
				w := Weight{ID: "first", RecordDate: "2026-11-24", Kg: 80, Source: "import", SourceID: consumerPtr("remote"), CreatedAt: testTime}
				if _, err := s.UpsertWeight(ctx, w); err != nil {
					t.Fatal(err)
				}
				w.ID = "new"
				w.CreatedAt = testTime.Add(time.Hour)
				w.RecordDate = "2026-11-25"
				w.Kg = 81
				got, err := s.UpsertWeight(ctx, w)
				if err != nil || got.ID != "first" || !got.CreatedAt.Equal(testTime) || got.RecordDate != w.RecordDate || got.Kg != 81 {
					t.Fatalf("update=%+v %v", got, err)
				}
				w.ID = "first"
				w.SourceID = consumerPtr("other")
				if _, err := s.UpsertWeight(ctx, w); !errors.Is(err, ErrConflict) {
					t.Fatalf("identity change=%v", err)
				}
			}
		})
	}
}

// previousBinaryVersionCheck preserves the schema-6 binary's upper bound.
func previousBinaryVersionCheck(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > 6 {
		return fmt.Errorf("sqlstore: unsupported schema version %d", version)
	}
	return nil
}

func TestConsumerMigrationGate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		initial int
		enable  bool
		want    int
	}{
		{"new default", 0, false, 6},
		{"new enabled", 0, true, 8},
		{"six default", 6, false, 6},
		{"six enabled", 6, true, 8},
		{"seven default", 7, false, 7},
		{"seven enabled", 7, true, 8},
		{"eight default", 8, false, 8},
		{"eight enabled", 8, true, 8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fuel.sqlite")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			for _, migration := range migrations[:tt.initial] {
				if _, err := db.Exec(migration); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", tt.initial)); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				var options []OpenOption
				if tt.enable && attempt == 0 {
					options = append(options, WithConsumerSchema())
				}
				s, err := Open(path, options...)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				var version int
				if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != tt.want {
					t.Fatalf("attempt %d: version=%d err=%v", attempt, version, err)
				}
				oldErr := previousBinaryVersionCheck(s.db)
				if (oldErr == nil) != (tt.want == 6) {
					t.Fatalf("previous binary: version=%d err=%v", version, oldErr)
				}
				for _, trigger := range []struct{ name, sql string }{
					{"food_export_identity", fmt.Sprintf(`INSERT INTO food_rows(id,source,op_id,record_date,created_at,data) VALUES('food%d','fueld','op%d','2026-11-25','2026-11-25', '{}')`, attempt, attempt)},
					{"journal_spread", fmt.Sprintf(`INSERT INTO journal(kind,at,payload) VALUES('txn','2026-11-25','{"spread":{"spread_id":"spread%d","created_at":"2026-11-25"}}')`, attempt)},
				} {
					var n int
					if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name=?`, trigger.name).Scan(&n); err != nil || n != 1 {
						t.Fatalf("trigger %s: count=%d err=%v", trigger.name, n, err)
					}
					if _, err := s.db.Exec(trigger.sql); err != nil {
						t.Fatal(err)
					}
				}
				for _, table := range []string{"export_objects", "spreads"} {
					if got := count(t, s, table); got != attempt+1 {
						t.Fatalf("trigger output %s=%d", table, got)
					}
				}
				ctx := context.Background()
				err = s.UpsertButton(ctx, ButtonPreference{Key: "pinned", PinRank: consumerPtr(2), UpdatedAt: testTime})
				if !tt.enable || attempt > 0 {
					if err != ErrConsumerSchema {
						t.Fatalf("schema 6 accessor: %v", err)
					}
					if tt.want == 6 {
						for _, table := range []string{"buttons", "workout_buttons", "workouts", "weights", "turns", "plans", "turn_receipts", "metric_registry"} {
							var n int
							if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name=?`, table).Scan(&n); err != nil || n != 0 {
								t.Fatalf("consumer table %s exists: %d %v", table, n, err)
							}
						}
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					prefs, err := s.ListButtons(ctx)
					if err != nil || len(prefs) != 1 || prefs[0].PinRank == nil || *prefs[0].PinRank != 2 {
						t.Fatalf("schema 7 accessor: %+v %v", prefs, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestConsumerAccessorsRequireSchema(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{6, 7, 8} {
		for _, readOnly := range []bool{false, true} {
			t.Run(fmt.Sprintf("version=%d/readOnly=%t", version, readOnly), func(t *testing.T) {
				path := schemaFixture(t, version)
				s, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				if readOnly {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					var err error
					s, err = OpenReadOnly(path)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { s.Close() })
				}
				for _, valid := range []bool{false, true} {
					key, date, at := "", "", time.Time{}
					if valid {
						key, date, at = "id", "2026-11-25", testTime
					}
					for _, tt := range []struct {
						name string
						call func() error
					}{
						{"UpsertButton", func() error { return s.UpsertButton(ctx, ButtonPreference{Key: key, UpdatedAt: at}) }},
						{"ListButtons", func() error { _, err := s.ListButtons(ctx); return err }},
						{"DeleteButton", func() error { return s.DeleteButton(ctx, key, at) }},
						{"UpsertWorkoutButton", func() error { _, err := s.UpsertWorkoutButton(ctx, WorkoutButton{ID: key, CreatedAt: at}); return err }},
						{"ListWorkoutButtons", func() error { _, err := s.ListWorkoutButtons(ctx); return err }},
						{"DeleteWorkoutButton", func() error { return s.DeleteWorkoutButton(ctx, key, at) }},
						{"UpsertWorkout", func() error {
							_, err := s.UpsertWorkout(ctx, Workout{ID: key, RecordDate: date, Source: "api", CreatedAt: at})
							return err
						}},
						{"ListWorkouts", func() error { _, err := s.ListWorkouts(ctx, date, date); return err }},
						{"WorkoutsOfDate", func() error { _, err := s.WorkoutsOfDate(ctx, date); return err }},
						{"DeleteWorkout", func() error { return s.DeleteWorkout(ctx, key, at) }},
						{"UpsertWeight", func() error {
							_, err := s.UpsertWeight(ctx, Weight{ID: key, RecordDate: date, Kg: 80, Source: "api", CreatedAt: at})
							return err
						}},
						{"ListWeights", func() error { _, err := s.ListWeights(ctx, date, date); return err }},
						{"NewestWeight", func() error { _, err := s.NewestWeight(ctx, date); return err }},
						{"DeleteWeight", func() error { return s.DeleteWeight(ctx, key, at) }},
					} {
						t.Run(fmt.Sprintf("%s/valid=%t", tt.name, valid), func(t *testing.T) {
							if err := tt.call(); err != ErrConsumerSchema {
								t.Fatalf("got %v, want ErrConsumerSchema", err)
							}
						})
					}
				}
			})
		}
	}
}
