package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const goalSafetyKey = "consumer.goal_safety/1"

type protocolGoalSafety struct {
	Ineligible  bool              `json:"ineligible"`
	AgeStatedAt time.Time         `json:"age_stated_at,omitempty"`
	Facts       goals.Facts       `json:"basis"`
	StatedDates map[string]string `json:"stated_dates,omitempty"`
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
		// Undated older facts precede every dated observation.
		safety.Facts.WeightDate = safety.StatedDates["weight_kg"]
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
			safety.StatedDates = map[string]string{}
			for _, key := range []string{"sex", "age_years", "height_cm", "weight_kg", "activity"} {
				safety.StatedDates[key] = draft.UpdatedAt.Format("2006-01-02")
			}
			safety.Facts.WeightDate = safety.StatedDates["weight_kg"]
		}
		if draft.Facts.AgeYears != nil {
			protocolMarkGoalMinor(&safety, *draft.Facts.AgeYears, draft.UpdatedAt)
		}
		if draft.Ineligible {
			protocolMarkGoalMinor(&safety, 0, draft.UpdatedAt)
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
	LocalMeta(context.Context, string) (string, error)
}, safety protocolGoalSafety) error {
	raw, err := json.Marshal(safety)
	if err != nil {
		return err
	}
	if err := db.SetLocalMeta(ctx, goalSafetyKey, string(raw)); err != nil {
		return err
	}
	if safety.Ineligible {
		raw, err := db.LocalMeta(ctx, goalProposalKey)
		if err != nil {
			return err
		}
		if raw != "" {
			var proposal ProtocolGoalsProposal
			if err := json.Unmarshal([]byte(raw), &proposal); err != nil {
				return err
			}
			doc, err := goals.Decode(proposal.Document)
			if err != nil {
				return err
			}
			if goalHasEnergy(doc) {
				return db.SetLocalMeta(ctx, goalProposalKey, "")
			}
		}
	}
	return nil
}

func completeSafetyFacts(f goals.Facts) bool {
	return goals.Basis(f).Complete
}

// protocolMarkGoalMinor is the only function that sets the sticky restriction.
func protocolMarkGoalMinor(safety *protocolGoalSafety, age int, at time.Time) {
	if age >= 0 && age < 18 {
		safety.Ineligible = true
		safety.AgeStatedAt = at
	}
}

// Retain all minor evidence before checking operations or repairing an answer.
func (e *ProtocolExecutor) rememberGoalEvidence(ctx context.Context, a turnproto.GoalsAnswer, tz string, at time.Time) error {
	var age *int
	for _, op := range a.Operations {
		if op.Kind == "goal_facts" && op.Payload.Facts != nil {
			n := op.Payload.Facts.AgeYears
			if n != nil && *n >= 0 && *n < 18 {
				age = n
			}
		}
		if len(op.Payload.Document) > 0 {
			doc := protocolGoalAgeDocument(op.Payload.Document)
			n, err := e.Service.protocolGoalDocumentAge(ctx, doc, at)
			if err != nil {
				return err
			}
			if n != nil && *n < 18 {
				age = n
			}
		}
	}
	if age == nil {
		return nil
	}
	return e.rememberGoalSafety(ctx, goals.Facts{AgeYears: age}, tz)
}

// Ignore unrelated document errors while extracting age evidence.
func protocolGoalAgeDocument(raw []byte) goals.Doc {
	var fields map[string]json.RawMessage
	var profile map[string]json.RawMessage
	var doc goals.Doc
	if json.Unmarshal(raw, &fields) != nil {
		return doc
	}
	_ = json.Unmarshal(fields["tz"], &doc.TZ)
	if json.Unmarshal(fields["profile"], &profile) != nil {
		return doc
	}
	var year *int
	if json.Unmarshal(profile["birth_year"], &year) == nil && year != nil {
		doc.Profile = &goals.Profile{BirthYear: year}
	}
	return doc
}

func (s *Service) protocolGoalDocumentAge(ctx context.Context, doc goals.Doc, at time.Time) (*int, error) {
	if doc.Profile == nil || doc.Profile.BirthYear == nil {
		return nil, nil
	}
	// An invalid candidate zone cannot hide otherwise valid evidence.
	if _, err := time.LoadLocation(doc.TZ); err != nil {
		doc.TZ = ""
	}
	date, err := protocolGoalDecisionDate(ctx, s.local.db, doc, at)
	if err != nil {
		return nil, err
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return nil, err
	}
	year := *doc.Profile.BirthYear
	if year < 1900 || year > day.Year() {
		return nil, nil
	}
	age := day.Year() - year
	return &age, nil
}

// Merge only this turn's statements into the latest stored facts.
func (e *ProtocolExecutor) rememberGoalSafety(ctx context.Context, patch goals.Facts, tz string) error {
	return e.guarded(ctx, func() error {
		return e.Service.local.db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
			safety, err := protocolReadGoalSafety(ctx, tx)
			if err != nil {
				return err
			}
			if safety.Ineligible && patch.AgeYears != nil && *patch.AgeYears >= 18 {
				patch.AgeYears = nil
			}
			if patch.AgeYears != nil {
				protocolMarkGoalMinor(&safety, *patch.AgeYears, e.Service.o.Now())
			}
			valid := patch
			if valid.AgeYears != nil && *valid.AgeYears >= 0 && *valid.AgeYears < 18 {
				valid.AgeYears = nil
			}
			if len(goals.CheckFacts(valid)) != 0 {
				if patch.AgeYears != nil && *patch.AgeYears >= 0 && *patch.AgeYears < 18 {
					return protocolWriteGoalSafety(ctx, tx, safety)
				}
				return nil
			}
			if patch.AgeYears != nil {
				safety.AgeStatedAt = e.Service.o.Now()
			}
			if safety.StatedDates == nil {
				safety.StatedDates = map[string]string{}
			}
			// Statement dates follow the interview calendar, not a candidate document.
			loc, err := protocolLoadLocation(tz)
			if tz == "" {
				loc, err = protocolCalendarFallback(ctx, tx)
			}
			if err != nil {
				return err
			}
			date := accountDate(e.Service.o.Now(), loc)
			for _, field := range []struct {
				key      string
				supplied bool
			}{
				{"sex", patch.Sex != nil}, {"age_years", patch.AgeYears != nil},
				{"height_cm", patch.HeightCM != nil}, {"weight_kg", patch.WeightKG != nil}, {"activity", patch.Activity != nil},
			} {
				if field.supplied {
					safety.StatedDates[field.key] = date
				}
			}
			basis := goals.Facts{Sex: patch.Sex, AgeYears: patch.AgeYears, HeightCM: patch.HeightCM, WeightKG: patch.WeightKG, Activity: patch.Activity}
			safety.Facts = protocolMergeGoalFacts(safety.Facts, basis)
			return protocolWriteGoalSafety(ctx, tx, safety)
		})
	})
}

// Callers hold the account write guard. Retain age even when the document is refused.
func (s *Service) rememberGoalDocument(ctx context.Context, doc goals.Doc, at time.Time) error {
	age, err := s.protocolGoalDocumentAge(ctx, doc, at)
	if err != nil || age == nil || *age >= 18 {
		return err
	}
	return s.local.db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
		safety, err := protocolReadGoalSafety(ctx, tx)
		if err != nil {
			return err
		}
		protocolMarkGoalMinor(&safety, *age, at)
		safety.Facts.AgeYears = age
		return protocolWriteGoalSafety(ctx, tx, safety)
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
	facts.WeightKG = safety.Facts.WeightKG
	facts.WeightDate = safety.Facts.WeightDate
	facts.Weights = input.Weights
	facts = goals.ResolveSafetyFacts(facts, input.Date)
	doc.SafetyFacts = &facts
	at, err := time.Parse("2006-01-02", input.Date)
	if err != nil {
		return "", err
	}
	return protocolGoalsRefusal(doc, facts, message, pasted, at, input), nil
}

// protocolGoalDecisionDate selects the calendar of the document being decided.
func protocolGoalDecisionDate(ctx context.Context, db consumerMetaReader, doc goals.Doc, at time.Time) (string, error) {
	if doc.TZ == "" {
		_, stored, err := consumerGoalsDocument(ctx, db)
		if err != nil {
			return "", err
		}
		if stored != nil {
			doc.TZ = stored.TZ
		}
	}
	var loc *time.Location
	var err error
	if doc.TZ != "" {
		loc, err = time.LoadLocation(doc.TZ)
	} else {
		loc, err = protocolCalendarFallback(ctx, db)
	}
	if err != nil {
		return "", err
	}
	return accountDate(at, loc), nil
}

func (s *Service) protocolGoalInput(ctx context.Context, doc goals.Doc, at time.Time) (goals.Input, error) {
	date, err := protocolGoalDecisionDate(ctx, s.local.db, doc, at)
	if err != nil {
		return goals.Input{}, err
	}
	return s.protocolGoalInputDate(ctx, date)
}

// Read through a separate connection so PUT can hold its writer transaction.
func (s *Service) protocolGoalInputDate(ctx context.Context, date string) (goals.Input, error) {
	in := goals.Input{Date: date}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return in, err
	}
	u := url.URL{Scheme: "file", Path: s.o.StorePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return in, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT id,record_date,kg,created_at FROM weights WHERE deleted_at IS NULL`)
	if err != nil {
		return in, err
	}
	for rows.Next() {
		var w goals.WeightObservation
		var created string
		if err := rows.Scan(&w.ID, &w.RecordDate, &w.KG, &created); err != nil {
			rows.Close()
			return in, err
		}
		w.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			rows.Close()
			return in, err
		}
		in.Weights = append(in.Weights, w)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return in, err
	}
	in.WeightKg = goals.ResolveSafetyFacts(goals.Facts{Weights: in.Weights}, in.Date).WeightKG

	err = db.QueryRowContext(ctx, `SELECT coalesce(sum(kcal),0),coalesce(sum(minutes),0) FROM workouts WHERE deleted_at IS NULL AND record_date=?`, in.Date).Scan(&in.WorkoutKcal, &in.WorkoutMinutes)
	return in, err
}

// PUT preserves C7 direct authority only when no complete basis is known.
func (s *Service) protocolCheckGoalsPut(ctx context.Context, db *sqlstore.ConsumerTransaction, doc goals.Doc, date string) error {
	safety, err := protocolReadGoalSafety(ctx, db)
	if err != nil {
		return err
	}
	if safety.Ineligible && goalHasEnergy(doc) {
		return consumerInvalid("goals", goalMinorReply)
	}
	input, err := s.protocolGoalInputDate(ctx, date)
	if err != nil {
		return err
	}
	safety.Facts.Weights = input.Weights
	if !completeSafetyFacts(goals.ResolveSafetyFacts(safety.Facts, input.Date)) {
		return nil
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

// Load observations without retaining them in account metadata.
func protocolGoalWeights(ctx context.Context, db consumerMetaReader) ([]goals.WeightObservation, error) {
	reader, ok := db.(interface {
		ListWeights(context.Context, string, string) ([]sqlstore.Weight, error)
	})
	if !ok {
		return nil, nil
	}
	weights, err := reader.ListWeights(ctx, "0001-01-01", "9999-12-31")
	if err != nil {
		return nil, err
	}
	out := make([]goals.WeightObservation, 0, len(weights))
	for _, w := range weights {
		out = append(out, goals.WeightObservation{ID: w.ID, RecordDate: w.RecordDate, KG: w.Kg, CreatedAt: w.CreatedAt, Deleted: w.DeletedAt != nil})
	}
	return out, nil
}

func (s *Service) protocolEffectiveGoalFacts(ctx context.Context, facts goals.Facts, doc goals.Doc, at time.Time) (goals.Facts, error) {
	safety, err := protocolReadGoalSafety(ctx, s.local.db)
	if err != nil {
		return facts, err
	}
	facts = protocolMergeGoalFacts(facts, safety.Facts)
	facts.WeightKG = safety.Facts.WeightKG
	facts.WeightDate = safety.Facts.WeightDate
	input, err := s.protocolGoalInput(ctx, doc, at)
	facts.Weights = input.Weights
	return goals.ResolveSafetyFacts(facts, input.Date), err
}
