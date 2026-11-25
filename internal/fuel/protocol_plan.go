package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type protocolPlanMetadata struct {
	Schema        string `json:"schema"`
	SourceMessage string `json:"source_message"`
	Date          string `json:"date"`
	Purpose       string `json:"purpose"`
}

func protocolFreezePlan(p turnproto.Preview, message string, at time.Time) (sqlstore.Plan, error) {
	items, err := json.Marshal(p.Plan.Items)
	if err != nil {
		return sqlstore.Plan{}, err
	}
	meta, err := json.Marshal(protocolPlanMetadata{"fuel.turn.plan/1", message, p.Plan.Date, p.Plan.Purpose})
	if err != nil {
		return sqlstore.Plan{}, err
	}
	return sqlstore.Plan{ID: newID("pl_"), Version: protocolHash(json.RawMessage(items)), Label: p.Plan.Label, Items: items, Metadata: meta, Consumable: p.Plan.Purpose == "meal", CreatedAt: at}, nil
}

// ProtocolPlanStore reads frozen artifacts after restart. Selection remains code-owned.
type ProtocolPlanStore struct{ Store *sqlstore.Store }

func (r ProtocolPlanStore) ProtocolPlans(ctx context.Context) (ProtocolCollection[ProtocolPlan], error) {
	plans, err := r.Store.ListPlans(ctx)
	if err != nil {
		return ProtocolCollection[ProtocolPlan]{}, err
	}
	defs, err := r.Store.ListMetricDefinitions(ctx)
	if err != nil {
		return ProtocolCollection[ProtocolPlan]{}, err
	}
	byID := map[string]goals.Metric{}
	for _, d := range defs {
		byID[d.ID] = goals.Metric{ID: d.ID, Unit: d.Unit, Describe: d.Describe}
	}
	out := protocolCollection([]ProtocolPlan{})
	for _, p := range plans {
		var foods []turnproto.Food
		var meta protocolPlanMetadata
		if json.Unmarshal(p.Items, &foods) != nil || json.Unmarshal(p.Metadata, &meta) != nil || meta.Schema != "fuel.turn.plan/1" || len(foods) == 0 || p.Version != protocolHash(p.Items) {
			return out, errors.New("protocol: invalid frozen plan")
		}
		item := ProtocolPlan{ID: p.ID, Version: p.Version, CreatedAt: p.CreatedAt, Label: p.Label, Items: foods, SourceMessage: meta.SourceMessage, Consumable: p.Consumable, Consumed: p.ConsumedAt != nil}
		seen := map[string]bool{}
		for _, f := range foods {
			for id := range f.Custom {
				d, ok := byID[id]
				if !ok {
					return out, errors.New("protocol: missing retained plan metric")
				}
				if !seen[id] {
					item.InactiveMetrics = append(item.InactiveMetrics, d)
					seen[id] = true
				}
			}
		}
		sort.Slice(item.InactiveMetrics, func(i, j int) bool { return item.InactiveMetrics[i].ID < item.InactiveMetrics[j].ID })
		out.Items = append(out.Items, item)
	}
	return out, nil
}
