package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ItemMetrics holds explicitly supplied nutrients. Missing values are unknown.
type ItemMetrics struct {
	SugarG *float64            `json:"sugar_g,omitempty"`
	Custom map[string]*float64 `json:"custom,omitempty"`
}

var itemMetricID = regexp.MustCompile(`^x_[a-z0-9_]{1,24}$`)

// ItemMetricValue reads a stored nutrient, including a custom metric.
// Missing, null and nonfinite values are unknown. Correction values may be negative.
func ItemMetricValue(data map[string]any, metric string) (float64, bool) {
	if strings.HasPrefix(metric, "x_") {
		data = metricObject(data["custom"])
	}
	var n float64
	switch v := data[metric].(type) {
	case float64:
		n = v
	case json.Number:
		var err error
		n, err = v.Float64()
		if err != nil {
			return 0, false
		}
	case *float64:
		if v == nil {
			return 0, false
		}
		n = *v
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func metricObject(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func itemMetricsFromData(data map[string]any) ItemMetrics {
	var out ItemMetrics
	if n, ok := ItemMetricValue(data, "sugar_g"); ok {
		out.SugarG = &n
	}
	if custom := metricObject(data["custom"]); len(custom) > 0 {
		out.Custom = map[string]*float64{}
		for id := range custom {
			if !itemMetricID.MatchString(id) {
				continue
			}
			out.Custom[id] = nil
			if n, ok := ItemMetricValue(data, id); ok {
				out.Custom[id] = &n
			}
		}
	}
	return out
}

func (m ItemMetrics) putInto(data map[string]any) {
	if m.SugarG != nil {
		data["sugar_g"] = *m.SugarG
	}
	if len(m.Custom) > 0 {
		custom := map[string]any{}
		for id, n := range m.Custom {
			custom[id] = nil
			if n != nil {
				custom[id] = *n
			}
		}
		data["custom"] = custom
	}
}

func (m ItemMetrics) scale(f float64) ItemMetrics {
	var out ItemMetrics
	if m.SugarG != nil {
		n := *m.SugarG * f
		out.SugarG = &n
	}
	if m.Custom != nil {
		out.Custom = map[string]*float64{}
		for id, v := range m.Custom {
			out.Custom[id] = nil
			if v != nil {
				n := *v * f
				out.Custom[id] = &n
			}
		}
	}
	return out
}

func (m ItemMetrics) validate(carbs float64) error {
	valid := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }
	if m.SugarG != nil && (!valid(*m.SugarG) || *m.SugarG > 300 || *m.SugarG > carbs) {
		return fmt.Errorf("sugar_g must be between 0 and 300 and no greater than carbs_g")
	}
	for id, v := range m.Custom {
		if !itemMetricID.MatchString(id) {
			return fmt.Errorf("invalid custom metric id %q", id)
		}
		if v != nil && !valid(*v) {
			return fmt.Errorf("custom metric %q must be finite and nonnegative", id)
		}
	}
	return nil
}

// itemMetricAmount applies deltas and absolute revision bases to one item.
func itemMetricAmount(g *group, metric string) (float64, bool) {
	if g.c.undone {
		return 0, true
	}
	var sum float64
	known := false
	for _, r := range g.rows {
		reason, _ := r.Data["reason"].(string)
		if reason == "revise" || reason == "recalibrate" {
			meta := metricObject(r.Data["recalibrated"])
			sum, known = ItemMetricValue(metricObject(meta["to"]), metric)
			continue
		}
		if reason == revertKind {
			// A revert restores the absolute values recorded before recalibration.
			id, _ := r.Data["reverts"].(string)
			for _, prior := range g.rows {
				if prior.Data["reason"] == "recalibrate" && (id == "" || prior.Data["op_id"] == id) {
					meta := metricObject(prior.Data["recalibrated"])
					sum, known = ItemMetricValue(metricObject(meta["from"]), metric)
				}
			}
			continue
		}
		n, ok := ItemMetricValue(r.Data, metric)
		if !isCorrection(r) {
			sum, known = n, ok
		} else if !ok {
			known = false
		} else if known {
			sum += n
		}
	}
	return math.Max(0, sum), known && !math.IsNaN(sum) && !math.IsInf(sum, 0)
}

func itemMetricIDs(rows []Value) []string {
	ids := []string{"sugar_g"}
	seen := map[string]bool{}
	add := func(data map[string]any) {
		for id := range metricObject(data["custom"]) {
			if itemMetricID.MatchString(id) && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	for _, r := range rows {
		add(r.Data)
		meta := metricObject(r.Data["recalibrated"])
		add(metricObject(meta["from"]))
		add(metricObject(meta["to"]))
	}
	return ids
}

func itemMetricsForGroup(g *group) ItemMetrics {
	if !hasItemMetrics(g.rows) {
		return ItemMetrics{}
	}
	data := map[string]any{}
	custom := map[string]any{}
	for _, id := range itemMetricIDs(g.rows) {
		n, ok := itemMetricAmount(g, id)
		if id == "sugar_g" {
			if ok {
				data[id] = n
			}
			continue
		}
		custom[id] = nil
		if ok {
			custom[id] = n
		}
	}
	data["custom"] = custom
	return itemMetricsFromData(data)
}

// itemMetricTotal counts unknown active items independently for each metric.
type itemMetricTotal struct {
	Consumed     float64 `json:"consumed"`
	UnknownItems int     `json:"unknown_items"`
}

func itemMetricTotals(rows []Value, ids ...string) map[string]itemMetricTotal {
	if len(ids) == 0 {
		ids = itemMetricIDs(rows)
	}
	out := map[string]itemMetricTotal{}
	for _, id := range ids {
		out[id] = itemMetricTotal{}
	}
	for _, g := range groupRows(rows) {
		if g.orig.Data == nil || g.c.undone {
			continue
		}
		for _, id := range ids {
			total := out[id]
			if n, ok := itemMetricAmount(g, id); ok {
				total.Consumed += n
			} else {
				total.UnknownItems++
			}
			out[id] = total
		}
	}
	return out
}

func hasItemMetrics(rows []Value) bool {
	present := func(data map[string]any) bool {
		_, sugar := data["sugar_g"]
		_, custom := data["custom"]
		return sugar || custom
	}
	for _, r := range rows {
		if present(r.Data) {
			return true
		}
		meta := metricObject(r.Data["recalibrated"])
		if present(metricObject(meta["from"])) || present(metricObject(meta["to"])) {
			return true
		}
	}
	return false
}

// splitItemMetrics leaves the legacy decoder responsible for every other key.
func splitItemMetrics(raw json.RawMessage) (json.RawMessage, ItemMetrics, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, ItemMetrics{}, false, fmt.Errorf("each item must be an object")
	}
	metrics := map[string]json.RawMessage{}
	for _, key := range []string{"sugar_g", "custom"} {
		if value, ok := fields[key]; ok {
			metrics[key] = value
			delete(fields, key)
		}
	}
	if len(metrics) == 0 {
		return raw, ItemMetrics{}, false, nil
	}
	b, _ := json.Marshal(metrics)
	var m ItemMetrics
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, m, true, fmt.Errorf("invalid sugar_g or custom values")
	}
	var carbs float64
	_ = json.Unmarshal(fields["carbs_g"], &carbs)
	if err := m.validate(carbs); err != nil {
		return nil, m, true, err
	}
	clean, err := json.Marshal(fields)
	return clean, m, true, err
}

func (s *Service) validateItemMetrics(ctx context.Context, m ItemMetrics, present bool) *apiError {
	if !present {
		return nil
	}
	if !s.o.Consumer || s.local == nil {
		return errf(400, "bad_input", false, "sugar_g and custom require the consumer store")
	}
	if len(m.Custom) == 0 {
		return nil
	}
	defs, err := s.local.db.ListMetricDefinitions(ctx)
	if err != nil {
		return errf(503, "internal", true, "could not read custom metric definitions")
	}
	known := map[string]bool{}
	for _, def := range defs {
		known[def.ID] = true
	}
	for id := range m.Custom {
		if !known[id] {
			return errf(400, "bad_input", false, "unknown custom metric id %q", id)
		}
	}
	return nil
}

// itemMetricRevised adds route inputs without changing the model schema.
type itemMetricRevised struct {
	ModelRevised
	ItemMetrics
	supplied bool
}

func (r *itemMetricRevised) UnmarshalJSON(raw []byte) error {
	clean, metrics, supplied, err := splitItemMetrics(raw)
	if err != nil {
		return err
	}
	if err := decodeStrict(bytes.NewReader(clean), &r.ModelRevised); err != nil {
		return err
	}
	r.ItemMetrics, r.supplied = metrics, supplied
	return nil
}

// itemMetricScaleDelta uses the active revision as the absolute share base.
func itemMetricScaleDelta(g *group, share float64) ItemMetrics {
	base := g.orig.Data
	reverted := map[string]bool{}
	anyRevert := false
	for _, r := range g.rows {
		if r.Data["reason"] == revertKind {
			anyRevert = true
			if id, _ := r.Data["reverts"].(string); id != "" {
				reverted[id] = true
			}
		}
	}
	for _, r := range g.rows {
		reason, _ := r.Data["reason"].(string)
		id, _ := r.Data["op_id"].(string)
		if (reason == "revise" || reason == "recalibrate") && !reverted[id] && !(reason == "recalibrate" && anyRevert && len(reverted) == 0) {
			base = metricObject(metricObject(r.Data["recalibrated"])["to"])
		}
	}
	out := map[string]any{}
	custom := map[string]any{}
	for _, id := range itemMetricIDs(g.rows) {
		cur, ok := itemMetricAmount(g, id)
		b, baseOK := ItemMetricValue(base, id)
		if !ok || !baseOK {
			continue
		}
		delta := b*share - cur
		if id == "sugar_g" {
			out[id] = delta
		} else {
			custom[id] = delta
		}
	}
	out["custom"] = custom
	return itemMetricsFromData(out)
}

func (m ItemMetrics) nonzero() bool {
	if m.SugarG != nil && *m.SugarG != 0 {
		return true
	}
	for _, value := range m.Custom {
		if value != nil && *value != 0 {
			return true
		}
	}
	return false
}

// reviseItemMetrics records absolute values even for a metrics-only revision.
func (s *Service) reviseItemMetrics(it Item, g *group, r itemMetricRevised) *Op {
	op, _ := s.reviseOp(it, g, r.ModelRevised)
	if !s.o.Consumer {
		return op
	}
	before := itemMetricsForGroup(g)
	from, to := map[string]any{}, map[string]any{}
	before.putInto(from)
	r.ItemMetrics.putInto(to)
	a, _ := json.Marshal(from)
	b, _ := json.Marshal(to)
	if op == nil {
		if bytes.Equal(a, b) {
			return nil
		}
		cur := g.c.effective()
		base, _, _ := groupBase(g)
		portion, volume := amountsAfter(g, cur, base)
		value := valuesOf(cur, portion)
		ls := reduceLevers(g)
		value.Levers = ls.amount.asMap()
		o := s.newCorrectionOp(it, requiredKnown(cur.Scale(0)), "revise", nil)
		leverKeep(ls).putInto(o.Data)
		meta := map[string]any{"from": value, "to": value, "reason": "restated by the user", "by": "user", "item": it.Name}
		if cur.VolumeML.OK || cur.CaffeineMG.OK || cur.AlcoholG.OK {
			meta["intake"] = recalIntake{VolumeML: cur.VolumeML.ptr(), CaffeineMG: cur.CaffeineMG.ptr(), AlcoholG: cur.AlcoholG.ptr()}
		}
		o.Data["recalibrated"] = meta
		o.Data["share_after"] = 1.0
		if portion != nil {
			o.Data["portion_g_after"] = *portion
		}
		if volume != nil {
			o.Data["volume_ml_after"] = *volume
		}
		op = &o
	}
	// Avoid changing stored metadata for an item that never had these inputs.
	if len(from) == 0 && len(to) == 0 {
		return op
	}
	meta := metricObject(op.Data["recalibrated"])
	fromValues, toValues := metricObject(meta["from"]), metricObject(meta["to"])
	before.putInto(fromValues)
	r.ItemMetrics.putInto(toValues)
	meta["from"], meta["to"] = fromValues, toValues
	op.Data["recalibrated"] = meta
	delta := r.ItemMetrics.scale(1)
	if delta.SugarG != nil && before.SugarG != nil {
		*delta.SugarG -= *before.SugarG
	}
	for id, value := range delta.Custom {
		if value != nil && before.Custom[id] != nil {
			*value -= *before.Custom[id]
		}
	}
	delta.putInto(op.Data)
	return op
}
