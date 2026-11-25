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
	Facts       goals.Facts `json:"basis"`
}

// Every goals guard reads this independent account record.
// protocolReadGoalSafety is a pure read: it never writes, so a GET route may call it.
// A missing record is derived from the older stored facts and the draft.
func protocolReadGoalSafety(ctx context.Context, db consumerMetaReader) (protocolGoalSafety, error) {
	safety, _, err := protocolLoadGoalSafety(ctx, db)
	return safety, err
}

// protocolLoadGoalSafety also reports whether the record is stored.
func protocolLoadGoalSafety(ctx context.Context, db consumerMetaReader) (protocolGoalSafety, bool, error) {
	var safety protocolGoalSafety
	raw, err := db.LocalMeta(ctx, goalSafetyKey)
	if err != nil {
		return safety, false, err
	}
	if raw != "" {
		var stored struct {
			protocolGoalSafety
			Facts goals.Facts `json:"facts"`
		}
		err = json.Unmarshal([]byte(raw), &stored)
		safety = stored.protocolGoalSafety
		// Round 20 called the independent basis facts.
		if !completeSafetyFacts(safety.Facts) && completeSafetyFacts(stored.Facts) {
			safety.Facts = stored.Facts
		}
		return safety, true, err
	}

	// No consumer account exists in production, so no further migration is needed.
	old, err := db.LocalMeta(ctx, "consumer.goal_safety_facts/1")
	if err != nil {
		return safety, false, err
	}
	if old != "" {
		var facts goals.Facts
		if err := json.Unmarshal([]byte(old), &facts); err != nil {
			return safety, false, err
		}
		if completeSafetyFacts(facts) {
			safety.Facts = facts
		}
	}
	draftRaw, err := db.LocalMeta(ctx, goalDraftKey)
	if err != nil {
		return safety, false, err
	}
	if draftRaw != "" {
		var draft struct {
			ProtocolGoalDraft
			Ineligible bool `json:"ineligible"`
		}
		if err := json.Unmarshal([]byte(draftRaw), &draft); err != nil {
			return safety, false, err
		}
		// A retained basis predates the active draft, which survives only until save.
		if completeSafetyFacts(draft.Facts) {
			safety.Facts = draft.Facts
		}
		if draft.Facts.AgeYears != nil {
			safety.Ineligible = *draft.Facts.AgeYears < 18
			safety.AgeStatedAt = draft.UpdatedAt
		} else if draft.Ineligible {
			safety.Ineligible = true
			safety.AgeStatedAt = draft.UpdatedAt
		}
	}
	return safety, false, nil
}

// protocolEnsureGoalSafety persists a derived record once, before anything can clear the draft
// it was derived from. Callers hold the account write guard.
func protocolEnsureGoalSafety(ctx context.Context, tx *sqlstore.ConsumerTransaction) (protocolGoalSafety, error) {
	safety, stored, err := protocolLoadGoalSafety(ctx, tx)
	if err != nil || stored {
		return safety, err
	}
	return safety, protocolWriteGoalSafety(ctx, tx, safety)
}

// protocolEnsureGoalSafetyStore is the same for a caller without an open transaction.
// Callers hold the account write guard.
func protocolEnsureGoalSafetyStore(ctx context.Context, db *sqlstore.Store) error {
	return db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
		_, err := protocolEnsureGoalSafety(ctx, tx)
		return err
	})
}

func protocolWriteGoalSafety(ctx context.Context, db interface {
	SetLocalMeta(context.Context, string, string) error
}, safety protocolGoalSafety) error {
	raw, err := json.Marshal(safety)
	if err != nil {
		return err
	}
	return db.SetLocalMeta(ctx, goalSafetyKey, string(raw))
}

func completeSafetyFacts(f goals.Facts) bool {
	return goals.Basis(f).Complete
}

// Only stated ages change eligibility. Only complete valid facts replace the basis.
func (e *ProtocolExecutor) rememberGoalSafety(ctx context.Context, facts, patch goals.Facts) error {
	return e.guarded(ctx, func() error {
		return e.Service.local.db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
			safety, err := protocolReadGoalSafety(ctx, tx)
			if err != nil {
				return err
			}
			if patch.AgeYears != nil {
				safety.Ineligible = *patch.AgeYears < 18
				safety.AgeStatedAt = e.Service.o.Now()
			}
			if completeSafetyFacts(facts) {
				safety.Facts = goals.Facts{Sex: facts.Sex, AgeYears: facts.AgeYears, HeightCM: facts.HeightCM, WeightKG: facts.WeightKG, Activity: facts.Activity}
			}
			return protocolWriteGoalSafety(ctx, tx, safety)
		})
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

// Hide suspended energy guidance from model-facing documents.
func protocolGoalContextDoc(doc *goals.Doc) *goals.Doc {
	if doc == nil || !doc.Ineligible {
		return doc
	}
	copy := *doc
	copy.Energy = nil
	copy.Targets = nil
	for _, target := range doc.Targets {
		if target.Metric != "kcal" {
			copy.Targets = append(copy.Targets, target)
		}
	}
	return &copy
}
