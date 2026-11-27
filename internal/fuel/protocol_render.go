package fuel

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// ProtocolRenderedReply carries the two existing app response shapes.
// Dropped contains rejection codes only. AdviceKeys can enter trusted history.
type ProtocolRenderedReply struct {
	Log        LogResponse
	Entry      entryResponse
	Dropped    []turnproto.Issue
	AdviceKeys []string
}

// RenderProtocolReply renders a committed receipt without I/O or model calls.
// The caller must capture current cards and snapshot from the receipt's account.
// Pending, failed and uncertain turns have no receipt and must not call this API.
// Nothing invokes this renderer until the separately gated route is integrated.
func RenderProtocolReply(receipt ProtocolReceipt, current ProtocolReplySnapshot) (ProtocolRenderedReply, error) {
	if receipt.Schema != "fuel.turn.receipt/1" || receipt.TurnID == "" || receipt.Entry.ID != receipt.TurnID || receipt.Entry.Failed || receipt.Entry.Agent == agentPending {
		return ProtocolRenderedReply{}, errors.New("protocol reply: committed receipt required")
	}
	if current.Snapshot.Date != receipt.Entry.Date {
		return ProtocolRenderedReply{}, errors.New("protocol reply: snapshot date does not match entry")
	}
	r := protocolReplyRenderer{receipt: receipt, current: current, dropped: []turnproto.Issue{}, advice: []string{}}
	cards := []ItemState{}
	for _, id := range receipt.Entry.ItemIDs {
		found := false
		for _, card := range current.Items {
			if card.ItemID != id {
				continue
			}
			if card.EntryID != receipt.Entry.ID {
				return ProtocolRenderedReply{}, errors.New("protocol reply: item entry does not match")
			}
			cards = append(cards, card)
			found = true
			break
		}
		if !found {
			return ProtocolRenderedReply{}, errors.New("protocol reply: current item card missing")
		}
	}
	optional, widgets := r.optional()
	compact := receipt.Execution != nil && (receipt.Execution.Profile == "compact/2" || receipt.Execution.Profile == "compact/3")
	if compact && len(receipt.Plans) > 0 {
		optional = nil
	}
	blocks := []Block{}
	if receipt.FixedReply != "" {
		blocks = append(blocks, textBlock(receipt.FixedReply))
	}
	if receipt.Confirm != nil {
		c := receipt.Confirm
		blocks = append(blocks, Block{Type: "confirm", PendingID: c.PendingID, Question: c.Question, AcceptLabel: c.AcceptLabel, RefuseLabel: c.RefuseLabel})
	}

	if line := protocolConfirmation(receipt); line != "" {
		blocks = append(blocks, textBlock(line))
	}
	if receipt.Clinical {
		blocks = append(blocks, textBlock("For medical questions, please contact a clinician."))
		if !protocolHasIntakeChanges(receipt) && len(receipt.Spreads) == 0 {
			blocks = append(blocks, textBlock(chatClinicalNoLog))
		}
	} else {
		for _, ask := range receipt.Ask {
			switch ask.Purpose {
			case "scope":
				if protocolMenuQuestion(receipt) {
					blocks = append(blocks, textBlock(r.menuFallback()))
				} else {
					blocks = append(blocks, textBlock(protocolScopeText))
				}
			case "identity":
				line := "I am Fuel's food and nutrition assistant."
				if receipt.Turn.Provider != "" && receipt.Turn.Model != "" {
					line += " This turn uses " + protocolReplyLabel(receipt.Turn.Provider) + " model " + protocolReplyLabel(receipt.Turn.Model) + "."
				}
				blocks = append(blocks, textBlock(line))
			case "no_food":
				blocks = append(blocks, textBlock(noFoodText))
			}
		}
		for _, line := range optional {
			blocks = append(blocks, textBlock(line))
		}
	}
	for _, plan := range receipt.Plans {
		if plan.Consumable {
			blocks = append(blocks, textBlock(protocolPlanSentence(plan)))
			continue
		}
		for _, food := range plan.Items {
			blocks = append(blocks, textBlock(protocolFoodValues(food)))
		}
		if len(plan.Items) > 0 {
			best := plan.Items[0]
			for _, food := range plan.Items[1:] {
				if food.ProteinG > best.ProteinG {
					best = food
				}
			}
			blocks = append(blocks, textBlock(protocolPlainLabel(best.Item)+" provides the most protein in these portions."))
		}
	}
	if len(blocks) == 0 {
		line := ""
		for _, template := range []string{"choose_item", "choose_date", "choose_amount", "supply_photo", "choose_source", "choose_plan", "confirm_duplicate"} {
			if question := r.question(template); question != "" {
				if line != "" {
					line += " "
				}
				line += question
			}
		}
		if line == "" {
			if protocolMenuQuestion(receipt) {
				line = r.menuFallback()
			} else {
				line = protocolNoAnswerText
			}
		}
		blocks = append(blocks, textBlock(line))
	}
	// Saving a spread also counts as a write in the legacy chat renderer.
	wrote := protocolHasIntakeChanges(receipt)
	widgetWrite := wrote || len(receipt.Spreads) > 0
	if widgetWrite || len(widgets) == 0 && !receipt.Clinical && len(receipt.Plans) == 0 {
		widgets = append([]string{"macros_today"}, widgets...)
	}
	seen := map[string]bool{}
	for _, w := range widgets {
		if seen[w] {
			continue
		}
		seen[w] = true
		var added map[string]*float64
		if w == "macros_today" && widgetWrite {
			added = protocolReplyAdded(receipt, current.Snapshot.Date)
		}
		if b, ok := widgetBlock(w, current.Snapshot, added); ok {
			blocks = append(blocks, b)
		}
	}
	for _, sp := range receipt.Spreads {
		sp := sp
		blocks = append(blocks, Block{Type: "spread", Spread: &sp})
	}
	if len(receipt.Plans) > 0 {
		line := "Nothing logged."
		if wrote {
			line = "The planned items were not logged."
		}
		blocks = append(blocks, textBlock(line))
	}
	if protocolHasIntakeChanges(receipt) && receipt.RevertedTurnID == "" && !current.Reverted {
		blocks = append(blocks, Block{Type: "undo", TurnID: receipt.TurnID})
	}
	photos := append([]string{}, receipt.Entry.PhotoIDs...)
	log := LogResponse{Status: StatusDone, EntryID: receipt.Entry.ID, Intent: receipt.Entry.Intent, Transcript: receipt.Entry.Transcript, PhotoIDs: photos, Items: cards, Blocks: blocks, Snapshot: current.Snapshot}
	entry := entryResponse{Status: log.Status, EntryID: log.EntryID, PhotoIDs: photos, Items: cards, Blocks: blocks, Snapshot: current.Snapshot}
	return ProtocolRenderedReply{Log: log, Entry: entry, Dropped: r.dropped, AdviceKeys: r.advice}, nil
}

func protocolHasIntakeChanges(r ProtocolReceipt) bool {
	for _, c := range r.Changes {
		switch c.Kind {
		case turnproto.AddKind, turnproto.FixKind, turnproto.RemoveKind, turnproto.MoveKind, turnproto.RelogKind:
			if c.Before != nil || c.After != nil {
				return true
			}
		}
	}
	return false
}

func protocolConfirmation(r ProtocolReceipt) string {
	lines := []string{}
	summaries := map[string]ProtocolMoveDayReceipt{}
	for _, day := range r.MoveDays {
		summaries[day.OpID] = day
	}
	rendered := map[string]bool{}
	for i, c := range r.Changes {
		if day, ok := summaries[c.OpID]; ok && c.Kind == turnproto.MoveKind {
			if !rendered[c.OpID] {
				lines = append(lines, protocolMoveDayLine(day, false))
				rendered[c.OpID] = true
			}
			continue
		}
		name := ""
		if c.After != nil {
			name = protocolItemLabel(c.After.Item)
		} else if c.Before != nil {
			name = protocolItemLabel(c.Before.Item)
		}
		line := ""
		switch c.Kind {
		case turnproto.AddKind, turnproto.RelogKind:
			if c.After == nil {
				continue
			}
			verb := "Logged"
			if c.Kind == turnproto.RelogKind {
				verb = "Relogged"
			}
			amount := protocolFoodAmount(*c.After)
			if amount == "" {
				amount = "amount unspecified"
			}
			line = verb + " " + name + " (" + amount + ", " + protocolReplyEnergy(c.After.Kcal) + " kcal)"
			if c.Date != "" && c.Date != r.Turn.Date {
				line += " for " + protocolDayWords(c.Date, r.Turn.Date)
			}
		case turnproto.FixKind:
			if c.After == nil {
				continue
			}
			line = "Updated " + name
			if c.Before != nil {
				before, after := *c.Before, *c.After
				parts := protocolChangeValues(c, r.ReplyMetrics)
				if protocolFoodAmount(before) != protocolFoodAmount(after) || c.Proportional && before.Kcal != after.Kcal {
					line = "Changed " + name + " from " + protocolAmountEnergy(before) + " to " + protocolAmountEnergy(after)
				} else if len(parts) > 0 {
					line = "Changed " + name
				} else if len(c.RowIDs) == 0 && protocolSameFood(before, after) {
					line = "Kept " + name + " unchanged"
				}
				if len(parts) > 0 {
					line += ": " + protocolNaturalList(parts)
				}
			}
			if c.BeforeShare != nil && c.AfterShare != nil && *c.BeforeShare != *c.AfterShare && c.AfterBase != nil && c.Before != nil && protocolFoodAmount(*c.Before) == protocolFoodAmount(*c.After) {
				line = "Set " + name + "'s serving to " + protocolAmountEnergy(*c.AfterBase)
				if c.Before != nil {
					if parts := protocolChangeValues(c, r.ReplyMetrics); len(parts) > 0 {
						line += ": " + protocolNaturalList(parts)
					}
				}
			}
			if parts := protocolChangedPlacement(c); len(parts) > 0 {
				line += ", " + protocolNaturalList(parts)
			}
			for _, move := range r.Changes[i+1:] {
				if _, bulk := summaries[move.OpID]; bulk {
					continue
				}
				if move.Kind == turnproto.MoveKind && c.ItemID != "" && (move.PreviousItemID == c.ItemID || move.ItemID == c.ItemID) && move.Date != move.PreviousDate {
					line += " and moved it to " + protocolDayWords(move.Date, r.Turn.Date)
					if parts := protocolChangedPlacement(move); len(parts) > 0 {
						line += ", " + protocolNaturalList(parts)
					}
					break
				}
			}
		case turnproto.RemoveKind:
			if c.Before == nil || c.After != nil {
				continue
			}
			line = "Removed " + name + " (" + protocolFoodSummary(*c.Before) + ")"
			if c.Date != "" && c.Date != r.Turn.Date {
				line += " from " + protocolDayWords(c.Date, r.Turn.Date)
			}
		case turnproto.MoveKind:
			if c.Before == nil || c.After == nil {
				continue
			}
			combined := false
			for _, prior := range r.Changes[:i] {
				combined = combined || prior.Kind == turnproto.FixKind && prior.ItemID != "" && (prior.ItemID == c.PreviousItemID || prior.ItemID == c.ItemID) && c.Date != c.PreviousDate
			}
			if combined {
				continue
			}
			if c.PreviousDate == "" || c.Date == c.PreviousDate {
				line = "Kept " + name + " unchanged for " + protocolDayWords(c.Date, r.Turn.Date)
				if parts := protocolChangedPlacement(c); len(parts) > 0 {
					line += ", " + protocolNaturalList(parts)
				}
			} else {
				line = "Moved " + name + " to " + protocolDayWords(c.Date, r.Turn.Date)
				if parts := protocolChangedPlacement(c); len(parts) > 0 {
					line += ", " + protocolNaturalList(parts)
				}
			}
		case turnproto.SaveDishesKind:
			if r.Turn.Mode != "later" {
				continue
			}
			for _, sp := range r.Spreads {
				if sp.ID != c.SpreadID {
					continue
				}
				noun := "dishes"
				if len(sp.Dishes) == 1 {
					noun = "dish"
				}
				line = fmt.Sprintf("Saved %d %s for later", len(sp.Dishes), noun)
			}
		}
		if line != "" {
			lines = append(lines, line+".")
		}
	}
	return strings.Join(lines, " ")
}

// Quote unusual labels as a whole so embedded punctuation stays intact.
func protocolItemLabel(s string) string {
	plain := protocolPlainLabel(s)
	if plain != s || strings.ContainsAny(s, "\"\\<>") || strings.Contains(s, ". ") {
		return protocolReplyLabel(s)
	}
	return plain
}

func protocolReplyEnergy(kcal float64) string {
	return strconv.FormatFloat(math.Round(kcal), 'f', 0, 64)
}

func protocolFoodSummary(f turnproto.Food) string {
	value := protocolReplyEnergy(f.Kcal) + " kcal"
	if amount := protocolFoodAmount(f); amount != "" {
		return amount + ", " + value
	}
	return value
}

func protocolAmountEnergy(f turnproto.Food) string {
	if amount := protocolFoodAmount(f); amount != "" {
		return amount + " (" + protocolReplyEnergy(f.Kcal) + " kcal)"
	}
	return protocolReplyEnergy(f.Kcal) + " kcal"
}

func protocolDayWords(date, today string) string {
	if date == today {
		return "today"
	}
	if date == dateAdd(today, -1) {
		return "yesterday"
	}
	if date == dateAdd(today, 1) {
		return "tomorrow"
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "the selected day"
	}
	return day.Format("Mon 2 Jan")
}

func protocolReplyMacros(f turnproto.Food) Macros {
	return Macros{Kcal: known(toTenth(f.Kcal)), Protein: known(toTenth(f.ProteinG)), Carbs: known(toTenth(f.CarbsG)), NetCarbs: tenthFromPtr(f.NetCarbsG), Fat: known(toTenth(f.FatG)), SatFat: known(toTenth(f.SatFatG)), Fiber: tenthFromPtr(f.FiberG), VolumeML: tenthFromPtr(f.VolumeML), CaffeineMG: tenthFromPtr(f.CaffeineMG), AlcoholG: tenthFromPtr(f.AlcoholG)}
}

func protocolReplyAdded(r ProtocolReceipt, date string) map[string]*float64 {
	deltas := []Macros{}
	for _, c := range r.Changes {
		switch c.Kind {
		case turnproto.AddKind, turnproto.RelogKind:
			if c.After != nil && c.Date == date {
				deltas = append(deltas, protocolReplyMacros(*c.After))
			}
		case turnproto.FixKind:
			if c.Date == date && c.Before != nil && c.After != nil {
				deltas = append(deltas, protocolReplyMacros(*c.After).Add(protocolReplyMacros(*c.Before).Scale(-1)))
			}
		case turnproto.RemoveKind:
			if c.Date == date && c.Before != nil {
				deltas = append(deltas, protocolReplyMacros(*c.Before).Scale(-1))
			}
		case turnproto.MoveKind:
			if c.PreviousDate == "" || c.Date == c.PreviousDate {
				continue
			}
			if c.Before != nil && c.PreviousDate == date {
				deltas = append(deltas, protocolReplyMacros(*c.Before).Scale(-1))
			}
			if c.After != nil && c.Date == date {
				deltas = append(deltas, protocolReplyMacros(*c.After))
			}
		}
	}
	return addedOf(deltas)
}

func (r *protocolReplyRenderer) planBudgets(p ProtocolPlanReceipt) []string {
	lines := []string{}
	if p.Goals != nil {
		for _, state := range p.Goals.States {
			state = r.planBudgetState(p.Date, state)
			if text := protocolBudgetText(state); text != "" {
				lines = append(lines, "With the plan: "+text)
			}
		}
		return lines
	}
	for _, b := range p.Budgets {
		// The executor freezes previews before the turn's food writes.
		// Rebase legacy previews onto the supplied post-commit snapshot.
		unknown := 0
		if p.Date == r.current.Snapshot.Date {
			states := append(append([]MacroState{}, r.current.Snapshot.Macros...), r.current.Snapshot.Intake...)
			for _, budget := range r.current.Snapshot.Budgets {
				states = append(states, budget.MacroState)
			}
			for _, state := range states {
				if state.Key != b.Key {
					continue
				}
				b.Consumed, b.Target, unknown = state.Consumed, state.Target, state.UnknownRows
				b.After, b.LeftAfter = nil, nil
				if b.Adds != nil {
					b.After = protocolFloat(round1(b.Consumed + *b.Adds))
					if b.Target != nil {
						b.LeftAfter = protocolFloat(round1(*b.Target - *b.After))
					}
				}
			}
		}
		line := "With the plan, " + protocolReplyLabel(b.Label) + ": "
		if b.After == nil {
			line += "unknown after intake"
		} else {
			line += protocolReplyNumber(*b.After) + " " + b.Unit + " after intake"
		}
		if b.Adds != nil {
			line += " (adds " + protocolReplyNumber(*b.Adds) + " " + b.Unit + ")"
		}
		if b.Target != nil {
			line += ", target " + protocolReplyNumber(*b.Target) + " " + b.Unit
		}
		if b.LeftAfter != nil {
			line += ", left " + protocolReplyNumber(*b.LeftAfter) + " " + b.Unit
		}
		if unknown > 0 {
			line += fmt.Sprintf("; %d items unknown", unknown)
		}
		lines = append(lines, line+".")
	}
	return lines
}

// Re-evaluate frozen targets after other food writes in this turn.
func (r *protocolReplyRenderer) planBudgetState(date string, state goals.State) goals.State {
	if !protocolHasIntakeChanges(r.receipt) {
		return state
	}
	var delta float64
	var unknown int
	for day, totals := range r.receipt.Days {
		if state.Period == "week" {
			if day < mondayOf(date) || day > date {
				continue
			}
		} else if day != date {
			continue
		}
		delta += totals.After.Values[state.Metric] - totals.Before.Values[state.Metric]
		// The evaluator's Unknown input counts items on the preview date.
		if day == date {
			unknown += totals.After.Unknown[state.Metric] - totals.Before.Unknown[state.Metric]
		}
	}
	if delta == 0 && unknown == 0 || state.Target == nil || state.Unresolved != "" {
		return state
	}
	target := goals.Target{Metric: state.Metric, Kind: state.Kind, Period: state.Period, Value: goals.Value{Abs: state.Target}}
	if state.Kind == "range" && state.High != nil && *state.Target > 0 {
		target.Tolerance = protocolFloat(*state.High / *state.Target - 1)
	}
	values := map[string]float64{state.Metric: state.Consumed + delta}
	doc := goals.Doc{Schema: goals.Schema, Metrics: r.current.Metrics, Targets: []goals.Target{target}}
	result := goals.Evaluate(doc, goals.Input{Date: date, Intake: values, WeekIntake: values, Unknown: map[string]int{state.Metric: state.UnknownItems + unknown}})
	if len(result.States) == 1 {
		state.Consumed, state.Status, state.UnknownItems = result.States[0].Consumed, result.States[0].Status, result.States[0].UnknownItems
	}
	return state
}

func protocolNaturalList(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}
func protocolMenuQuestion(r ProtocolReceipt) bool {
	if len(r.Entry.PhotoIDs) == 0 || protocolHasIntakeChanges(r) {
		return false
	}
	for _, p := range r.Plans {
		if !p.Consumable {
			return true
		}
	}
	return false
}
func (r *protocolReplyRenderer) menuFallback() string {
	reason := r.menuReason()
	return reason + " I could not identify a menu pick from this answer; please name the dishes you are considering. Nothing logged."
}
func (r *protocolReplyRenderer) menuReason() string {
	day := r.receipt.Days[r.receipt.Turn.Date]
	if day.Goals == nil {
		return "No goals are set; lean protein and vegetables are a sensible default."
	}
	for _, state := range day.Goals.States {
		if state.Target == nil {
			continue
		}
		if state.Kind == "floor" && state.Status == "under" {
			return "Choose a dish that helps meet your " + strings.ToLower(state.Label) + " goal."
		}
		if state.Kind == "cap" {
			return "Choose a dish that fits your " + strings.ToLower(state.Label) + " limit."
		}
	}
	return "Choose a balanced meal that fits your goals."
}

func protocolPlanSentence(plan ProtocolPlanReceipt) string {
	value := func(metric, unit string) string {
		if plan.Totals.Unknown[metric] > 0 {
			return "an unknown amount of " + strings.TrimPrefix(unit, "g ")
		}
		return protocolReplyNumber(plan.Totals.Values[metric]) + " " + unit
	}
	return "That plan has " + value("kcal", "kcal") + ", " + value("protein_g", "g protein") + ", " + value("carbs_g", "g carbs") + ", " + value("fat_g", "g fat") + " (" + value("sat_fat_g", "g saturated") + ") and " + value("fiber_g", "g fibre") + "."
}

func protocolPlainLabel(s string) string {
	plain, err := strconv.Unquote(protocolReplyLabel(s))
	if err != nil {
		return ""
	}
	return plain
}

// Numeric fixes scale their entire nutrient vector from the stored base.
func protocolChangeValues(c ProtocolChange, metrics map[string]goals.Metric) []string {
	if c.Proportional || c.Before == nil || c.After == nil {
		return nil
	}
	return protocolChangedValues(*c.Before, *c.After, metrics)
}

// Report direct changes and suppress values explained by portion scaling.
func protocolChangedValues(before, after turnproto.Food, metrics ...map[string]goals.Metric) []string {
	oldValues, newValues := protocolStoredValues(before), protocolStoredValues(after)
	for key, value := range before.Custom {
		oldValues[key] = value
	}
	for key, value := range after.Custom {
		newValues[key] = value
	}
	for key := range oldValues {
		if _, ok := newValues[key]; !ok {
			newValues[key] = nil
		}
	}
	keys := []string{}
	for key := range newValues {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	scale, portionChanged := 1.0, protocolFoodAmount(before) != protocolFoodAmount(after)
	if portionChanged {
		if before.Kind == "drink" && before.VolumeML != nil && after.VolumeML != nil && *before.VolumeML > 0 {
			scale = *after.VolumeML / *before.VolumeML
		} else if before.PortionG != nil && after.PortionG != nil && *before.PortionG > 0 {
			scale = *after.PortionG / *before.PortionG
		}
	}
	parts := []string{}
	if before.Item != after.Item {
		parts = append(parts, "renamed from "+protocolItemLabel(before.Item))
	}
	brew := func(f turnproto.Food) string {
		if f.Levers == nil || f.Levers.BrewMethod == nil {
			return "unknown"
		}
		return *f.Levers.BrewMethod
	}
	if brew(before) != brew(after) {
		parts = append(parts, "brew method "+brew(before)+" to "+brew(after))
	}
	labels := map[string]string{"kcal": "energy", "protein_g": "protein", "carbs_g": "carbohydrate", "net_carbs_g": "net carbohydrate", "fat_g": "fat", "sat_fat_g": "saturated fat", "fiber_g": "fibre", "sugar_g": "sugar", "caffeine_mg": "caffeine", "alcohol_g": "alcohol", "psyllium_g": "psyllium", "beta_glucan_g": "beta-glucan", "nuts_g": "tree nuts", "pulses_g": "pulses", "plant_protein_g": "plant protein"}
	for _, key := range keys {
		old, next := oldValues[key], newValues[key]
		if key == "portion_g" || key == "volume_ml" || reflect.DeepEqual(old, next) || portionChanged && key == "kcal" {
			continue
		}
		if portionChanged && old != nil && next != nil {
			expected := round1(*old * scale)
			if strings.HasPrefix(key, "x_") {
				expected = *old * scale
			}
			if protocolSameMetric(&expected, next) {
				continue
			}
		}
		label, unit := labels[key], "g"
		if key == "kcal" {
			unit = "kcal"
		} else if key == "caffeine_mg" {
			unit = "mg"
		}
		if label == "" {
			label, unit = "custom nutrient", ""
			if len(metrics) > 0 {
				if m, ok := metrics[0][key]; ok {
					label, unit = protocolPlainLabel(m.Label), m.Unit
				}
			}
		}
		value := func(v *float64) string {
			if v == nil {
				return "unknown"
			}
			number := protocolReplyNumber(*v)
			if strings.HasPrefix(key, "x_") {
				number = protocolCustomNumber(*v)
			}
			return strings.TrimSpace(number + " " + unit)
		}
		if strings.HasPrefix(key, "x_") && old != nil && next != nil {
			before, after := protocolCustomPair(*old, *next)
			parts = append(parts, label+" "+strings.TrimSpace(before+" "+unit)+" to "+strings.TrimSpace(after+" "+unit))
			continue
		}
		parts = append(parts, label+" "+value(old)+" to "+value(next))
	}
	return parts
}

// Preserve every stored numeric value without converting through legacy macros.
func protocolStoredValues(f turnproto.Food) map[string]*float64 {
	values := map[string]*float64{
		"portion_g": f.PortionG, "volume_ml": f.VolumeML, "kcal": &f.Kcal,
		"protein_g": &f.ProteinG, "carbs_g": &f.CarbsG, "net_carbs_g": f.NetCarbsG,
		"fat_g": &f.FatG, "sat_fat_g": &f.SatFatG, "fiber_g": f.FiberG,
		"sugar_g": f.SugarG, "caffeine_mg": f.CaffeineMG, "alcohol_g": f.AlcoholG,
	}
	if f.Levers != nil {
		values["psyllium_g"] = f.Levers.PsylliumG
		values["beta_glucan_g"] = f.Levers.BetaGlucanG
		values["nuts_g"] = f.Levers.NutsG
		values["pulses_g"] = f.Levers.PulsesG
		values["plant_protein_g"] = f.Levers.PlantProteinG
	}
	return values
}

func protocolChangedPlacement(c ProtocolChange) []string {
	parts := []string{}
	if !reflect.DeepEqual(c.BeforeCount, c.AfterCount) && c.BeforeCount != nil && c.AfterCount != nil {
		// Amounts already describe the serving change when a weight or volume exists.
		if c.Before == nil || c.After == nil || protocolFoodAmount(*c.Before) == protocolFoodAmount(*c.After) {
			parts = append(parts, "count "+protocolReplyNumber(*c.BeforeCount)+" to "+protocolReplyNumber(*c.AfterCount))
		}
	}
	if c.BeforeAt != nil && c.AfterAt != nil && c.BeforeAt.In(c.AfterAt.Location()).Format("15:04") != c.AfterAt.Format("15:04") {
		parts = append(parts, "time "+c.BeforeAt.In(c.AfterAt.Location()).Format("15:04")+" to "+c.AfterAt.Format("15:04"))
	}
	return parts
}

// protocolCustomNumber shows a custom metric value: one decimal from 1 up,
// two significant digits below 1, so a small value does not read as 0 and a
// long float never reaches the user.
func protocolCustomNumber(v float64) string {
	if math.Abs(v) >= 1 || v == 0 {
		return protocolReplyNumber(v)
	}
	return strconv.FormatFloat(v, 'g', 2, 64)
}

// protocolCustomPair shows a change of a custom value with the fewest digits
// that still tell the old value from the new one: a change must read as a
// change, and a long float appears only when the difference is that small.
func protocolCustomPair(before, after float64) (string, string) {
	a, b := protocolCustomNumber(before), protocolCustomNumber(after)
	for digits := 3; a == b && before != after && digits <= 17; digits++ {
		a, b = strconv.FormatFloat(before, 'g', digits, 64), strconv.FormatFloat(after, 'g', digits, 64)
	}
	if a == b && before != after {
		a, b = strconv.FormatFloat(before, 'g', -1, 64), strconv.FormatFloat(after, 'g', -1, 64)
	}
	return a, b
}

// protocolMetricWords makes a readable name from a custom metric id when its
// label is gone with the goals that defined it ("x_servings" reads "Servings").
func protocolMetricWords(id string) string {
	words := strings.TrimSpace(strings.ReplaceAll(strings.TrimPrefix(id, "x_"), "_", " "))
	if words == "" {
		return "Custom metric"
	}
	return strings.ToUpper(words[:1]) + words[1:]
}
