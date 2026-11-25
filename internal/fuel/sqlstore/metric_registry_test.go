package sqlstore

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestMetricRegistryFirstDefinitionAndConflicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		unit, describe string
		conflict       bool
	}{
		{"identical", "g", "Tree nuts", false}, {"unit", "mg", "Tree nuts", true},
		{"meaning", "g", "All nuts", true}, {"both", "servings", "All nuts", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := turnStore(t)
			first := MetricDefinition{"x_nuts_g", "g", "Tree nuts", testTime}
			stored, err := s.RegisterMetric(ctx, first)
			if err != nil || !stored.FirstSeen.Equal(first.FirstSeen) {
				t.Fatalf("first %+v %v", stored, err)
			}
			s = reopenTurnStore(t, s, path)
			next := MetricDefinition{first.ID, tc.unit, tc.describe, testTime.Add(time.Hour)}
			got, err := s.RegisterMetric(ctx, next)
			var conflict *MetricConflictError
			if errors.As(err, &conflict) != tc.conflict {
				t.Fatalf("conflict %+v %v", got, err)
			}
			if !tc.conflict && (err != nil || !reflect.DeepEqual(got, stored)) {
				t.Fatalf("definition changed %+v %v", got, err)
			}
			if tc.conflict && (!errors.Is(err, ErrConflict) || conflict.ID != first.ID || !reflect.DeepEqual(conflict.Stored, stored)) {
				t.Fatalf("typed conflict %+v %v", conflict, err)
			}
			definitions, err := s.ListMetricDefinitions(ctx)
			if err != nil || len(definitions) != 1 || !reflect.DeepEqual(definitions[0], stored) {
				t.Fatalf("registry %+v %v", definitions, err)
			}
		})
	}
}

func TestMetricRegistryRequiredFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*MetricDefinition)
	}{
		{"id", func(m *MetricDefinition) { m.ID = "" }}, {"unit", func(m *MetricDefinition) { m.Unit = "" }},
		{"describe", func(m *MetricDefinition) { m.Describe = "" }}, {"time", func(m *MetricDefinition) { m.FirstSeen = time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			m := MetricDefinition{"x_nuts_g", "g", "Tree nuts", testTime}
			tc.change(&m)
			if _, err := s.RegisterMetric(context.Background(), m); err == nil || count(t, s, "metric_registry") != 0 {
				t.Fatalf("invalid definition %v", err)
			}
		})
	}
}

func TestMetricConflictRollsBackWholeTurn(t *testing.T) {
	ctx := context.Background()
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "within batch", true: "stored"}[existing], func(t *testing.T) {
			s, path := turnStore(t)
			mustAdmit(t, s, "t")
			first := MetricDefinition{"x_nuts_g", "g", "Tree nuts", testTime}
			c := TurnCommit{At: testTime, Outcome: []byte(`{}`), Metrics: []MetricDefinition{{"x_other", "g", "Other", testTime}, first}}
			if existing {
				if _, err := s.RegisterMetric(ctx, first); err != nil {
					t.Fatal(err)
				}
			}
			changed := first
			changed.Unit = "mg"
			c.Metrics = append(c.Metrics, changed)
			if _, err := s.CommitTurn(ctx, "t", c); !errors.Is(err, ErrConflict) {
				t.Fatalf("conflict %v", err)
			}
			s = reopenTurnStore(t, s, path)
			want := 0
			if existing {
				want = 1
			}
			if count(t, s, "metric_registry") != want || count(t, s, "turn_receipts") != 0 {
				t.Fatal("partial registry commit")
			}
		})
	}
}
