package fuel

import (
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"
)

// Model item columns are fixed in the trusted instructions.
func protocolCompactItem(it ProtocolItem, loc *time.Location) []any {
	return []any{it.ItemID, it.Version, it.Name, it.Effective.PortionG, it.Effective.VolumeML, it.Effective.UnitCount, it.Nutrients["kcal"], it.Nutrients["protein_g"], it.EatenAt.In(loc).Format("15:04"), it.EntryID}
}
func protocolProviderContext(_ ProtocolContextRequest, c ProtocolContext) ([]byte, error) {
	loc, err := protocolLoadLocation(c.Turn.TZ)
	if err != nil {
		return nil, err
	}
	names, entries := []string{}, []string{}
	intern := func(table *[]string, value string) int {
		for i, v := range *table {
			if v == value {
				return i
			}
		}
		*table = append(*table, value)
		return len(*table) - 1
	}
	row := func(it ProtocolItem) []any {
		r := protocolCompactItem(it, loc)
		r[2] = intern(&names, it.Name)
		r[9] = intern(&entries, it.EntryID)
		return r
	}
	dayItems := map[string]ProtocolItem{}
	days := []any{}
	newest := ""
	at := time.Time{}
	week := map[string]float64{}
	for _, d := range c.Days.Items {
		items := []any{}
		for _, it := range d.Items {
			items = append(items, row(it))
			dayItems[it.ItemID] = it
			if it.CreatedAt.After(at) {
				newest, at = it.EntryID, it.CreatedAt
			}
		}
		if d.Date >= mondayOf(c.Turn.Date) && d.Date <= c.Turn.Date {
			week = protocolSumMaps(week, d.Totals)
		}
		day := map[string]any{"date": d.Date, "items": items, "complete": d.Complete, "omitted_count": d.OmittedCount, "totals": d.Totals}
		unknown := map[string]int{}
		for k, n := range d.Unknown {
			if n > 0 {
				unknown[k] = n
			}
		}
		if len(unknown) > 0 {
			day["unknown"] = unknown
		}
		days = append(days, day)
	}
	recent := []any{}
	for _, r := range c.Recent.Items {
		v := map[string]any{"key": r.Key, "version": r.Version}
		if it, ok := dayItems[r.Item.ItemID]; ok && it.Version == r.Item.Version {
			v["item_id"] = it.ItemID
			if r.Key == it.ItemID && r.Version == it.Version {
				delete(v, "key")
				delete(v, "version")
			}
		} else {
			v["item"] = row(r.Item)
		}
		recent = append(recent, v)
	}
	history := []any{}
	for _, h := range c.History.Items {
		text, truncated := h.Text, h.Truncated
		if utf8.RuneCountInString(text) > 160 {
			text, truncated = string([]rune(text)[:160]), true
		}
		history = append(history, map[string]any{"entry_id": h.EntryID, "role": h.Role, "text": text, "truncated": truncated})
	}
	goals := map[string]any{"requires_setup": c.Goals.RequiresSetup}
	if c.Goals.LeverSettings != nil {
		goals["lever_settings"] = c.Goals.LeverSettings
	}
	if len(c.Goals.Metrics) > 0 {
		goals["metrics"] = c.Goals.Metrics
	}
	if c.Goals.Document != nil {
		goals["notes"] = c.Goals.Document.Notes
		goals["eating_window"] = c.Goals.Document.EatingWindow
	}
	if c.Goals.Result != nil {
		goals["energy_kcal"] = c.Goals.Result.EnergyKcal
		if c.Goals.Result.Suspended {
			goals["suspended"] = true
			goals["suspension_reason"] = c.Goals.Result.SuspensionReason
		}
		targets := []any{}
		for _, s := range c.Goals.Result.States {
			if s.Suspended {
				continue
			}
			targets = append(targets, []any{s.Metric, s.Kind, s.Period, s.Target, s.Low, s.High, s.Consumed, s.Status, s.UnknownItems, s.Unresolved})
		}
		goals["targets"] = targets
	}
	if c.Goals.LegacyTargets != nil {
		goals["legacy_targets"] = c.Goals.LegacyTargets
	}
	data, err := json.Marshal(map[string]any{
		"names": names, "entries": entries,
		"message": c.Message, "days": map[string]any{"items": days, "complete": c.Days.Complete, "omitted_count": c.Days.OmittedCount},
		"newest_entry": newest, "week": map[string]any{"key": mondayOf(c.Turn.Date), "totals": week}, "goals": goals,
		"recent": map[string]any{"items": recent, "complete": c.Recent.Complete, "omitted_count": c.Recent.OmittedCount},
		"plans":  c.Plans, "history": map[string]any{"items": history, "complete": c.History.Complete, "omitted_count": c.History.OmittedCount}, "pending_question": c.PendingQuestion, "photos": c.Photos, "staples": c.Staples, "duplicates": map[string]any{"telegram": c.Duplicates.Telegram, "additions_blocked": c.Duplicates.AdditionsBlocked},
	})
	if err != nil {
		return nil, err
	}
	prefix, err := json.Marshal(struct {
		Schema string `json:"schema"`
		Turn   any    `json:"turn"`
	}{c.Schema, map[string]any{"turn_id": c.Turn.TurnID, "context_id": c.Turn.ContextID, "effective_at": c.Turn.EffectiveAt, "tz": c.Turn.TZ, "date": c.Turn.Date, "mode": c.Turn.Mode, "via": c.Turn.Via, "provider": c.Turn.Provider, "model": c.Turn.Model}})
	if err != nil {
		return nil, err
	}
	return append(append(prefix[:len(prefix)-1], ','), data[1:]...), nil

}

// UnmarshalJSON also accepts the provider's compact item rows for replay tools.
func (it *ProtocolItem) UnmarshalJSON(raw []byte) error {
	type plain ProtocolItem
	if len(raw) == 0 || raw[0] != '[' {
		return json.Unmarshal(raw, (*plain)(it))
	}
	var row []json.RawMessage
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	if len(row) != 10 {
		return errors.New("protocol: invalid compact item columns")
	}
	var clock string
	var kcal, protein *float64
	var nameIndex, entryIndex int
	values := []any{&it.ItemID, &it.Version, &nameIndex, &it.Effective.PortionG, &it.Effective.VolumeML, &it.Effective.UnitCount, &kcal, &protein, &clock, &entryIndex}
	for i, v := range values {
		if err := json.Unmarshal(row[i], v); err != nil {
			return err
		}
	}
	it.compactName, it.compactEntry = &nameIndex, &entryIndex
	it.Nutrients = map[string]*float64{"kcal": kcal, "protein_g": protein}
	it.EatenAt, _ = time.Parse("15:04", clock)
	return nil
}

func (c *ProtocolContext) UnmarshalJSON(raw []byte) error {
	type plain ProtocolContext
	if err := json.Unmarshal(raw, (*plain)(c)); err != nil {
		return err
	}
	var tables struct {
		Names, Entries []string
		Recent         struct {
			Items []struct {
				ItemID string `json:"item_id"`
			} `json:"items"`
		}
	}
	if err := json.Unmarshal(raw, &tables); err != nil {
		return err
	}
	expand := func(it *ProtocolItem) error {
		if it.compactName == nil {
			return nil
		}
		n, e := *it.compactName, *it.compactEntry
		if n < 0 || n >= len(tables.Names) || e < 0 || e >= len(tables.Entries) {
			return errors.New("protocol: invalid compact item reference")
		}
		it.Name, it.EntryID = tables.Names[n], tables.Entries[e]
		return nil
	}
	for d := range c.Days.Items {
		for i := range c.Days.Items[d].Items {
			it := &c.Days.Items[d].Items[i]
			if err := expand(it); err != nil {
				return err
			}
			it.RecordDate = c.Days.Items[d].Date
		}
	}
	for i := range c.Recent.Items {
		if i < len(tables.Recent.Items) && tables.Recent.Items[i].ItemID != "" {
			for _, d := range c.Days.Items {
				for _, it := range d.Items {
					if it.ItemID == tables.Recent.Items[i].ItemID {
						c.Recent.Items[i].Item = it
						if c.Recent.Items[i].Key == "" {
							c.Recent.Items[i].Key, c.Recent.Items[i].Version = it.ItemID, it.Version
						}
					}
				}
			}
		}
		if err := expand(&c.Recent.Items[i].Item); err != nil {
			return err
		}
	}
	return nil
}
