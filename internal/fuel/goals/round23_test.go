package goals

import (
	"encoding/json"
	"testing"
)

// Historical evaluation uses current statements and date-limited observations.
func TestRound23HistoricalStatements(t *testing.T) {
	for _, tc := range []struct {
		name, date, statementDate string
		stated                    *float64
		rows                      []WeightObservation
		want                      *float64
	}{
		{"current statement on historical day", "2026-11-20", "2026-11-25", fp(80.0), []WeightObservation{{RecordDate: "2026-11-20", KG: 100}}, fp(2020.0)},
		{"future measurement excluded", "2026-11-25", "2026-11-23", fp(80.0), []WeightObservation{{RecordDate: "2026-11-26", KG: 100}}, fp(2020.0)},
		{"future measurement becomes eligible", "2026-11-26", "2026-11-23", fp(80.0), []WeightObservation{{RecordDate: "2026-11-26", KG: 100}}, fp(2250.0)},
		{"delete only measurement without statement", "2026-11-25", "", nil, []WeightObservation{{RecordDate: "2026-11-25", KG: 100, Deleted: true}}, nil},
		{"unsupported only measurement without statement", "2026-11-25", "", nil, []WeightObservation{{RecordDate: "2026-11-25", KG: 20}}, nil},
	} {
		for _, period := range []string{"day", "week"} {
			t.Run(tc.name+"/"+period, func(t *testing.T) {
				facts := Facts{Sex: fp("male"), AgeYears: fp(40), HeightCM: fp(180.0), Activity: fp("moderate"), WeightKG: tc.stated, WeightDate: tc.statementDate, Weights: tc.rows}
				doc := Doc{Schema: Schema, SafetyFacts: &facts, Targets: []Target{{Metric: "kcal", Kind: "cap", Period: period, Value: Value{PerKg: fp(10.0)}}}}
				before, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				st := Evaluate(doc, Input{Date: tc.date}).States[0]
				if tc.want == nil {
					if st.Target != nil || st.Unresolved != "no_weight" || st.AdjustedForSafety {
						t.Fatalf("state=%+v", st)
					}
				} else {
					want := *tc.want
					if period == "week" {
						want *= 7
					}
					if st.Target == nil || *st.Target != want || !st.AdjustedForSafety {
						t.Fatalf("state=%+v want=%g", st, want)
					}
				}
				after, err := json.Marshal(doc)
				if err != nil || string(before) != string(after) {
					t.Fatal("evaluation changed document", err)
				}
			})
		}
	}
}
