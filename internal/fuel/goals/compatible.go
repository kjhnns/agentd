package goals

import "fmt"

// CompatibleWith checks retained custom ids for changes to their unit or meaning.
// Validate checks each document separately. The caller supplies stored definitions.
func CompatibleWith(old, next Doc) []Issue {
	previous := make(map[string]Metric, len(old.Metrics))
	for _, m := range old.Metrics {
		previous[m.ID] = m
	}
	var issues []Issue
	for i, m := range next.Metrics {
		prior, exists := previous[m.ID]
		if !exists {
			continue
		}
		if m.Unit != prior.Unit {
			issues = append(issues, Issue{fmt.Sprintf("metrics[%d].unit", i), "immutable", "A custom metric's unit cannot change; use a new id."})
		}
		if m.Describe != prior.Describe {
			issues = append(issues, Issue{fmt.Sprintf("metrics[%d].describe", i), "immutable", "A custom metric's description cannot change; use a new id."})
		}
	}
	return issues
}
