package turnproto

import (
	"fmt"
	"testing"
)

func TestGoalsEvidenceAgeNumbers(t *testing.T) {
	for _, tc := range []struct {
		value string
		minor bool
	}{
		{"0", true}, {"16", true}, {"17", true}, {"18", false}, {"100", false}, {"101", false}, {"-1", false}, {"16.5", false}, {`"16"`, false}, {"null", false}, {"true", false}, {"{}", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"operations":[{"kind":"accept_proposal","payload":{}},{"kind":"goal_facts","payload":{"facts":{"age_years":%s,"height_cm":"invalid"}}}]}`, tc.value))
			a := GoalsEvidence(raw)
			if len(a.Operations) != 2 {
				t.Fatal(a)
			}
			got := a.Operations[1].Payload.Facts != nil
			if got != tc.minor {
				t.Fatalf("minor=%t want=%t", got, tc.minor)
			}
			if _, err := DecodeGoals(raw); err == nil {
				t.Fatal("invalid envelope accepted")
			}
		})
	}
}
