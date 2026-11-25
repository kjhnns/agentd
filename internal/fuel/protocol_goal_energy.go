package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

const goalSafetyFactsKey = "consumer.goal_safety_facts/1"

// Read through a separate connection so PUT can hold its writer transaction.
func (s *Service) protocolGoalInput(ctx context.Context, doc goals.Doc, tz string) (goals.Input, error) {
	if doc.TZ != "" {
		tz = doc.TZ
	}
	loc, err := protocolLoadLocation(tz)
	if err != nil || tz == "" {
		loc = s.locOr()
	}
	in := goals.Input{Date: s.o.Now().In(loc).Format("2006-01-02")}
	u := url.URL{Scheme: "file", Path: s.o.StorePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return in, err
	}
	defer db.Close()
	if tz == "" && s.o.AccountID != "" {
		var offset string
		err := db.QueryRowContext(ctx, "SELECT value FROM store_metadata WHERE key='protocol.utc_offset'").Scan(&offset)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return in, err
		}
		seconds, _ := strconv.Atoi(offset)
		in.Date = s.o.Now().In(protocolOffsetZone(seconds)).Format("2006-01-02")
	}
	var weight float64
	err = db.QueryRowContext(ctx, `SELECT kg FROM weights WHERE deleted_at IS NULL AND record_date<=? ORDER BY record_date DESC,created_at DESC,id DESC LIMIT 1`, in.Date).Scan(&weight)
	if err == nil {
		in.WeightKg = &weight
	} else if !errors.Is(err, sql.ErrNoRows) {
		return in, err
	}
	err = db.QueryRowContext(ctx, `SELECT coalesce(sum(kcal),0),coalesce(sum(minutes),0) FROM workouts WHERE deleted_at IS NULL AND record_date=?`, in.Date).Scan(&in.WorkoutKcal, &in.WorkoutMinutes)
	return in, err
}

// Keep the last complete basis after saving clears the interview draft.
func (s *Service) protocolCheckGoalsPut(ctx context.Context, db *sqlstore.ConsumerTransaction, doc goals.Doc) (string, error) {
	var facts goals.Facts
	raw, err := db.LocalMeta(ctx, goalSafetyFactsKey)
	if err != nil {
		return "", err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &facts); err != nil {
			return "", err
		}
	}
	raw, err = db.LocalMeta(ctx, goalDraftKey)
	if err != nil {
		return "", err
	}
	if raw != "" {
		var draft ProtocolGoalDraft
		if err := json.Unmarshal([]byte(raw), &draft); err != nil {
			return "", err
		}
		if s.o.Now().Sub(draft.UpdatedAt).Hours() < 30*24 {
			// Current corrections take precedence over the retained basis.
			facts = protocolMergeGoalFacts(facts, draft.Facts)
		}
	}
	input, err := s.protocolGoalInput(ctx, doc, "")
	if err != nil {
		return "", err
	}
	if input.WeightKg != nil {
		facts.WeightKG = input.WeightKg
	}
	if !goals.Basis(facts).Complete {
		return "", nil
	}
	if line := protocolGoalsRefusal(doc, facts, "", true, s.o.Now(), input); line != "" {
		return "", consumerInvalid("goals", line)
	}
	rawFacts, err := json.Marshal(facts)
	if err != nil {
		return "", err
	}
	return string(rawFacts), nil
}

// Keep known safety facts when a new interview supplies only a partial correction.
func protocolMergeGoalFacts(old, patch goals.Facts) goals.Facts {
	age := patch.AgeYears
	if age != nil && *age < 18 {
		patch.AgeYears = nil
	}
	merged, issues := goals.MergeFacts(old, patch)
	if len(issues) > 0 {
		return patch
	}
	if age != nil {
		merged.AgeYears = age
	}
	return merged
}
