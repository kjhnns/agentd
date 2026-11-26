package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

// Overlay replaces each template metric and period with the requested targets.
func protocolOverlayGoals(base, delta goals.Doc, inputs ...goals.Input) (goals.Doc, error) {
	input := goals.Input{}
	if len(inputs) > 0 {
		input = inputs[0]
	}
	if delta.Energy != nil {
		return goals.Doc{}, errors.New("an explicit energy request in the completing turn must be a target on metric kcal; leave document.energy out of that proposal")
	}
	if delta.Updated != "" || delta.TZ != "" || delta.Profile != nil || delta.EatingWindow != nil || delta.Notes != "" {
		return goals.Doc{}, errors.New("completing proposal must contain only schema, targets and metrics")
	}
	if err := protocolCheckProposalStructure(delta); err != nil {
		return goals.Doc{}, err
	}
	period := func(t goals.Target) string {
		if t.Period == "" {
			return "day"
		}
		return t.Period
	}
	targets := []goals.Target{}
	for _, target := range base.Targets {
		replaced := false
		for _, requested := range delta.Targets {
			if target.Metric == requested.Metric && period(target) == period(requested) {
				replaced = true
				break
			}
		}
		if !replaced {
			targets = append(targets, target)
		}
	}
	base.Targets = append(targets, delta.Targets...)
	base.Metrics = append(base.Metrics, delta.Metrics...)
	for i, target := range delta.Targets {
		if target.Metric != "kcal" {
			continue
		}
		value, ok := protocolGoalEnergy(base, target, input)
		if !ok {
			return goals.Doc{}, errors.New("explicit energy target cannot be resolved")
		}
		base.Targets[len(targets)+i].Value = goals.Value{Abs: &value}
	}
	for _, target := range base.Targets[len(targets):] {
		if target.Metric != "kcal" {
			continue
		}
		value := *target.Value.Abs
		if period(target) == "week" {
			value /= 7
		}
		base.Energy = &goals.Energy{Mode: "fixed", BaselineKcal: &value}
		break
	}
	return base, nil
}

func protocolRequestedGoalsSentence(delta, proposed goals.Doc) string {
	unchanged := func(requested goals.Target) bool {
		normalize := func(t goals.Target) goals.Target {
			if t.Period == "" {
				t.Period = "day"
			}
			if t.Kind == "range" {
				tolerance := goals.RangeTolerance(t)
				t.Tolerance = &tolerance
			}
			return t
		}
		for _, target := range proposed.Targets {
			if reflect.DeepEqual(normalize(requested), normalize(target)) {
				return true
			}
		}
		return false
	}
	changed := map[string]bool{}
	for _, target := range delta.Targets {
		if !unchanged(target) {
			changed[target.Metric] = true
		}
	}
	labels := []string{}
	seen := map[string]bool{}
	for _, target := range delta.Targets {
		if seen[target.Metric] || changed[target.Metric] {
			continue
		}
		seen[target.Metric] = true
		for _, metric := range goals.FixedMetrics() {
			if metric.ID == target.Metric {
				labels = append(labels, metric.Label)
			}
		}
		for _, metric := range delta.Metrics {
			if metric.ID == target.Metric {
				labels = append(labels, metric.Label)
			}
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return "I used your requested targets for " + strings.Join(labels, ", ") + "."
}

// Numeric energy bounds are repaired only after every structural rule passes.
func protocolCheckProposalStructure(doc goals.Doc) error {
	adjustable := map[string]bool{}
	finite := func(p *float64) bool { return p != nil && !math.IsNaN(*p) && !math.IsInf(*p, 0) }
	if doc.Energy != nil && finite(doc.Energy.BaselineKcal) {
		adjustable["energy.baseline_kcal"] = true
	}
	for i, target := range doc.Targets {
		if target.Metric == "kcal" && finite(target.Value.Abs) {
			adjustable[fmt.Sprintf("targets[%d].value.abs", i)] = true
		}
	}
	issues, _ := goals.Validate(doc)
	for _, issue := range issues {
		if issue.Code == "bounds" && adjustable[issue.Path] {
			continue
		}
		return fmt.Errorf("invalid document: %s: %s; the built-in metric ids are %s", issue.Path, issue.Message, protocolFixedMetricIDs())
	}
	// Equal labels need an explicit choice of measurement.
	for _, custom := range doc.Metrics {
		for _, fixed := range goals.FixedMetrics() {
			if strings.EqualFold(strings.TrimSpace(custom.Label), fixed.Label) {
				return &goalLabelCollision{fmt.Sprintf("Custom metric %q has label %q, which collides with built-in metric %q; use that built-in id for the same measurement, or choose a distinct label for a different measurement.", custom.ID, custom.Label, fixed.ID)}
			}
		}
	}
	return nil
}

type goalLabelCollision struct{ message string }

func (e *goalLabelCollision) Error() string { return e.message }

func protocolFixedMetricIDs() string {
	ids := []string{}
	for _, m := range goals.FixedMetrics() {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, ", ")
}

func (e *ProtocolExecutor) prepareGoalProposal(ctx context.Context, doc goals.Doc, raw json.RawMessage, revision *string, facts goals.Facts, message string, pasted bool, at time.Time) (*ProtocolGoalsProposal, string, string, error) {
	if err := protocolCheckProposalStructure(doc); err != nil {
		var collision *goalLabelCollision
		if pasted && errors.As(err, &collision) {
			return nil, err.Error(), "", nil
		}
		return nil, "", "", err
	}
	definitions, err := e.Service.local.db.ListMetricDefinitions(ctx)
	if err != nil {
		return nil, "", "", err
	}
	old := goals.Doc{Schema: goals.Schema}
	for _, m := range definitions {
		old.Metrics = append(old.Metrics, goals.Metric{ID: m.ID, Unit: m.Unit, Describe: m.Describe})
	}
	if issues := goals.CompatibleWith(old, doc); len(issues) > 0 {
		return nil, "", "", errors.New("custom metric meaning changed")
	}
	input, err := e.Service.protocolGoalInput(ctx, doc, at)
	if err != nil {
		return nil, "", "", err
	}
	effective, err := e.Service.protocolEffectiveGoalFacts(ctx, facts, doc, at)
	if err != nil {
		return nil, "", "", err
	}
	date, _ := time.Parse("2006-01-02", input.Date)
	line := protocolAdjustGoalEnergy(&doc, effective, input, message, pasted, date)
	if issues, _ := goals.Validate(doc); len(issues) > 0 {
		return nil, "", "", fmt.Errorf("invalid document: %s: %s", issues[0].Path, issues[0].Message)
	}
	if refusal, err := e.Service.protocolGoalsGuard(ctx, e.Service.local.db, doc, facts, message, pasted || line != "", input); err != nil || refusal != "" {
		return nil, refusal, "", err
	}
	raw, err = json.Marshal(doc)
	if err != nil {
		return nil, "", "", err
	}
	p := &ProtocolGoalsProposal{Type: "goals_proposal", ID: newID("gp_"), BaseRevision: revision, Document: raw, Summary: goals.Summary(doc), CreatedAt: e.Service.o.Now()}
	return p, line, input.Date, nil
}

// Adjust proposals before display. Saves still check the exact displayed document.
func protocolAdjustGoalEnergy(doc *goals.Doc, facts goals.Facts, input goals.Input, message string, pasted bool, at time.Time) string {
	complete := goals.Basis(facts).Complete
	if !complete && !pasted {
		if doc.Energy != nil && !goalHasNumber(message, *doc.Energy.BaselineKcal) {
			return ""
		}
		for _, target := range doc.Targets {
			if target.Metric == "kcal" {
				value, ok := protocolGoalEnergy(*doc, target, input)
				if !ok || !goalHasNumber(message, value) {
					return ""
				}
			}
		}
	}
	minimum := protocolGoalMinimum(*doc, facts, at)
	type adjustment struct {
		quantity, bound string
		value           float64
	}
	adjustments := []adjustment{}
	rangeLines := []string{}
	clamp := func(value, low, high, days float64, quantity string) float64 {
		adjusted := math.Max(low, math.Min(high, value))
		if adjusted == value {
			return value
		}
		bound := "lowest"
		if value > high {
			bound = "highest"
		}
		adjustments = append(adjustments, adjustment{quantity, bound, adjusted / days})
		return adjusted
	}
	original := *doc
	doc.Targets = append([]goals.Target(nil), doc.Targets...)
	if doc.Energy != nil {
		low := 800.0
		if complete {
			low = minimum
		}
		value := clamp(*doc.Energy.BaselineKcal, low, 6000, 1, "energy baseline")
		energy := *doc.Energy
		energy.BaselineKcal = &value
		doc.Energy = &energy
	}
	for i, target := range doc.Targets {
		if target.Metric != "kcal" {
			continue
		}
		value, ok := protocolGoalEnergy(*doc, target, input)
		if !ok {
			continue
		}
		days := 1.0
		if target.Period == "week" {
			days = 7
		}
		low := minimum * days
		high := 8000 * days
		originalValue, _ := protocolGoalEnergy(original, target, input)
		if original.Energy != nil && *original.Energy.BaselineKcal == originalValue/days {
			high = 6000 * days
		}
		quantity := "daily energy target"
		if days == 7 {
			quantity = "weekly energy target (daily equivalent)"
		}
		adjusted := clamp(value, low, high, days, quantity)
		if adjusted == value && originalValue != adjusted {
			bound := "lowest"
			if originalValue > adjusted {
				bound = "highest"
			}
			adjustments = append(adjustments, adjustment{quantity, bound, adjusted / days})
		}
		if adjusted != value || originalValue != adjusted {
			doc.Targets[i].Value = goals.Value{Abs: &adjusted}
		}
		if target.Kind == "range" {
			tolerance := goals.RangeTolerance(target)
			rangeHigh := 8000 * days
			_, narrowed := goals.ClampEnergyRange(adjusted, tolerance, low, rangeHigh)
			doc.Targets[i].Tolerance = &narrowed
			if narrowed != tolerance && adjusted == value && originalValue == adjusted {
				period := "day"
				if days == 7 {
					period = "week"
				}
				rangeLines = append(rangeLines, fmt.Sprintf("I narrowed the range so that it stays inside the allowed limits: %.0f to %.0f kcal per %s. The centre stayed at %.0f kcal per %s.", math.Round(adjusted*(1-narrowed)/10)*10, math.Round(adjusted*(1+narrowed)/10)*10, period, adjusted, period))
			}
		}
	}
	lines := []string{}
	seen := map[adjustment]bool{}
	for _, a := range adjustments {
		for _, other := range adjustments {
			if a.bound == other.bound && a.value == other.value &&
				(a.quantity == "energy baseline" && other.quantity != a.quantity ||
					other.quantity == "energy baseline" && a.quantity != other.quantity) {
				a.quantity = "energy target"
				break
			}
		}
		if !seen[a] {
			lines = append(lines, fmt.Sprintf("The %s %s I can propose for you is %.0f kcal per day. I used that.", a.bound, a.quantity, a.value))
			seen[a] = true
		}
	}
	for _, line := range rangeLines {
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, " ")
}
