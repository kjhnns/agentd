package turnproto

import "fmt"

// WriteIntent has exactly one payload. Kind identifies the original operation.
// OpID and new-item indexes are local references, not persistence IDs.
type WriteIntent struct {
	OpID        string
	Kind        Kind
	NewItem     *NewItemWrite
	Mutation    *MutationWrite
	Spread      *SpreadWrite
	Plan        *Preview
	ConsumePlan *PlanConsumption
	Proposal    *ProposeGoals
}

type NewItemWrite struct {
	Index     int
	Item      Item
	Source    *RelogSource
	Duplicate DuplicateEvidence
}

// MutationWrite carries the effective state at this point in the sequence.
// Before.Version is the original snapshot version, including after a move.
// A nil After removes the whole item. Change and Evidence describe fixes only.
type MutationWrite struct {
	ItemID   string
	Before   Item
	After    *Item
	Change   *Change
	Evidence *Evidence
}

type DishTemplate struct {
	ID   string
	Dish Dish
}

// SpreadWrite resolves photo indexes to current stored photo IDs.
// Each dish's PhotoIndex indexes this PhotoIDs slice.
type SpreadWrite struct {
	Title    string
	PhotoIDs []string
	Dishes   []DishTemplate
}

type PlanConsumption struct {
	Key           string
	Version       string
	ConfirmedMeal bool
}

// WriteIntents returns detached plain data captured by a successful simulation.
// Order follows operations, then item or target order within each operation.
// A plan consumption precedes its new items. All intents commit atomically.
// The caller allocates row IDs and resolves Association.SaveOpID to a spread ID.
// It supplies admission timestamps and rechecks versions and authorization.
// This function performs no arithmetic, validation, allocation of IDs or I/O.
// Editing other Result fields does not change this snapshot. A zero Result is empty.
func WriteIntents(r Result) []WriteIntent {
	return clone(r.intents)
}

func buildWriteIntents(n *Normalized, r Result) []WriteIntent {
	var out []WriteIntent
	for _, o := range n.operations {
		intent := WriteIntent{OpID: o.OpID, Kind: o.Kind}
		switch p := o.Payload.(type) {
		case Add, Relog:
			var source *RelogSource
			var duplicate DuplicateEvidence
			if add, ok := p.(Add); ok {
				duplicate = add.Duplicate
			} else {
				relog := p.(Relog)
				source = &relog.Source
				duplicate = relog.Duplicate
				if source.Kind == "plan" {
					consume := intent
					consume.ConsumePlan = &PlanConsumption{source.Key, source.Version, n.context.Plans[source.Key].ConfirmedMeal}
					out = append(out, consume)
				}
			}
			for _, it := range r.NewItems {
				if it.OpID == o.OpID {
					write := intent
					write.NewItem = &NewItemWrite{it.Index, it.Item, source, duplicate}
					out = append(out, write)
				}
			}
		case Fix, Move, MoveDay, Remove:
			for _, step := range r.Steps {
				if step.OpID == o.OpID {
					write := intent
					write.Kind = step.Kind
					write.Mutation = &MutationWrite{ItemID: step.ItemID, Before: *step.Before, After: step.After}
					if fix, ok := p.(Fix); ok {
						write.Mutation.Change = &fix.Change
						write.Mutation.Evidence = &fix.Evidence
					}
					out = append(out, write)
				}
			}
		case SaveDishes:
			spread := r.Spreads[o.OpID]
			intent.Spread = &SpreadWrite{Title: spread.Title}
			for _, index := range spread.PhotoIndexes {
				intent.Spread.PhotoIDs = append(intent.Spread.PhotoIDs, n.context.PhotoIDs[index])
			}
			for i, dish := range spread.Dishes {
				intent.Spread.Dishes = append(intent.Spread.Dishes, DishTemplate{fmt.Sprintf("d%d", i+1), dish})
			}
			out = append(out, intent)
		case Plan:
			preview := r.Plans[o.OpID]
			intent.Plan = &preview
			out = append(out, intent)
		case ProposeGoals:
			proposal := r.Proposals[o.OpID]
			intent.Proposal = &proposal
			out = append(out, intent)
		}
	}
	return clone(out)
}
