package fuel

import (
	"strings"
	"testing"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

// Live runs 2026-11-25: without the list of built-in ids the model wrote
// "protein", "fiber", "energy" and "sugar" (the turn failed after the repair)
// or defined custom copies "x_fibre" and "x_caffeine" (two fibre lines; a
// custom copy is never measured from the log).
func TestGoalProposalNamesBuiltInMetrics(t *testing.T) {
	abs := func(v float64) goals.Value { return goals.Value{Abs: &v} }
	guessed := goals.Doc{Schema: goals.Schema, Targets: []goals.Target{{Metric: "protein", Kind: "floor", Value: abs(110), Period: "day"}}}
	err := protocolCheckProposalStructure(guessed)
	if err == nil || !strings.Contains(err.Error(), "protein_g") || !strings.Contains(err.Error(), "fiber_g") {
		t.Fatalf("an unknown id must come back with the built-in ids for the repair: %v", err)
	}
	copyOfFixed := goals.Doc{Schema: goals.Schema,
		Metrics: []goals.Metric{{ID: "x_fibre", Label: "fibre", Unit: "g", Describe: "Dietary fibre consumed"}},
		Targets: []goals.Target{{Metric: "x_fibre", Kind: "floor", Value: abs(30), Period: "day"}}}
	err = protocolCheckProposalStructure(copyOfFixed)
	if err == nil || !strings.Contains(err.Error(), `"fiber_g"`) {
		t.Fatalf("a custom copy of a built-in metric must be refused with its id: %v", err)
	}
	custom := goals.Doc{Schema: goals.Schema,
		Metrics: []goals.Metric{{ID: "x_alcoholic_drinks", Label: "Alcoholic drinks", Unit: "count", Describe: "Number of alcoholic drinks"}},
		Targets: []goals.Target{{Metric: "x_alcoholic_drinks", Kind: "cap", Value: abs(4), Period: "week"}, {Metric: "fiber_g", Kind: "floor", Value: abs(30), Period: "day"}}}
	if err = protocolCheckProposalStructure(custom); err != nil {
		t.Fatalf("a real custom metric next to a built-in one is fine: %v", err)
	}
	if !strings.Contains(ProtocolGoalsInstructions, "fixed_metrics") {
		t.Fatal("the instructions must point the model at fixed_metrics")
	}
}
