package turnproto

import (
	"encoding/json"
	"github.com/kjhnns/agentd/internal/fuel/goals"
)

const GoalsProfile = "goals/1"

type GoalsAnswer struct {
	ContextID     string           `json:"context_id"`
	ClinicalTopic bool             `json:"clinical_topic"`
	Operations    []GoalsOperation `json:"operations"`
	Reply         string           `json:"reply"`
}

type GoalsOperation struct {
	OpID    string       `json:"op_id"`
	Kind    string       `json:"kind"`
	Payload GoalsPayload `json:"payload"`
}

type GoalsPayload struct {
	Facts        *goals.Facts    `json:"facts,omitempty"`
	Fact         string          `json:"fact,omitempty"`
	Question     string          `json:"question,omitempty"`
	BaseRevision *string         `json:"base_revision,omitempty"`
	Document     json.RawMessage `json:"document,omitempty"`
	ProposalID   string          `json:"proposal_id,omitempty"`
}

// GoalsSchema is independent of food operations and account metrics.
func GoalsSchema() map[string]any {
	text := func(n int) fields { return fields{"type": "string", "minLength": 0, "maxLength": n} }
	sex := enum("", "male", "female")
	sex["minLength"] = 0
	facts := obj(fields{
		"aim":       nullable(enum("lose", "maintain", "gain", "performance", "health")),
		"sex":       nullable(sex),
		"age_years": nullable(integer(0, 100)),
		"height_cm": nullable(number(120, 230)), "weight_kg": nullable(number(30, 300)),
		"activity":              nullable(enum("sedentary", "light", "moderate", "high")),
		"training_minutes_week": nullable(integer(0, 10080)), "pace": nullable(enum("slow", "normal", "fast")),
		"diet": nullable(text(500)), "constraints": nullable(text(500)), "notes": nullable(text(500)),
	})
	op := func(kind string, payload fields) fields {
		return obj(fields{"op_id": str(64), "kind": enum(kind), "payload": payload})
	}
	return obj(fields{
		"context_id": str(128), "clinical_topic": fields{"type": "boolean"}, "reply": text(500),
		"operations": array(fields{"anyOf": []any{
			op("goal_facts", obj(fields{"facts": facts})),
			op("ask", obj(fields{"fact": enum("aim", "sex", "age_years", "height_cm", "weight_kg", "activity", "pace"), "question": str(500)})),
			op("propose_goals", obj(fields{"base_revision": nullable(str(128)), "document": goalsProposalSchema()})),
			op("accept_proposal", obj(fields{"proposal_id": str(128)})),
		}}, 0, 3),
	})
}

// DecodeGoals checks the provider envelope before decoding typed operations.
func DecodeGoals(raw []byte) (GoalsAnswer, error) {
	var a GoalsAnswer
	v, err := parse(raw)
	if err != nil {
		return a, err
	}
	if err = check(v, GoalsSchema(), fields{}, "$"); err != nil {
		return a, err
	}
	if err = json.Unmarshal(goals.NormalizeIntegralNumbers(raw), &a); err != nil {
		return a, err
	}
	for i := range a.Operations {
		p := &a.Operations[i].Payload
		if len(p.Document) > 0 {
			p.Document = sparseGoalsChat(p.Document)
		}
	}
	return a, nil
}

// Keep exact numbers while removing the provider's nullable document fields.
func sparseGoalsChat(raw json.RawMessage) json.RawMessage {
	v, _ := parse(raw)
	var clean func(any)
	clean = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, value := range x {
				if value == nil {
					delete(x, k)
				} else {
					clean(value)
				}
			}
		case []any:
			for _, value := range x {
				clean(value)
			}
		}
	}
	clean(v)
	b, _ := json.Marshal(v)
	return b
}

// Goals chat accepts energy numbers for code to clamp before proposing them.
func goalsProposalSchema() fields {
	schema := goalsSchema()
	energy := schema["properties"].(fields)["energy"].(fields)
	energy["properties"].(fields)["baseline_kcal"] = number(0, 7000000)
	return schema
}
