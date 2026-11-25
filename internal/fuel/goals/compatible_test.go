package goals

import (
	"reflect"
	"testing"
)

func TestCompatibleWith(t *testing.T) {
	original := Metric{ID: "x_nuts_g", Label: "Nuts", Unit: "g", Describe: "Tree nuts only."}
	label, unit, describe, both, whitespace, added := original, original, original, original, original, original
	label.Label = "Tree nuts"
	unit.Unit = "mg"
	describe.Describe = "Peanuts too."
	both.Unit, both.Describe = unit.Unit, describe.Describe
	whitespace.Describe += " "
	added.ID, added.Unit, added.Describe = "x_new", unit.Unit, describe.Describe
	for _, tc := range []struct {
		name      string
		old, next []Metric
		paths     []string
	}{
		{"empty", nil, nil, nil},
		{"unchanged", []Metric{original}, []Metric{original}, nil},
		{"label", []Metric{original}, []Metric{label}, nil},
		{"unit", []Metric{original}, []Metric{unit}, []string{"metrics[0].unit"}},
		{"describe", []Metric{original}, []Metric{describe}, []string{"metrics[0].describe"}},
		{"both", []Metric{original}, []Metric{both}, []string{"metrics[0].unit", "metrics[0].describe"}},
		{"exact_description", []Metric{original}, []Metric{whitespace}, []string{"metrics[0].describe"}},
		{"removed", []Metric{original}, nil, nil},
		{"added", nil, []Metric{added}, nil},
		{"new_id", []Metric{original}, []Metric{added}, nil},
		{"reordered", []Metric{original, added}, []Metric{added, label}, nil},
		{"new_document_path", []Metric{original}, []Metric{added, both}, []string{"metrics[1].unit", "metrics[1].describe"}},
		{"multiple_ids", []Metric{original, added}, []Metric{{ID: added.ID, Unit: "g", Describe: added.Describe}, unit}, []string{"metrics[0].unit", "metrics[1].unit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, next := Doc{Schema: Schema, Metrics: tc.old}, Doc{Schema: Schema, Metrics: tc.next}
			beforeOld, beforeNext := append([]Metric(nil), old.Metrics...), append([]Metric(nil), next.Metrics...)
			var paths []string
			for _, issue := range CompatibleWith(old, next) {
				paths = append(paths, issue.Path)
				if issue.Code != "immutable" || issue.Message == "" {
					t.Fatalf("issue=%+v", issue)
				}
			}
			if !reflect.DeepEqual(paths, tc.paths) {
				t.Fatalf("paths=%v want=%v", paths, tc.paths)
			}
			if !reflect.DeepEqual(old.Metrics, beforeOld) || !reflect.DeepEqual(next.Metrics, beforeNext) {
				t.Fatal("compatibility check changed input")
			}
		})
	}
}
