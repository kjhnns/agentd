package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestPlanSelectionAndFrozenRestart(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		meals    int
		explicit string
		want     string
		wantErr  error
	}{
		{"none", 0, "", "", sql.ErrNoRows}, {"unique", 1, "", "p0", nil}, {"ambiguous", 2, "", "", ErrPlanAmbiguous},
		{"explicit", 2, "p1", "p1", nil}, {"missing", 1, "absent", "", sql.ErrNoRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := turnStore(t)
			comparison := testPlan("comparison")
			comparison.Consumable = false
			if err := s.CreatePlan(ctx, comparison); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.meals; i++ {
				if err := s.CreatePlan(ctx, testPlan(fmt.Sprintf("p%d", i))); err != nil {
					t.Fatal(err)
				}
			}
			s = reopenTurnStore(t, s, path)
			selected, err := s.SelectPlan(ctx, tc.explicit)
			if !errors.Is(err, tc.wantErr) || selected.ID != tc.want {
				t.Fatalf("select %+v %v", selected, err)
			}
			list, err := s.ListPlans(ctx)
			if err != nil || len(list) != tc.meals+1 {
				t.Fatalf("list %+v %v", list, err)
			}
			if tc.want == "" {
				return
			}
			original := testPlan(tc.want)
			if !bytes.Equal(selected.Items, original.Items) || !bytes.Equal(selected.Metadata, original.Metadata) || selected.Version != original.Version {
				t.Fatal("frozen bytes changed")
			}
			changed := original
			changed.Items = json.RawMessage(`[{"name":"different"}]`)
			if err = s.CreatePlan(ctx, changed); !errors.Is(err, ErrConflict) {
				t.Fatalf("replacement: %v", err)
			}
			items, err := s.ConsumePlan(ctx, PlanSelection{selected.ID, selected.Version}, testTime.Add(500*24*time.Hour))
			if err != nil || !bytes.Equal(items, original.Items) {
				t.Fatalf("consume: %s %v", items, err)
			}
			s = reopenTurnStore(t, s, path)
			items, err = s.ConsumePlan(ctx, PlanSelection{selected.ID, selected.Version}, testTime.Add(501*24*time.Hour))
			var ce *PlanConsumedError
			if !errors.As(err, &ce) || len(items) != 0 || ce.ID != selected.ID {
				t.Fatalf("second consume: %s %v", items, err)
			}
			got, err := s.GetPlan(ctx, selected.ID)
			if err != nil || got.ConsumedAt == nil || !bytes.Equal(got.Items, original.Items) {
				t.Fatalf("stored %+v %v", got, err)
			}
		})
	}
}

func TestPlanValidationAndConsumptionRules(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(*Plan)
	}{
		{"id", func(p *Plan) { p.ID = "" }}, {"version", func(p *Plan) { p.Version = "" }},
		{"time", func(p *Plan) { p.CreatedAt = time.Time{} }}, {"items", func(p *Plan) { p.Items = json.RawMessage(`{`) }},
		{"object", func(p *Plan) { p.Items = json.RawMessage(`{}`) }}, {"null", func(p *Plan) { p.Items = json.RawMessage(`null`) }},
		{"empty", func(p *Plan) { p.Items = json.RawMessage(`[]`) }}, {"metadata", func(p *Plan) { p.Metadata = json.RawMessage(`{`) }},
		{"consumed", func(p *Plan) { p.ConsumedAt = consumerPtr(testTime) }}, {"consumer", func(p *Plan) { p.ConsumedBy = "t" }},
	} {
		t.Run("create/"+tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			p := testPlan("p")
			tc.change(&p)
			if err := s.CreatePlan(ctx, p); err == nil || count(t, s, "plans") != 0 {
				t.Fatalf("invalid accepted: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		name       string
		sel        PlanSelection
		at         time.Time
		comparison bool
	}{
		{"version", PlanSelection{"p", "wrong"}, testTime, false}, {"missing", PlanSelection{"absent", "v1"}, testTime, false},
		{"zero time", PlanSelection{"p", "v1"}, time.Time{}, false}, {"earlier time", PlanSelection{"p", "v1"}, testTime.Add(-time.Second), false},
		{"comparison", PlanSelection{"p", "v1"}, testTime, true},
	} {
		t.Run("consume/"+tc.name, func(t *testing.T) {
			s, _ := turnStore(t)
			p := testPlan("p")
			p.Consumable = !tc.comparison
			if err := s.CreatePlan(ctx, p); err != nil {
				t.Fatal(err)
			}
			items, err := s.ConsumePlan(ctx, tc.sel, tc.at)
			if err == nil || len(items) != 0 {
				t.Fatalf("invalid consumption: %s %v", items, err)
			}
			if tc.comparison {
				var ce *PlanNotConsumableError
				if !errors.As(err, &ce) {
					t.Fatalf("comparison error %v", err)
				}
				if _, err = s.SelectPlan(ctx, "p"); !errors.As(err, &ce) {
					t.Fatalf("comparison selection %v", err)
				}
			}
			got, err := s.GetPlan(ctx, "p")
			if err != nil || got.ConsumedAt != nil {
				t.Fatalf("consumed on failure %+v %v", got, err)
			}
		})
	}
}

func TestPlanConcurrentConsume(t *testing.T) {
	ctx := context.Background()
	for _, twoHandles := range []bool{false, true} {
		t.Run(fmt.Sprint(twoHandles), func(t *testing.T) {
			s, path := turnStore(t)
			other := s
			if twoHandles {
				var err error
				other, err = Open(path, WithConsumerSchema())
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
			}
			p := testPlan("p")
			if err := s.CreatePlan(ctx, p); err != nil {
				t.Fatal(err)
			}
			type result struct {
				items json.RawMessage
				err   error
			}
			results := make(chan result, 20)
			var wg sync.WaitGroup
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func(db *Store) {
					defer wg.Done()
					items, err := db.ConsumePlan(ctx, PlanSelection{"p", "v1"}, testTime)
					results <- result{items, err}
				}([]*Store{s, other}[i%2])
			}
			wg.Wait()
			close(results)
			success := 0
			for r := range results {
				if r.err == nil {
					success++
					if !bytes.Equal(r.items, p.Items) {
						t.Fatal("changed items")
					}
				} else {
					var ce *PlanConsumedError
					if !errors.As(r.err, &ce) || len(r.items) != 0 {
						t.Fatalf("consume error %s %v", r.items, r.err)
					}
				}
			}
			if success != 1 {
				t.Fatalf("successes %d", success)
			}
			s = reopenTurnStore(t, s, path)
			_, err := s.SelectPlan(ctx, "p")
			var ce *PlanConsumedError
			if !errors.As(err, &ce) {
				t.Fatalf("reopen %v", err)
			}
		})
	}
}
