package sqlstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LoggedUse is one active contribution with its current amounts and nutrients.
// Unit retains the original dish unit JSON. Macros includes intake and custom metrics.
type LoggedUse struct {
	ID         string
	RecordDate string
	Key        string
	Name       string
	Kind       string
	PortionG   *float64
	VolumeML   *float64
	SpreadID   string
	DishID     string
	Unit       json.RawMessage
	UnitCount  *float64
	Macros     json.RawMessage
	EatenAt    time.Time
}

type loggedRow struct {
	id, date string
	at       time.Time
	aliases  []string
	data     map[string]any
}

type loggedGroup struct {
	original *loggedRow
	rows     []*loggedRow
	undone   bool
}

// LoggedUses includes sinceDate and orders uses by eaten time, newest first.
// One query reads the window and move sources. Reduction preserves legacy rules.
func (s *Store) LoggedUses(ctx context.Context, sinceDate string) ([]LoggedUse, error) {
	if !s.consumerSchema {
		return nil, ErrConsumerSchema
	}
	if !validDate(sinceDate) {
		return nil, errors.New("sqlstore: invalid logged uses date")
	}
	input, err := s.loggedRows(ctx, sinceDate, false)
	if err != nil {
		return nil, err
	}
	groups, aliases := loggedGroups(input)
	out := []LoggedUse{}
	for _, g := range groups {
		r := g.original
		if r == nil || r.date < sinceDate || g.undone {
			continue
		}
		d := r.data
		if from, date := loggedString(d, "moved_from"), loggedString(d, "moved_from_date"); from != "" && date != "" {
			if src := aliases[date+"\x00"+from]; src != nil && !src.undone {
				continue
			}
		}
		u := loggedUse(g)
		if u.Name != "" {
			out = append(out, u)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].EatenAt.Equal(out[j].EatenAt) {
			return out[i].EatenAt.After(out[j].EatenAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *Store) loggedRows(ctx context.Context, sinceDate string, includeDeleted bool) ([]*loggedRow, error) {
	rows, err := s.db.QueryContext(ctx, `WITH food AS (
 SELECT id,record_date,created_at,seq,raw AS data,remote_id FROM local_values WHERE food=1 AND (deleted=0 OR ?2)
 UNION ALL
 SELECT id,record_date,created_at,local_seq,data,variables_value_id FROM food_rows f
 WHERE NOT EXISTS (SELECT 1 FROM local_values v WHERE v.id=f.id)
 ), aliases AS (
 SELECT local_id,json_group_array(remote_id) AS ids FROM local_aliases GROUP BY local_id
 )
 SELECT food.id,record_date,created_at,data,coalesce(remote_id,''),coalesce(aliases.ids,'[]')
 FROM food LEFT JOIN aliases ON aliases.local_id=food.id WHERE record_date>=?1 OR record_date IN (
 SELECT json_extract(data,'$.moved_from_date') FROM food WHERE record_date>=?1
 ) ORDER BY record_date,seq,food.id`, sinceDate, includeDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var input []*loggedRow
	for rows.Next() {
		r := &loggedRow{}
		var raw, aliases []byte
		var at, remote string
		if err := rows.Scan(&r.id, &r.date, &at, &raw, &remote, &aliases); err != nil {
			return nil, err
		}
		if r.at, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &r.data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(aliases, &r.aliases); err != nil {
			return nil, err
		}
		if remote != "" {
			r.aliases = append(r.aliases, remote)
		}
		input = append(input, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return input, nil
}

// HasLoggedButtonKey recognizes retained item keys from any date and prior amount.
// Undo and tombstones do not erase an item's historical ownership.
func (s *Store) HasLoggedButtonKey(ctx context.Context, key string) (bool, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return false, err
	}
	rows, err := s.loggedRows(ctx, "0001-01-01", true)
	if err != nil {
		return false, err
	}
	groups, _ := loggedGroups(rows)
	for _, g := range groups {
		for i, row := range g.rows {
			if reason := loggedString(row.data, "reason"); reason == "undo" || reason == "compensation" {
				break
			}
			prior := &loggedGroup{original: g.original, rows: g.rows[:i+1]}
			u := loggedUse(prior)
			if u.Name != "" && u.Key == key {
				return true, nil
			}
		}
	}
	return false, nil
}

func loggedString(d map[string]any, key string) string {
	s, _ := d[key].(string)
	return s
}

func loggedNumber(d map[string]any, key string) *float64 {
	n, ok := d[key].(float64)
	if !ok {
		return nil
	}
	return &n
}

func loggedGroups(input []*loggedRow) ([]*loggedGroup, map[string]*loggedGroup) {
	var rows []*loggedRow
	seen := map[string]*loggedRow{}
	for _, r := range input {
		if op := loggedString(r.data, "op_id"); op != "" {
			key := r.date + "\x00" + op
			if old := seen[key]; old != nil {
				old.aliases = append(old.aliases, r.id)
				old.aliases = append(old.aliases, r.aliases...)
				continue
			}
			seen[key] = r
		}
		rows = append(rows, r)
	}
	aliases := map[string]*loggedGroup{}
	byKey := map[string]*loggedGroup{}
	var groups []*loggedGroup
	for _, r := range rows {
		if loggedString(r.data, "corrects") != "" {
			continue
		}
		key := "v:" + r.id
		if id := loggedString(r.data, "item_id"); id != "" {
			key = "i:" + id
		}
		key = r.date + "\x00" + key
		g := byKey[key]
		if g == nil {
			g = &loggedGroup{}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.original = r
		for _, id := range append([]string{r.id, loggedString(r.data, "item_id")}, r.aliases...) {
			if id != "" {
				aliases[r.date+"\x00"+id] = g
			}
		}
	}
	for _, r := range rows {
		id := r.id
		if c := loggedString(r.data, "corrects"); c != "" {
			id = c
		}
		if g := aliases[r.date+"\x00"+id]; g != nil {
			g.rows = append(g.rows, r)
			reason := loggedString(r.data, "reason")
			g.undone = g.undone || reason == "undo" || reason == "compensation"
		}
	}
	return groups, aliases
}

var loggedMacroKeys = []string{"kcal", "protein_g", "carbs_g", "net_carbs_g", "fat_g", "sat_fat_g", "fiber_g", "volume_ml", "caffeine_mg", "alcohol_g", "sugar_g", "water_ml"}

func loggedMacros(d map[string]any, original bool) map[string]any {
	m := map[string]any{}
	for _, k := range loggedMacroKeys {
		m[k] = nil
		if n := loggedNumber(d, k); n != nil {
			m[k] = math.Round(*n*10) / 10
		}
	}
	if original && m["net_carbs_g"] == nil && m["carbs_g"] != nil {
		n := m["carbs_g"].(float64)
		if f, ok := m["fiber_g"].(float64); ok {
			n = math.Max(0, n-f)
		}
		m["net_carbs_g"] = n
	}
	return m
}

func loggedEffective(g *loggedGroup) map[string]any {
	m := map[string]any{}
	customKeys := map[string]bool{}
	for _, r := range g.rows {
		custom, _ := r.data["custom"].(map[string]any)
		for k := range custom {
			customKeys[k] = true
		}
	}
	custom := map[string]any{}
	for i, r := range g.rows {
		values := loggedMacros(r.data, loggedString(r.data, "corrects") == "")
		for _, k := range loggedMacroKeys {
			n, known := values[k].(float64)
			old, had := m[k].(float64)
			if known && (i == 0 || had) {
				m[k] = math.Round((old+n)*10) / 10
			} else {
				m[k] = nil
			}
		}
		values, _ = r.data["custom"].(map[string]any)
		for k := range customKeys {
			n, known := values[k].(float64)
			old, had := custom[k].(float64)
			if known && (i == 0 || had) {
				custom[k] = old + n
			} else {
				custom[k] = nil
			}
		}
	}
	if len(custom) != 0 {
		m["custom"] = custom
	}
	return m
}

// A retained revision supplies the base for later absolute shares and names.
func loggedBase(g *loggedGroup) (map[string]any, *float64, *float64, string) {
	d := g.original.data
	m := loggedMacros(d, true)
	p, v := loggedNumber(d, "portion_g"), loggedNumber(d, "volume_ml")
	if p != nil && *p <= 0 {
		p = nil
	}
	if v != nil && *v <= 0 {
		v = nil
	}
	reverted := map[string]bool{}
	anyRevert := false
	for _, r := range g.rows {
		if loggedString(r.data, "reason") == "recalibrate_revert" {
			anyRevert = true
			if id := loggedString(r.data, "reverts"); id != "" {
				reverted[id] = true
			}
		}
	}
	var best map[string]any
	var at time.Time
	for _, r := range g.rows {
		reason, source := loggedString(r.data, "reason"), loggedString(r.data, "source")
		if (reason != "revise" && reason != "recalibrate") || (source != "fuel" && !(source == "agentd" && reason == "revise")) || reverted[loggedString(r.data, "op_id")] || (reason == "recalibrate" && anyRevert && len(reverted) == 0) {
			continue
		}
		if meta, ok := r.data["recalibrated"].(map[string]any); ok && (best == nil || !r.at.Before(at)) {
			best, at = meta, r.at
		}
	}
	if best != nil {
		to, _ := best["to"].(map[string]any)
		for _, k := range loggedMacroKeys[:7] {
			m[k] = loggedMacros(to, false)[k]
		}
		if n := loggedNumber(to, "portion_g"); n != nil {
			p = n
		}
		if intake, ok := best["intake"].(map[string]any); ok {
			for _, k := range loggedMacroKeys[7:10] {
				m[k] = loggedMacros(intake, false)[k]
			}
			v = loggedNumber(intake, "volume_ml")
			if v != nil && *v <= 0 {
				v = nil
			}
		}
	}
	return m, p, v, loggedString(best, "item")
}

func loggedScale(p *float64, f float64) *float64 {
	if p == nil {
		return nil
	}
	n := math.Round(*p*f*10) / 10
	return &n
}

func loggedAmounts(g *loggedGroup, effective, base map[string]any, p0, v0 *float64) (*float64, *float64) {
	share, corrections := -1.0, 0
	var p, v *float64
	for _, r := range g.rows {
		if _, ok := r.data["corrects"]; !ok {
			continue
		}
		corrections++
		p, v = loggedNumber(r.data, "portion_g_after"), loggedNumber(r.data, "volume_ml_after")
		share = -2
		if n := loggedNumber(r.data, "share_after"); n != nil && *n > 0 {
			share = *n
		} else if p != nil || v != nil {
			share = -1
		}
	}
	if corrections == 0 {
		return p0, v0
	}
	if share >= 0 || p != nil || v != nil {
		if p == nil && share > 0 {
			p = loggedScale(p0, share)
		}
		if v == nil && share > 0 {
			v = loggedScale(v0, share)
		}
		if p == nil && share < 0 && v != nil && v0 != nil && *v0 > 0 {
			p = loggedScale(p0, *v / *v0)
		}
		if v == nil && share < 0 && p != nil && p0 != nil && *p0 > 0 {
			v = loggedScale(v0, *p / *p0)
		}
		return p, v
	}
	f := 1.0
	for _, k := range []string{"kcal", "protein_g", "carbs_g", "fat_g", "volume_ml"} {
		o, e := loggedNumber(base, k), loggedNumber(effective, k)
		if o != nil && *o > 0 && e != nil {
			f = *e / *o
			break
		}
	}
	return loggedScale(p0, f), loggedScale(v0, f)
}

func loggedUse(g *loggedGroup) LoggedUse {
	r, d := g.original, g.original.data
	u := LoggedUse{ID: r.id, RecordDate: r.date, Name: strings.TrimSpace(loggedString(d, "item")), Kind: "food", EatenAt: r.at.UTC(), SpreadID: loggedString(d, "spread_id"), DishID: loggedString(d, "dish_id")}
	if k := loggedString(d, "kind"); k == "drink" || k == "supplement" {
		u.Kind = k
	}
	if at, err := time.Parse(time.RFC3339Nano, loggedString(d, "eaten_at")); err == nil {
		u.EatenAt = at.UTC()
	}
	base, p, v, name := loggedBase(g)
	if name != "" {
		u.Name = strings.TrimSpace(name)
	}
	eff := loggedEffective(g)
	u.PortionG, u.VolumeML = loggedAmounts(g, eff, base, p, v)
	u.Macros, _ = json.Marshal(eff)
	if unit, ok := d["unit"].(map[string]any); ok {
		u.Unit, _ = json.Marshal(unit)
		n := 0.0
		if amount := loggedNumber(unit, "g"); amount != nil && *amount > 0 && u.PortionG != nil {
			n = *u.PortionG / *amount
		}
		if amount := loggedNumber(unit, "ml"); amount != nil && *amount > 0 && u.VolumeML != nil {
			n = *u.VolumeML / *amount
		}
		n = math.Round(n*10) / 10
		u.UnitCount = &n
	} else {
		u.UnitCount = loggedNumber(d, "unit_count")
	}
	u.Key = loggedRecentKey(u.Kind, u.Name, u.PortionG, u.VolumeML)
	return u
}

// Keep this hash compatible with fuel.recentKey without importing fuel.
func loggedRecentKey(kind, name string, portion, volume *float64) string {
	p := "none"
	if portion != nil {
		p = strconv.FormatInt(int64(math.Round(*portion/5)*5), 10)
	} else if volume != nil {
		p = "ml" + strconv.FormatInt(int64(math.Round(*volume/5)*5), 10)
	}
	n := strings.Join(strings.Fields(strings.ToLower(name)), " ")
	h := sha256.Sum256([]byte(kind + "|" + n + "|" + p))
	return hex.EncodeToString(h[:8])
}
