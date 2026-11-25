package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

const goalSafetyKey = "consumer.goal_safety/1"

type protocolGoalSafety struct {
	Ineligible  bool        `json:"ineligible"`
	AgeStatedAt time.Time   `json:"age_stated_at,omitempty"`
	Facts       goals.Facts `json:"facts"`
}

// Every goals guard reads this independent account record.
func protocolReadGoalSafety(ctx context.Context, db consumerMetaReader) (protocolGoalSafety, error) {
	var safety protocolGoalSafety
	raw, err := db.LocalMeta(ctx, goalSafetyKey)
	if err != nil {
		return safety, err
	}
	if raw != "" {
		err = json.Unmarshal([]byte(raw), &safety)
		return safety, err
	}

	return safety, nil
}

func completeSafetyFacts(f goals.Facts) bool {
	return f.Sex != nil && f.AgeYears != nil && f.HeightCM != nil && f.WeightKG != nil && f.Activity != nil
}

// Only a goals turn can update eligibility or the retained interview basis.
func (e *ProtocolExecutor) rememberGoalSafety(ctx context.Context, facts, patch goals.Facts) error {
	return e.guarded(ctx, func() error {
		safety, err := protocolReadGoalSafety(ctx, e.Service.local.db)
		if err != nil {
			return err
		}
		if patch.AgeYears != nil {
			safety.Ineligible = *patch.AgeYears < 18
			safety.AgeStatedAt = e.Service.o.Now()
		}
		facts = protocolMergeGoalFacts(safety.Facts, facts)
		if completeSafetyFacts(facts) {
			safety.Facts = goals.Facts{Sex: facts.Sex, AgeYears: facts.AgeYears, HeightCM: facts.HeightCM, WeightKG: facts.WeightKG, Activity: facts.Activity}
		}
		raw, err := json.Marshal(safety)
		if err != nil {
			return err
		}
		return e.Service.local.db.SetLocalMeta(ctx, goalSafetyKey, string(raw))
	})
}

func goalHasEnergy(doc goals.Doc) bool {
	if doc.Energy != nil {
		return true
	}
	for _, t := range doc.Targets {
		if t.Metric == "kcal" {
			return true
		}
	}
	return false
}

func (s *Service) protocolGoalsGuard(ctx context.Context, db consumerMetaReader, doc goals.Doc, facts goals.Facts, message string, pasted bool, input goals.Input) (string, error) {
	safety, err := protocolReadGoalSafety(ctx, db)
	if err != nil {
		return "", err
	}
	if safety.Ineligible && goalHasEnergy(doc) {
		return goalMinorReply, nil
	}
	facts = protocolMergeGoalFacts(facts, safety.Facts)
	return protocolGoalsRefusal(doc, facts, message, pasted, s.o.Now(), input), nil
}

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

// PUT preserves C7 direct authority only when no complete basis is known.
func (s *Service) protocolCheckGoalsPut(ctx context.Context, db *sqlstore.ConsumerTransaction, doc goals.Doc) error {
	safety, err := protocolReadGoalSafety(ctx, db)
	if err != nil {
		return err
	}
	if safety.Ineligible && goalHasEnergy(doc) {
		return consumerInvalid("goals", goalMinorReply)
	}
	if !completeSafetyFacts(safety.Facts) {
		return nil
	}
	input, err := s.protocolGoalInput(ctx, doc, "")
	if err != nil {
		return err
	}
	line, err := s.protocolGoalsGuard(ctx, db, doc, goals.Facts{}, "", true, input)
	if err != nil {
		return err
	}
	if line != "" {
		return consumerInvalid("goals", line)
	}
	return nil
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
