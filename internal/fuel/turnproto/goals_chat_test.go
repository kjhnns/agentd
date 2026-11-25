package turnproto

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestGoalsSchemaIsolationAndDecode(t *testing.T) {
	valid := `{"context_id":"cx_test","clinical_topic":false,"reply":"","operations":[{"op_id":"ask","kind":"ask","payload":{"fact":"aim","question":"What is your aim?"}}]}`
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"ask", valid, true},
		{"food", strings.Replace(valid, `"kind":"ask"`, `"kind":"add"`, 1), false},
		{"unknown fact", strings.Replace(valid, `"fact":"aim"`, `"fact":"language"`, 1), false},
		{"unknown key", strings.Replace(valid, `"reply":""`, `"reply":"","command":"write"`, 1), false},
		{"duplicate key", strings.Replace(valid, `"reply":""`, `"reply":"","reply":"twice"`, 1), false},
		{"trailing", valid + ` {}`, false},
		{"accept", `{"context_id":"cx_test","clinical_topic":false,"reply":"","operations":[{"op_id":"accept","kind":"accept_proposal","payload":{"proposal_id":"gp_test"}}]}`, true},
		{"empty accept", `{"context_id":"cx_test","clinical_topic":false,"reply":"","operations":[{"op_id":"accept","kind":"accept_proposal","payload":{"proposal_id":""}}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeGoals([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
		})
	}
	first, _ := json.Marshal(GoalsSchema())
	second, _ := json.Marshal(GoalsSchema())
	if !bytes.Equal(first, second) {
		t.Fatal("unstable schema")
	}
	for _, kind := range []string{`"add"`, `"fix"`, `"remove"`, `"move"`, `"relog"`, `"plan"`, `"save_dishes"`} {
		if bytes.Contains(first, []byte(kind)) {
			t.Fatal("food operation in goals schema", kind)
		}
	}
	for _, profile := range []Profile{Minimum} {
		if _, err := Decode([]byte(valid), profile, nil); err == nil {
			t.Fatal("food decoder accepted goals envelope")
		}
	}
}

func TestGoalsFactsWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		valid bool
	}{{"declined", "", true}, {"male", "male", true}, {"female", "female", true}, {"absent", nil, true}, {"other", "other", false}, {"number", 3, false}} {
		t.Run(tc.name, func(t *testing.T) {
			facts := map[string]any{}
			for _, key := range []string{"aim", "sex", "age_years", "height_cm", "weight_kg", "activity", "training_minutes_week", "pace", "diet", "constraints", "notes"} {
				facts[key] = nil
			}
			facts["sex"] = tc.value
			raw, _ := json.Marshal(map[string]any{"context_id": "cx_test", "clinical_topic": false, "reply": "", "operations": []any{map[string]any{"op_id": "facts", "kind": "goal_facts", "payload": map[string]any{"facts": facts}}}})
			a, err := DecodeGoals(raw)
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if tc.valid && tc.value == "" && (a.Operations[0].Payload.Facts.Sex == nil || *a.Operations[0].Payload.Facts.Sex != "") {
				t.Fatal("decline lost")
			}
		})
	}
}

func TestRound26EnergySchemaBounds(t *testing.T) {
	for _, value := range []float64{0, 900, 6000, 9000} {
		goalsDoc := goalsProposalSchema()
		foodDoc := goalsSchema()
		chat := goalsDoc["properties"].(fields)["energy"].(fields)["properties"].(fields)["baseline_kcal"].(fields)
		food := foodDoc["properties"].(fields)["energy"].(fields)["properties"].(fields)["baseline_kcal"].(fields)
		if err := check(json.Number(strconv.FormatFloat(value, 'f', -1, 64)), chat, fields{}, "baseline"); err != nil {
			t.Fatal(value, err)
		}
		if err := check(json.Number(strconv.FormatFloat(value, 'f', -1, 64)), food, fields{}, "baseline"); (err == nil) != (value >= 800 && value <= 6000) {
			t.Fatal("food schema changed", value, err)
		}
	}
}
