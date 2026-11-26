package turnproto

import (
	"fmt"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

func TestGoalsRound33IntegralAge(t *testing.T) {
	for _, tc := range []struct {
		value        string
		valid, minor bool
	}{
		{"16", true, true}, {"16.0", true, true}, {"16e0", true, true}, {"1.6e1", true, true}, {"160e-1", true, true},
		{"0.0", true, true}, {"17e0", true, true}, {"18.0", true, false}, {"100e0", true, false},
		{"16.5", false, false}, {"16.00000000000000001", false, false}, {`"16"`, false, false}, {"null", true, false}, {"[]", false, false}, {"{}", false, false}, {"true", false, false}, {"101.0", false, false}, {"-1e0", false, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"context_id":"cx_test","clinical_topic":false,"reply":"","operations":[{"op_id":"facts","kind":"goal_facts","payload":{"facts":{"aim":null,"sex":null,"age_years":%s,"height_cm":null,"weight_kg":null,"activity":null,"training_minutes_week":4.5e1,"pace":null,"diet":null,"constraints":null,"notes":null}}}]}`, tc.value))
			_, got := goals.MinorEvidence(raw, 2026)
			if got != tc.minor {
				t.Fatalf("minor=%t", got)
			}
			a, err := DecodeGoals(raw)
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if err == nil && *a.Operations[0].Payload.Facts.TrainingMinutesWeek != 45 {
				t.Fatal("training minutes not normalized")
			}
		})
	}
}

func TestGoalsRound33SparseExactNumbers(t *testing.T) {
	for _, value := range []string{"2010.0", "2010e0", "2010.00000000000000001"} {
		t.Run(value, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"schema":"fuel.goals/1","profile":{"birth_year":%s,"height_cm":null},"energy":null}`, value))
			got := string(sparseGoalsChat(raw))
			want := fmt.Sprintf(`{"profile":{"birth_year":%s},"schema":"fuel.goals/1"}`, value)
			if got != want {
				t.Fatalf("got %s want %s", got, want)
			}
		})
	}
}
