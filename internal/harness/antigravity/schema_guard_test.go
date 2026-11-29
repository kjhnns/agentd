package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// Errors never echo model-controlled text: an unexpected property name or a
// key under additionalProperties stays out of the message (r203 MEDIUM).
func TestValidateErrorsCarryNoAnswerText(t *testing.T) {
	closed := `{"type":"object","properties":{"a":{"type":"integer"}},"additionalProperties":false}`
	open := `{"type":"object","additionalProperties":{"type":"integer"}}`
	for _, tc := range []struct{ schema, answer string }{
		{closed, `{"PRIVATE_USER_TEXT":0}`},
		{open, `{"PRIVATE_USER_TEXT":"x"}`},
	} {
		err := Validate([]byte(tc.schema), []byte(tc.answer))
		if err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("error %v", err)
		}
	}
}

// Unsupported keywords are rejected before a turn runs; Fuel's real unified
// schema passes.
func TestCheckSchemaKeywords(t *testing.T) {
	for _, bad := range []string{
		`{"type":"object","patternProperties":{"x":{}}}`,
		`{"type":"object","properties":{"a":{"not":{"type":"string"}}}}`,
		`{"type":"array","prefixItems":[{"type":"string"}]}`,
		`{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}}}`,
		`{"type":"string","pattern":"("}`,
	} {
		if err := CheckSchema([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		turn := Turn{Prompt: "p", Schema: json.RawMessage(bad)}
		var te *TurnError
		if err := ValidateTurn(turn); !errors.As(err, &te) || te.Class != ClassBadRequest {
			t.Fatalf("turn with %s: %v", bad, err)
		}
	}
	fuel, err := os.ReadFile("testdata/fuel-unified-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSchema(fuel); err != nil {
		t.Fatalf("fuel schema rejected: %v", err)
	}
}

// A branching recursive schema hits the work budget fast instead of running
// exponentially, and a cancelled context stops validation.
func TestValidateBudgetAndCancel(t *testing.T) {
	branch := `{"type":"object","properties":{"c":{"$ref":"#/$defs/n"}}}`
	schema := `{"$defs":{"n":{"anyOf":[` + branch + `,` + branch + `,` + branch + `]}},"$ref":"#/$defs/n"}`
	// 40 levels of three branches each, and the leaf fails every branch: 3^40
	// visits without a budget.
	answer := strings.Repeat(`{"c":`, 40) + `5` + strings.Repeat("}", 40)
	start := time.Now()
	err := Validate([]byte(schema), []byte(answer))
	if !errors.Is(err, errBudget) || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ValidateContext(ctx, []byte(schema), []byte(answer)); err == nil {
		t.Fatal("cancelled validation passed")
	}
}
