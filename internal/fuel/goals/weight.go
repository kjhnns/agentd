package goals

import "time"

// WeightObservation is a read-time view of a logged measurement.
type WeightObservation struct {
	ID         string
	RecordDate string
	KG         float64
	CreatedAt  time.Time
	Deleted    bool
}

// ResolveSafetyFacts selects the newest supported measurement or stated weight.
// Logged measurements win date ties. Future measurements do not apply yet.
func ResolveSafetyFacts(stated Facts, date string) Facts {
	var newest *WeightObservation
	for i := range stated.Weights {
		w := &stated.Weights[i]
		if w.Deleted || !(w.KG >= 30 && w.KG <= 300) || date != "" && w.RecordDate > date {
			continue
		}
		if newest == nil || w.RecordDate > newest.RecordDate || w.RecordDate == newest.RecordDate && (w.CreatedAt.After(newest.CreatedAt) || w.CreatedAt.Equal(newest.CreatedAt) && w.ID > newest.ID) {
			newest = w
		}
	}
	if newest != nil && (stated.WeightKG == nil || newest.RecordDate >= stated.WeightDate) {
		weight := newest.KG
		stated.WeightKG = &weight
	}
	return stated
}
