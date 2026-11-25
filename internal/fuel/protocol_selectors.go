package fuel

import "time"

type ProtocolSelectorQuery struct{ ItemID string }
type ProtocolSelector struct {
	CandidateItemIDs []string `json:"candidate_item_ids"`
	Complete         bool     `json:"complete"`
	OmittedCount     int      `json:"omitted_count"`
}

// AuthorizedItem returns no target for a tie or an incomplete search.
func (s ProtocolSelector) AuthorizedItem() (string, bool) {
	if !s.Complete || len(s.CandidateItemIDs) != 1 {
		return "", false
	}
	return s.CandidateItemIDs[0], true
}

// BuildProtocolSelectors accepts explicit ingress IDs only. Message text never selects rows.
func BuildProtocolSelectors(items []ProtocolItem, queries []ProtocolSelectorQuery, complete bool, _ *time.Location) (ProtocolCollection[ProtocolSelector], error) {
	out := protocolCollection([]ProtocolSelector{})
	for _, q := range queries {
		if q.ItemID == "" {
			continue
		}
		for _, it := range items {
			if it.ItemID == q.ItemID || it.RowKey == q.ItemID {
				out.Items = append(out.Items, ProtocolSelector{CandidateItemIDs: []string{it.ItemID}, Complete: complete})
			}
		}
	}
	return out, nil
}
