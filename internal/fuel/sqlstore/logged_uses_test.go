package sqlstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func loggedFixture(id, date string, data map[string]any) LocalValue {
	d := map[string]any{"item": "Rice", "item_id": id, "op_id": id, "source": "fuel", "portion_g": 100.0,
		"kcal": 100.0, "protein_g": 10.0, "carbs_g": 20.0, "fat_g": 4.0, "sat_fat_g": 1.0, "fiber_g": 2.0,
		"eaten_at": "2026-11-08T13:00:00+02:00"}
	for k, v := range data {
		d[k] = v
	}
	raw, _ := json.Marshal(d)
	return LocalValue{ID: id, Variable: "Food", Date: date, At: testTime, OpID: loggedString(d, "op_id"), Food: true, Own: true, Raw: string(raw)}
}

func loggedCorrection(id, target, date string, delta float64, fields map[string]any) LocalValue {
	d := map[string]any{"corrects": target, "reason": "fix", "kcal": delta, "protein_g": delta / 10,
		"carbs_g": delta / 5, "net_carbs_g": delta * 0.18, "fat_g": delta * 0.04, "sat_fat_g": delta * 0.01, "fiber_g": delta * 0.02}
	for k, v := range fields {
		d[k] = v
	}
	return loggedFixture(id, date, d)
}

func TestLoggedUsesEffectiveState(t *testing.T) {
	const date = "2026-11-08"
	for _, tt := range []struct {
		name        string
		corrections []LocalValue
		wantCount   int
		wantPortion float64
		wantKcal    float64
		wantName    string
	}{
		{"original", nil, 1, 100, 100, "Rice"},
		{"share", []LocalValue{loggedCorrection("c", "a", date, -50, map[string]any{"share_after": 0.5})}, 1, 50, 50, "Rice"},
		{"explicit amount", []LocalValue{loggedCorrection("c", "a", date, -50, map[string]any{"portion_g_after": 55.0})}, 1, 55, 50, "Rice"},
		{"ratio fallback", []LocalValue{loggedCorrection("c", "a", date, -50, nil)}, 1, 50, 50, "Rice"},
		{"latest correction", []LocalValue{loggedCorrection("c", "a", date, -50, map[string]any{"share_after": 0.5}), loggedCorrection("d", "a", date, 25, map[string]any{"share_after": 0.75})}, 1, 75, 75, "Rice"},
		{"metadata free after share", []LocalValue{loggedCorrection("c", "a", date, -50, map[string]any{"share_after": 0.5}), loggedCorrection("d", "a", date, 25, nil)}, 1, 75, 75, "Rice"},
		{"undo", []LocalValue{loggedCorrection("c", "a", date, -100, map[string]any{"reason": "undo"})}, 0, 0, 0, ""},
		{"half then undo", []LocalValue{loggedCorrection("c", "a", date, -50, map[string]any{"share_after": 0.5}), loggedCorrection("d", "a", date, -50, map[string]any{"reason": "undo"})}, 0, 0, 0, ""},
		{"compensation", []LocalValue{loggedCorrection("c", "a", date, -100, map[string]any{"reason": "compensation"})}, 0, 0, 0, ""},
		{"revision then share", []LocalValue{loggedCorrection("c", "a", date, 100, map[string]any{"reason": "revise", "share_after": 1.0, "recalibrated": map[string]any{"item": "Brown rice", "to": map[string]any{"kcal": 200.0, "portion_g": 150.0}}}), loggedCorrection("d", "a", date, -100, map[string]any{"share_after": 0.5})}, 1, 75, 100, "Brown rice"},
		{"reverted revision", []LocalValue{loggedCorrection("c", "a", date, 100, map[string]any{"reason": "revise", "recalibrated": map[string]any{"item": "Brown rice", "to": map[string]any{"kcal": 200.0, "portion_g": 150.0}}}), loggedCorrection("d", "a", date, -100, map[string]any{"reason": "recalibrate_revert", "reverts": "c", "share_after": 1.0})}, 1, 100, 100, "Rice"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			values := append([]LocalValue{loggedFixture("a", date, nil)}, tt.corrections...)
			if err := s.CommitLocal(context.Background(), nil, values, false); err != nil {
				t.Fatal(err)
			}
			uses, err := s.LoggedUses(context.Background(), date)
			if err != nil || len(uses) != tt.wantCount {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
			if tt.wantCount == 0 {
				return
			}
			u := uses[0]
			var m map[string]any
			if err := json.Unmarshal(u.Macros, &m); err != nil {
				t.Fatal(err)
			}
			if u.Name != tt.wantName || u.Kind != "food" || u.PortionG == nil || *u.PortionG != tt.wantPortion || m["kcal"] != tt.wantKcal || u.ID != "a" || u.RecordDate != date || u.EatenAt.Format(time.RFC3339) != "2026-11-08T11:00:00Z" {
				t.Fatalf("use = %+v, macros = %s", u, u.Macros)
			}
			if u.Key != loggedRecentKey(u.Kind, tt.wantName, &tt.wantPortion, nil) {
				t.Fatalf("key = %s", u.Key)
			}
		})
	}
}

func TestLoggedUsesMoves(t *testing.T) {
	for _, tt := range []struct {
		name, sourceDate, destDate, since string
		undo, deleteSource, destUndo      bool
		want                              string
	}{
		{"completed", "2026-11-08", "2026-11-09", "2026-11-08", true, false, false, "dest"},
		{"unsettled", "2026-11-08", "2026-11-09", "2026-11-08", false, false, false, "src"},
		{"source before window", "2026-11-01", "2026-11-09", "2026-11-08", true, false, false, "dest"},
		{"active source before window", "2026-11-01", "2026-11-09", "2026-11-08", false, false, false, ""},
		{"destination before window", "2026-11-08", "2026-11-01", "2026-11-08", true, false, false, ""},
		{"source deleted", "2026-11-08", "2026-11-09", "2026-11-08", false, true, false, "dest"},
		{"destination undone", "2026-11-08", "2026-11-09", "2026-11-08", true, false, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			values := []LocalValue{loggedFixture("src", tt.sourceDate, nil), loggedFixture("dest", tt.destDate, map[string]any{"moved_from": "src", "moved_from_date": tt.sourceDate, "eaten_at": tt.destDate + "T12:00:00Z"})}
			if tt.undo {
				values = append(values, loggedCorrection("undo-src", "src", tt.sourceDate, -100, map[string]any{"reason": "undo", "moved_to": tt.destDate}))
			}
			if tt.destUndo {
				values = append(values, loggedCorrection("undo-dest", "dest", tt.destDate, -100, map[string]any{"reason": "undo"}))
			}
			if err := s.CommitLocal(context.Background(), nil, values, false); err != nil {
				t.Fatal(err)
			}
			if tt.deleteSource {
				if _, err := s.db.Exec(`UPDATE local_values SET deleted=1 WHERE id='src'`); err != nil {
					t.Fatal(err)
				}
			}
			uses, err := s.LoggedUses(context.Background(), tt.since)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if len(uses) != 0 {
					t.Fatalf("uses = %+v", uses)
				}
			} else if len(uses) != 1 || uses[0].ID != tt.want {
				t.Fatalf("uses = %+v; want %s", uses, tt.want)
			}
		})
	}
}

func TestLoggedUsesAliasesAndImports(t *testing.T) {
	for _, target := range []string{"item", "local", "remote", "alias", "duplicate", "duplicate-alias"} {
		t.Run(target, func(t *testing.T) {
			s, _ := turnStore(t)
			a := loggedFixture("local", "2026-11-08", map[string]any{"item_id": "item"})
			a.RemoteID = "remote"
			b := a
			b.ID, b.Own, b.RemoteID = "duplicate", false, "duplicate-alias"
			c := loggedCorrection("correction", target, "2026-11-08", -50, nil)
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{a, b, c}, false); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO local_aliases(remote_id,local_id) VALUES('alias','local')`); err != nil {
				t.Fatal(err)
			}
			uses, err := s.LoggedUses(context.Background(), "2026-11-08")
			if err != nil || len(uses) != 1 || uses[0].PortionG == nil || *uses[0].PortionG != 50 {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
		})
	}
}

func TestLoggedUsesUnitsAndUnknowns(t *testing.T) {
	for _, kind := range []string{"food", "drink", "supplement"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := turnStore(t)
			unit := map[string]any{"label": "bowl", "plural": "bowls", "g": 50.0}
			d := map[string]any{"kind": kind, "unit": unit, "unit_count": 2.0, "spread_id": "spread", "dish_id": "dish", "volume_ml": 200.0, "custom": map[string]any{"x_servings": 0.04, "x_unknown": nil}}
			after := map[string]any{"share_after": 0.5, "volume_ml": -100.0, "protein_g": nil, "custom": map[string]any{"x_servings": -0.02, "x_unknown": 1.0}}
			if kind == "drink" {
				unit = map[string]any{"label": "cup", "plural": "cups", "ml": 100.0}
				d["portion_g"], d["unit"] = nil, unit
			}
			values := []LocalValue{loggedFixture("a", "2026-11-08", d), loggedCorrection("c", "a", "2026-11-08", -50, after)}
			if err := s.CommitLocal(context.Background(), nil, values, false); err != nil {
				t.Fatal(err)
			}
			uses, err := s.LoggedUses(context.Background(), "2026-11-08")
			if err != nil || len(uses) != 1 {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
			u := uses[0]
			var m map[string]any
			if err := json.Unmarshal(u.Macros, &m); err != nil {
				t.Fatal(err)
			}
			custom := m["custom"].(map[string]any)
			if u.Kind != kind || u.UnitCount == nil || *u.UnitCount != 1 || u.SpreadID != "spread" || u.DishID != "dish" || u.VolumeML == nil || *u.VolumeML != 100 || m["protein_g"] != nil || m["net_carbs_g"] != 9.0 || custom["x_servings"] != 0.02 || custom["x_unknown"] != nil || m["sugar_g"] != nil {
				t.Fatalf("use = %+v, macros = %s", u, u.Macros)
			}
			wantUnit, _ := json.Marshal(unit)
			if !projectionJSONEqual(u.Unit, wantUnit) {
				t.Fatalf("unit = %s", u.Unit)
			}
		})
	}
}

func TestLoggedRecentKey(t *testing.T) {
	for _, tt := range []struct {
		name, kind, item, input string
		portion, volume         *float64
	}{
		{"normalized name", "food", "  Brown\t RICE\n", "food|brown rice|100", loggedFloatPtr(101), nil},
		{"round half up", "food", "Rice", "food|rice|105", loggedFloatPtr(102.5), nil},
		{"volume", "drink", "Water", "drink|water|ml250", nil, loggedFloatPtr(249)},
		{"portion takes precedence", "drink", "Water", "drink|water|10", loggedFloatPtr(10), loggedFloatPtr(250)},
		{"no amount", "supplement", "Vitamin", "supplement|vitamin|none", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := sha256.Sum256([]byte(tt.input))
			if got := loggedRecentKey(tt.kind, tt.item, tt.portion, tt.volume); got != hex.EncodeToString(h[:8]) {
				t.Fatalf("key = %s", got)
			}
		})
	}
}

func TestLoggedUsesGateAndDate(t *testing.T) {
	for _, tt := range []struct {
		name, date string
		enabled    bool
		wantGate   bool
		wantErr    bool
	}{
		{"enabled", "2026-11-08", true, false, false},
		{"disabled", "2026-11-08", false, true, true},
		{"empty", "", true, false, true},
		{"invalid", "2026-02-30", true, false, true},
		{"noncanonical", "2026-1-1", true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.sqlite")
			s, err := Open(path, WithConsumerSchema())
			if err != nil {
				t.Fatal(err)
			}
			if !tt.enabled {
				s.Close()
				s, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer s.Close()
			uses, err := s.LoggedUses(context.Background(), tt.date)
			if (err != nil) != tt.wantErr || errors.Is(err, ErrConsumerSchema) != tt.wantGate || (!tt.wantErr && (uses == nil || len(uses) != 0)) {
				t.Fatalf("uses = %+v, error = %v", uses, err)
			}
		})
	}
}

func loggedFloatPtr(v float64) *float64 { return &v }

func TestLoggedUsesAmountMetadata(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fields map[string]any
		p, v   float64
	}{
		{"grams infer ml", map[string]any{"portion_g_after": 25.0}, 25, 50},
		{"ml infer grams", map[string]any{"volume_ml_after": 50.0}, 25, 50},
		{"explicit overrides share", map[string]any{"share_after": 0.5, "portion_g_after": 60.0, "volume_ml_after": 80.0}, 60, 80},
		{"revision intake base", map[string]any{"reason": "revise", "share_after": 0.5, "recalibrated": map[string]any{"to": map[string]any{"portion_g": 80.0}, "intake": map[string]any{"volume_ml": 120.0}}}, 40, 60},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			values := []LocalValue{loggedFixture("a", "2026-11-08", map[string]any{"volume_ml": 200.0}), loggedCorrection("c", "a", "2026-11-08", -50, tt.fields)}
			if err := s.CommitLocal(context.Background(), nil, values, false); err != nil {
				t.Fatal(err)
			}
			uses, err := s.LoggedUses(context.Background(), "2026-11-08")
			if err != nil || len(uses) != 1 {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
			u := uses[0]
			if u.PortionG == nil || u.VolumeML == nil || *u.PortionG != tt.p || *u.VolumeML != tt.v {
				t.Fatalf("amounts = %v / %v; want %g / %g", u.PortionG, u.VolumeML, tt.p, tt.v)
			}
		})
	}
}

func TestLoggedUsesFilteringAndOrdering(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value LocalValue
		want  bool
	}{
		{"inclusive date", loggedFixture("a", "2026-11-08", nil), true},
		{"older date", loggedFixture("a", "2026-11-07", nil), false},
		{"blank name", loggedFixture("a", "2026-11-08", map[string]any{"item": "  "}), false},
		{"orphan correction", loggedCorrection("a", "missing", "2026-11-08", -50, nil), false},
		{"eaten fallback", loggedFixture("a", "2026-11-08", map[string]any{"eaten_at": "invalid"}), true},
		{"unknown kind", loggedFixture("a", "2026-11-08", map[string]any{"kind": "unknown"}), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := turnStore(t)
			if err := s.CommitLocal(context.Background(), nil, []LocalValue{tt.value}, false); err != nil {
				t.Fatal(err)
			}
			uses, err := s.LoggedUses(context.Background(), "2026-11-08")
			if err != nil || (len(uses) == 1) != tt.want {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
			if tt.name == "eaten fallback" && !uses[0].EatenAt.Equal(testTime) {
				t.Fatalf("eaten at = %v", uses[0].EatenAt)
			}
			if tt.want && uses[0].Kind != "food" {
				t.Fatalf("kind = %s", uses[0].Kind)
			}
		})
	}
	for _, storage := range []string{"local", "projection"} {
		t.Run(storage, func(t *testing.T) {
			s, _ := turnStore(t)
			values := []LocalValue{loggedFixture("b", "2026-11-08", nil), loggedFixture("a", "2026-11-08", nil), loggedFixture("newest", "2026-11-09", map[string]any{"eaten_at": "2026-11-09T12:00:00Z"})}
			for _, v := range values {
				var err error
				if storage == "local" {
					err = s.CommitLocal(context.Background(), nil, []LocalValue{v}, false)
				} else {
					_, err = s.db.Exec(`INSERT INTO food_rows(id,source,op_id,record_date,created_at,data) VALUES(?,'fueld',?,?,?,?)`, v.ID, v.OpID, v.Date, stamp(v.At), []byte(v.Raw))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			uses, err := s.LoggedUses(context.Background(), "2026-11-08")
			if err != nil || len(uses) != 3 || uses[0].ID != "newest" || uses[1].ID != "a" || uses[2].ID != "b" {
				t.Fatalf("uses = %+v, %v", uses, err)
			}
		})
	}
}

func loggedUsesLargeFixture(tb testing.TB) *Store {
	tb.Helper()
	s, err := Open(filepath.Join(tb.TempDir(), "fuel.sqlite"), WithConsumerSchema())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { s.Close() })
	tx, err := s.db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	values, err := tx.Prepare(`INSERT INTO local_values(id,variable,record_date,created_at,own,food,raw) VALUES(?,'Food','2026-11-08',?,1,1,?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer values.Close()
	aliases, err := tx.Prepare(`INSERT INTO local_aliases(remote_id,local_id) VALUES(?,?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer aliases.Close()
	for i := 0; i < 15000; i++ {
		id := fmt.Sprintf("item-%05d", i)
		v := loggedFixture(id, "2026-11-08", nil)
		if _, err := values.Exec(id, stamp(v.At), v.Raw); err != nil {
			tb.Fatal(err)
		}
		if _, err := aliases.Exec("remote-"+id, id); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return s
}

func checkLoggedUsesLarge(tb testing.TB, s *Store) {
	tb.Helper()
	start := time.Now()
	rows, err := s.LoggedUses(context.Background(), "2026-11-08")
	elapsed := time.Since(start)
	if err != nil || len(rows) != 15000 {
		tb.Fatalf("large query: %d rows, %v", len(rows), err)
	}
	// This bound allows slow CI but catches a full alias scan for every row.
	if elapsed > 5*time.Second {
		tb.Fatalf("15000-row query took %s; limit is 5s", elapsed)
	}
}

func TestLoggedUses15000Rows(t *testing.T) {
	checkLoggedUsesLarge(t, loggedUsesLargeFixture(t))
}

func BenchmarkLoggedUses15000Rows(b *testing.B) {
	s := loggedUsesLargeFixture(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		checkLoggedUsesLarge(b, s)
	}
}

func TestHasLoggedButtonKeyHistory(t *testing.T) {
	for _, tc := range []struct {
		name          string
		corrections   []LocalValue
		portion       float64
		deleted, want bool
	}{
		{name: "original", portion: 100, want: true},
		{name: "unknown portion", portion: 200},
		{name: "undone", corrections: []LocalValue{loggedCorrection("undo", "a", "2020-01-01", -100, map[string]any{"reason": "undo"})}, portion: 100, want: true},
		{name: "tombstone", portion: 100, deleted: true, want: true},
		{name: "previous amount", corrections: []LocalValue{loggedCorrection("half", "a", "2020-01-01", -50, map[string]any{"share_after": 0.5})}, portion: 100, want: true},
		{name: "effective amount", corrections: []LocalValue{loggedCorrection("half", "a", "2020-01-01", -50, map[string]any{"share_after": 0.5})}, portion: 50, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			values := append([]LocalValue{loggedFixture("a", "2020-01-01", nil)}, tc.corrections...)
			if err := s.CommitLocal(context.Background(), nil, values, false); err != nil {
				t.Fatal(err)
			}
			if tc.deleted {
				if _, err := s.db.Exec(`UPDATE local_values SET deleted=1 WHERE id='a'`); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.HasLoggedButtonKey(context.Background(), loggedRecentKey("food", "Rice", &tc.portion, nil))
			if err != nil || got != tc.want {
				t.Fatalf("history key: %v %v; want %v", got, err, tc.want)
			}
		})
	}
}
