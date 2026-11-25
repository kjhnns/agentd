package goals

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestResolveSafetyFacts(t *testing.T) {
	at := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, date string
		stated     *float64
		rows       []WeightObservation
		want       *float64
	}{
		{"absent", "", nil, nil, nil},
		{"statement", "2026-09-30", number(80), nil, number(80)},
		{"older statement", "2026-09-30", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100}}, number(100)},
		{"newer statement", "2026-10-01", number(80), []WeightObservation{{RecordDate: "2026-09-30", KG: 100}}, number(80)},
		{"date tie", "2026-10-01", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100}}, number(100)},
		{"undated statement", "", number(80), []WeightObservation{{RecordDate: "2026-09-30", KG: 100}}, number(100)},
		{"no statement", "", nil, []WeightObservation{{RecordDate: "2026-10-01", KG: 100}}, number(100)},
		{"deleted", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100, Deleted: true}}, number(80)},
		{"future", "", number(80), []WeightObservation{{RecordDate: "2026-10-02", KG: 100}}, number(80)},
		{"lower bound", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 30}}, number(30)},
		{"upper bound", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 300}}, number(300)},
		{"outside bounds", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 29.9}, {RecordDate: "2026-10-01", KG: 300.1}}, number(80)},
		{"nonfinite", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: math.NaN()}, {RecordDate: "2026-10-01", KG: math.Inf(1)}}, number(80)},
		{"measurement order", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100}, {RecordDate: "2026-09-01", KG: 50}}, number(100)},
		{"creation tie break", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100, CreatedAt: at}, {RecordDate: "2026-10-01", KG: 50, CreatedAt: at.Add(-time.Hour)}}, number(100)},
		{"id tie break", "", number(80), []WeightObservation{{RecordDate: "2026-10-01", KG: 100, ID: "b"}, {RecordDate: "2026-10-01", KG: 50, ID: "a"}}, number(100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				rows := append([]WeightObservation(nil), tc.rows...)
				if reverse {
					for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
						rows[i], rows[j] = rows[j], rows[i]
					}
				}
				f := Facts{WeightKG: tc.stated, WeightDate: tc.date, Weights: rows}
				got := ResolveSafetyFacts(f, "2026-10-01")
				if !reflect.DeepEqual(got.WeightKG, tc.want) {
					t.Fatalf("weight %v want %v", got.WeightKG, tc.want)
				}
				if f.WeightKG != tc.stated || f.WeightDate != tc.date {
					t.Fatal("mutated statements")
				}
			}
		})
	}
}

func TestWeightProvenanceEvaluation(t *testing.T) {
	for _, period := range []string{"day", "week"} {
		for _, kind := range []string{"cap", "range", "floor"} {
			t.Run(period+"/"+kind, func(t *testing.T) {
				facts := Facts{Sex: fp("male"), AgeYears: fp(40), HeightCM: fp(180.0), WeightKG: fp(80.0), Activity: fp("moderate"), WeightDate: "2026-09-30"}
				rows := []WeightObservation{{KG: 100, RecordDate: "2026-10-01"}}
				doc := Doc{Schema: Schema, SafetyFacts: &facts, Targets: []Target{{Metric: "kcal", Kind: kind, Period: period, Value: Value{PerKg: number(10)}}}}
				for _, inFacts := range []bool{false, true} {
					in := Input{Date: "2026-10-01", Weights: rows}
					if inFacts {
						facts.Weights = rows
						in.Weights = nil
					}
					state := Evaluate(doc, in).States[0]
					want := 2250.0
					if period == "week" {
						want *= 7
					}
					if state.Target == nil || *state.Target != want || !state.AdjustedForSafety {
						t.Fatalf("%+v want %g", state, want)
					}
					raw, err := json.Marshal(doc)
					if err != nil {
						t.Fatal(err)
					}
					plain := doc
					plain.SafetyFacts = nil
					expected, _ := json.Marshal(plain)
					if string(raw) != string(expected) {
						t.Fatal("runtime provenance leaked into document")
					}
				}
			})
		}
	}
}
