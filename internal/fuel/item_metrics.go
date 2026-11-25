package fuel

import (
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
