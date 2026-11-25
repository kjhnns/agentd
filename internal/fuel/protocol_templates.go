package fuel

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// The catalogue stays English, like the legacy code-owned replies.
var protocolReplyTemplates = map[string]struct{ kind, literal string }{
	"values":            {"note", "Here are the requested values."},
	"goal_proposal":     {"note", "Consider these goals."},
	"budget_status":     {"note", "{0}"},
	"missing_source":    {"note", "That source is unavailable."},
	"food_assumption":   {"assumption", "{0}"},
	"choose_item":       {"question", "Which item?"},
	"choose_date":       {"question", "Which date?"},
	"choose_amount":     {"question", "What amount?"},
	"supply_photo":      {"question", "Please provide the photo."},
	"choose_source":     {"question", "Which source?"},
	"choose_plan":       {"question", "Which plan?"},
	"confirm_duplicate": {"question", "Was this another serving?"},
	"consider":          {"advice", "Consider {0}."},
	"compare":           {"advice", "Compare {0} with {1}."},
}

var protocolQuestionReasons = map[string]string{
	"choose_item": "item", "choose_date": "date", "choose_amount": "amount",
	"supply_photo": "photo", "choose_source": "source", "choose_plan": "plan",
	"confirm_duplicate": "duplicate",
}

const protocolScopeText = "This chat handles food, drinks, supplements, training fuel, nutrition goals and the app."
const protocolNoAnswerText = "Please ask about a food, amount or nutrition goal."

// Quote labels so their contents remain data inside code sentences.
func protocolReplyLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2014' {
			return ' '
		}
		return r
	}, s)
	return strconv.Quote(strings.Join(strings.Fields(s), " "))
}

func protocolReplyNumber(n float64) string { return strconv.FormatFloat(round1(n), 'f', -1, 64) }

func protocolFoodAmount(f turnproto.Food) string {
	if f.Kind == "drink" && f.VolumeML != nil {
		return protocolReplyNumber(*f.VolumeML) + " ml"
	}
	if f.PortionG != nil {
		return protocolReplyNumber(*f.PortionG) + " g"
	}
	if f.VolumeML != nil {
		return protocolReplyNumber(*f.VolumeML) + " ml"
	}
	return ""
}

func protocolAssumption(f turnproto.Food) string {
	name, amount := protocolReplyLabel(f.Item), protocolFoodAmount(f)
	switch f.Assumption {
	case "all_eaten":
		return "Assumed all of " + name + " was eaten."
	case "portion_estimate":
		if amount != "" {
			return "Estimated " + name + " at about " + amount + "."
		}
	case "edible_part":
		if amount != "" {
			return "Used about " + amount + " of the edible part of " + name + "."
		}
	case "label_scaled":
		if amount != "" {
			return "Scaled the label for " + name + " to " + amount + "."
		}
	case "default_drink":
		if f.VolumeML != nil {
			return "Assumed " + protocolReplyNumber(*f.VolumeML) + " ml for " + name + "."
		}
	}
	return ""
}

func protocolFoodValues(f turnproto.Food) string {
	return protocolReplyLabel(f.Item) + ": about " + protocolReplyNumber(f.Kcal) + " kcal and " + protocolReplyNumber(f.ProteinG) + " g protein."
}

func protocolBudgetText(s goals.State) string {
	if s.Suspended {
		return goals.EnergySuspendedSentence
	}
	label := protocolReplyLabel(s.Label)
	if s.Unresolved != "" {
		reason := "unavailable inputs"
		switch s.Unresolved {
		case "no_weight":
			reason = "no weight"
		case "no_energy":
			reason = "no energy target"
		}
		return label + ": unresolved (" + reason + ")."
	}
	status := map[string]string{"under": "under target", "ok": "within target", "over": "over target", "ok_incomplete": "within target for known values only"}[s.Status]
	if status == "" || s.Target == nil {
		return ""
	}
	if s.UnknownItems > 0 && s.Status == "ok" {
		status = "within target for known values only"
	}
	line := label + ": " + status + "; consumed " + protocolReplyNumber(s.Consumed) + " " + s.Unit + ", target " + protocolReplyNumber(*s.Target) + " " + s.Unit
	if s.Low != nil && s.High != nil {
		line += " (" + protocolReplyNumber(*s.Low) + " to " + protocolReplyNumber(*s.High) + " " + s.Unit + ")"
	}
	line += ", left " + protocolReplyNumber(*s.Target-s.Consumed) + " " + s.Unit
	if s.UnknownItems > 0 {
		line += fmt.Sprintf("; %d items unknown", s.UnknownItems)
	}
	if s.AdjustedForSafety {
		line += ". Energy target adjusted for safety"
	}
	return line + "."
}
