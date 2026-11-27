package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

const consumerGoalsKey = "consumer.goals/1"

// consumerRevision hashes the exact stored JSON and returns nil for absent goals.
func consumerRevision(raw string) *string {
	if raw == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(raw))
	rev := hex.EncodeToString(sum[:])
	return &rev
}

type consumerMetaReader interface {
	LocalMeta(context.Context, string) (string, error)
}

func consumerGoals(ctx context.Context, db consumerMetaReader) (string, *goals.Doc, error) {
	safety, err := protocolReadGoalSafety(ctx, db)
	if err != nil {
		return "", nil, err
	}
	raw, doc, err := consumerGoalsDocument(ctx, db)
	if err != nil || doc == nil {
		return raw, nil, err
	}
	doc.Ineligible = safety.Ineligible
	safety.Facts.Weights, err = protocolGoalWeights(ctx, db)
	if err != nil {
		return "", nil, err
	}
	doc.SafetyFacts = &safety.Facts
	return raw, doc, err
}

// Calendar reads need only the document and can use a read-only connection.
func consumerGoalsDocument(ctx context.Context, db consumerMetaReader) (string, *goals.Doc, error) {
	raw, err := db.LocalMeta(ctx, consumerGoalsKey)
	if err != nil || raw == "" {
		return raw, nil, err
	}
	doc, err := goals.Decode([]byte(raw))
	return raw, &doc, err
}

// consumerGoals reads the account document and its stored-byte revision.
// A nil document and empty revision mean targets are off, with no file fallback.
func (s *Service) consumerGoals(ctx context.Context) (doc *goals.Doc, revision string, err error) {
	if s.local == nil {
		return nil, "", errors.New("consumer store unavailable")
	}
	raw, doc, err := consumerGoals(ctx, s.local.db)
	if err != nil {
		return nil, "", err
	}
	if rev := consumerRevision(raw); rev != nil {
		revision = *rev
	}
	return doc, revision, nil
}

func (s *Service) consumerGetGoals(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	raw, doc, err := consumerGoals(r.Context(), db)
	if err != nil {
		return nil, err
	}
	warnings := []goals.Issue{}
	if doc != nil {
		_, warnings = goals.Validate(*doc)
	}
	if warnings == nil {
		warnings = []goals.Issue{}
	}
	return map[string]any{"goals": doc, "revision": consumerRevision(raw), "warnings": warnings}, nil
}

func consumerCheckRevision(ctx context.Context, db consumerMetaReader, base json.RawMessage) error {
	if len(base) == 0 {
		return consumerInvalid("base_revision", "required; use null when no document exists")
	}
	var revision *string
	if err := json.Unmarshal(base, &revision); err != nil {
		return consumerInvalid("base_revision", "expected a string or null")
	}
	raw, err := db.LocalMeta(ctx, consumerGoalsKey)
	if err != nil {
		return err
	}
	stored := consumerRevision(raw)
	if (revision == nil) != (stored == nil) || (revision != nil && *revision != *stored) {
		return errf(409, "revision_conflict", false, "goals revision has changed")
	}
	return nil
}

// Callers supply the arrival instant before taking any request write locks.
func (s *Service) consumerPutGoals(r *http.Request, db *sqlstore.Store, raw []byte, at time.Time) (any, error) {
	ctx := r.Context()
	// Bytes that are not valid UTF-8 are not JSON. The decoders below would
	// replace them and accept the rest, while the evidence scan gives nothing
	// for such input: refuse the request before either runs.
	if !utf8.Valid(raw) {
		return nil, consumerInvalid("$", "The request body is not valid UTF-8.")
	}
	// Retain derived safety facts before a successful save clears the draft.
	if err := protocolEnsureGoalSafetyStore(ctx, db); err != nil {
		return nil, err
	}
	var in struct {
		Goals json.RawMessage `json:"goals"`
		Base  json.RawMessage `json:"base_revision"`
	}
	// Scan the whole body before decoding can overwrite duplicate fields.
	if err := s.rememberGoalDocument(ctx, raw, at); err != nil {
		return nil, err
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	doc, err := goals.Decode(in.Goals)
	if err != nil {
		return nil, consumerInvalid("goals", err.Error())
	}
	if issues, _ := goals.Validate(doc); len(issues) > 0 {
		return nil, consumerIssues(issues)
	}
	var result any
	err = db.ConsumerTransact(ctx, func(tx *sqlstore.ConsumerTransaction) error {
		date, err := s.protocolGoalsDate(ctx, tx, doc, at)
		if err != nil {
			return err
		}
		result, err = s.consumerWriteGoals(ctx, tx, in.Goals, in.Base, date)
		return err
	})
	return result, err
}

// consumerWriteGoals validates and publishes under the caller's guarded transaction.
func (s *Service) consumerWriteGoals(ctx context.Context, db *sqlstore.ConsumerTransaction, raw, base json.RawMessage, date string) (any, error) {
	doc, err := goals.Decode(raw)
	if err != nil {
		return nil, consumerInvalid("goals", err.Error())
	}
	issues, warnings := goals.Validate(doc)
	if len(issues) > 0 {
		return nil, consumerIssues(issues)
	}
	if err := consumerCheckRevision(ctx, db, base); err != nil {
		return nil, err
	}
	definitions, err := db.ListMetricDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	old := goals.Doc{Schema: goals.Schema}
	for _, m := range definitions {
		old.Metrics = append(old.Metrics, goals.Metric{ID: m.ID, Unit: m.Unit, Describe: m.Describe})
	}
	if issues := goals.CompatibleWith(old, doc); len(issues) > 0 {
		return nil, consumerIssues(issues)
	}
	if err := s.protocolCheckGoalsPut(ctx, db, doc, date); err != nil {
		return nil, err
	}
	// Publish the document and its retained definitions together.
	for _, m := range doc.Metrics {
		if _, err := db.RegisterMetric(ctx, sqlstore.MetricDefinition{ID: m.ID, Unit: m.Unit, Describe: m.Describe, FirstSeen: s.o.Now()}); err != nil {
			return nil, err
		}
	}
	if err := db.SetLocalMeta(ctx, consumerGoalsKey, string(raw)); err != nil {
		return nil, err
	}
	if err := db.SetLocalMeta(ctx, goalDraftKey, ""); err != nil {
		return nil, err
	}
	if err := db.SetLocalMeta(ctx, goalProposalKey, ""); err != nil {
		return nil, err
	}
	if warnings == nil {
		warnings = []goals.Issue{}
	}
	return map[string]any{"revision": consumerRevision(string(raw)), "warnings": warnings}, nil
}

func (s *Service) consumerDeleteGoals(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	// Persist a derived safety record before this route can clear the draft.
	if err := protocolEnsureGoalSafetyStore(r.Context(), db); err != nil {
		return nil, err
	}
	var in struct {
		Base json.RawMessage `json:"base_revision"`
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	err := db.ConsumerTransact(r.Context(), func(db *sqlstore.ConsumerTransaction) error {
		if err := consumerCheckRevision(r.Context(), db, in.Base); err != nil {
			return err
		}
		if err := db.SetLocalMeta(r.Context(), consumerGoalsKey, ""); err != nil {
			return err
		}
		if err := db.SetLocalMeta(r.Context(), goalDraftKey, ""); err != nil {
			return err
		}
		return db.SetLocalMeta(r.Context(), goalProposalKey, "")
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": nil, "warnings": []goals.Issue{}}, nil
}

func (s *Service) consumerToday(ctx context.Context, db consumerMetaReader) (string, error) {
	if s.o.Consumer && s.o.AccountID != "" && s.calendar != nil {
		return s.accountToday(ctx)
	}
	_, doc, err := consumerGoals(ctx, db)
	if err != nil {
		return "", err
	}
	if s.o.Consumer && s.o.AccountID != "" {
		loc, err := consumerCalendarLocation(ctx, db, doc, "")
		if err != nil {
			return "", err
		}
		return accountDate(s.o.Now(), loc), nil
	}
	if doc != nil && doc.TZ != "" {
		loc, err := time.LoadLocation(doc.TZ)
		if err != nil {
			return "", err
		}
		return s.o.Now().In(loc).Format("2006-01-02"), nil
	}
	return s.today(), nil
}
