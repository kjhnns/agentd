package fuel

import "time"

func protocolNumber(n float64) *float64 { return &n }
func protocolTestItem(id, name, date string, at time.Time) ProtocolItem {
	return ProtocolItem{ItemID: id, RowKey: id, EntryID: "entry_" + id, PhotoEntryID: "entry_" + id, Version: "v1", Name: name, Kind: "food", RecordDate: date, EatenAt: at, CreatedAt: at, Effective: ProtocolAmount{PortionG: protocolNumber(100), VolumeML: protocolNumber(250), UnitCount: protocolNumber(2)}, Base: ProtocolAmount{PortionG: protocolNumber(200)}, Nutrients: map[string]*float64{"kcal": protocolNumber(123)}, Custom: map[string]*float64{"x_servings": protocolNumber(0.04)}, PhotoIDs: []string{}, Aliases: []string{}, Changes: protocolCollection([]string{})}
}
