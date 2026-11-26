package sqlstore

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestImportFoodChangeEvents(t *testing.T) {
	for _, mode := range []string{"consumer", "legacy", "consumer schema without option"} {
		for _, change := range []string{"insert", "update", "delete", "restore", "date", "timestamp", "op id", "variable", "food to non-food", "non-food to food", "unchanged", "other date", "non-food update", "non-food delete"} {
			t.Run(mode+"/"+change, func(t *testing.T) {
				ctx := context.Background()
				path := filepath.Join(t.TempDir(), "fuel.sqlite")
				var opts []OpenOption
				if mode != "legacy" {
					opts = []OpenOption{WithConsumerSchema()}
				}
				s, err := Open(path, opts...)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "consumer schema without option" {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					s, err = Open(path)
					if err != nil {
						t.Fatal(err)
					}
				}
				defer s.Close()
				v := localTestValue("external")
				v.ID, v.RemoteID, v.Own = "variables:external", "external", false
				if change == "non-food update" || change == "non-food delete" || change == "non-food to food" {
					v.Food = false
				}
				if change != "insert" {
					if err := s.ImportLocal(ctx, []LocalValue{v}, "", testTime, false); err != nil {
						t.Fatal(err)
					}
				}
				if change == "restore" {
					if err := s.ImportLocal(ctx, nil, "", testTime, false); err != nil {
						t.Fatal(err)
					}
				}
				before, err := s.LocalEvents(ctx, "food_import")
				if err != nil {
					t.Fatal(err)
				}
				var seq int64
				if change != "insert" {
					if err := s.db.QueryRow(`SELECT seq FROM local_values WHERE id=?`, v.ID).Scan(&seq); err != nil {
						t.Fatal(err)
					}
				}
				date := ""
				switch change {
				case "update", "non-food update":
					v.Raw = `{"item":"coffee","kcal":40}`
				case "date":
					v.Date = "2026-11-09"
				case "timestamp":
					v.At = v.At.Add(time.Hour)
				case "op id":
					v.OpID = "new_op"
				case "variable":
					v.Variable = "Another food log"
				case "food to non-food":
					v.Food = false
				case "non-food to food":
					v.Food = true
				case "other date":
					date = "2026-11-09"
				}
				values := []LocalValue{v}
				if change == "delete" || change == "non-food delete" || change == "other date" {
					values = nil
				}
				if err := s.ImportLocal(ctx, values, date, testTime.Add(time.Hour), false); err != nil {
					t.Fatal(err)
				}
				after, err := s.LocalEvents(ctx, "food_import")
				if err != nil {
					t.Fatal(err)
				}
				want := 1
				if mode != "consumer" || change == "unchanged" || change == "other date" || change == "non-food update" || change == "non-food delete" {
					want = 0
				}
				if len(after)-len(before) != want {
					t.Fatalf("food events advanced by %d, want %d", len(after)-len(before), want)
				}
				if change != "insert" {
					var got int64
					if err := s.db.QueryRow(`SELECT seq FROM local_values WHERE id=?`, v.ID).Scan(&got); err != nil || got != seq {
						t.Fatalf("row sequence changed: %d -> %d: %v", seq, got, err)
					}
				}
			})
		}
	}
}

func TestImportFoodChangeEventAtomicity(t *testing.T) {
	for _, failure := range []string{"event write", "cursor write", "invalid batch"} {
		t.Run(failure, func(t *testing.T) {
			s := openConsumerTest(t)
			ctx := context.Background()
			v := localTestValue("external")
			v.RemoteID, v.Own = "external", false
			if err := s.ImportLocal(ctx, []LocalValue{v}, "", testTime, false); err != nil {
				t.Fatal(err)
			}
			before, err := s.LocalValues(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			v.Raw = `{"item":"changed","kcal":40}`
			values := []LocalValue{v}
			switch failure {
			case "event write":
				_, err = s.db.Exec(`CREATE TRIGGER reject_food_event BEFORE INSERT ON local_events WHEN NEW.stream='food_import' BEGIN SELECT RAISE(ABORT,'disk failure'); END`)
			case "cursor write":
				_, err = s.db.Exec(`CREATE TRIGGER reject_cursor BEFORE UPDATE ON import_cursor BEGIN SELECT RAISE(ABORT,'disk failure'); END`)
			case "invalid batch":
				broken := v
				broken.RemoteID = ""
				broken.At = v.At.Add(time.Minute)
				values = append(values, broken)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ImportLocal(ctx, values, "", testTime.Add(time.Hour), false); err == nil {
				t.Fatal("expected import failure")
			}
			after, err := s.LocalValues(ctx, "")
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("food survived failed transaction: %v", err)
			}
			events, err := s.LocalEvents(ctx, "food_import")
			if err != nil || len(events) != 1 {
				t.Fatalf("event survived failed transaction: %v %v", events, err)
			}
			var cursor string
			if err := s.db.QueryRow(`SELECT updated_at FROM import_cursor WHERE source='local:'`).Scan(&cursor); err != nil || cursor != stamp(testTime) {
				t.Fatalf("cursor survived failed transaction: %s %v", cursor, err)
			}
		})
	}
}
