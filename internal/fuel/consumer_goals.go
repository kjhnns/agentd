package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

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

// protocolGoalSaveDateKey carries an accepted receipt date through the shared PUT checks.
type protocolGoalSaveDateKey struct{}

func (s *Service) consumerPutGoals(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	at := s.o.Now()
	// Persist a derived safety record before this route can clear the draft.
	if err := protocolEnsureGoalSafetyStore(r.Context(), db); err != nil {
		return nil, err
	}
	var in struct {
		Goals json.RawMessage `json:"goals"`
		Base  json.RawMessage `json:"base_revision"`
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	doc, err := goals.Decode(in.Goals)
	if err != nil {
		return nil, consumerInvalid("goals", err.Error())
	}
	issues, warnings := goals.Validate(doc)
	if len(issues) > 0 {
		return nil, consumerIssues(issues)
	}
	err = db.ConsumerTransact(r.Context(), func(db *sqlstore.ConsumerTransaction) error {
		if err := consumerCheckRevision(r.Context(), db, in.Base); err != nil {
			return err
		}
		definitions, err := db.ListMetricDefinitions(r.Context())
		if err != nil {
			return err
		}
		old := goals.Doc{Schema: goals.Schema}
		for _, m := range definitions {
			old.Metrics = append(old.Metrics, goals.Metric{ID: m.ID, Unit: m.Unit, Describe: m.Describe})
		}
		if issues := goals.CompatibleWith(old, doc); len(issues) > 0 {
			return consumerIssues(issues)
		}
		date, _ := r.Context().Value(protocolGoalSaveDateKey{}).(string)
		if date == "" {
			date, err = protocolGoalDecisionDate(r.Context(), db, doc, at)
			if err != nil {
				return err
			}
		}
		if err := s.protocolCheckGoalsPut(r.Context(), db, doc, date); err != nil {
			return err
		}
		// Publish the document and its retained definitions together.
		for _, m := range doc.Metrics {
			if _, err := db.RegisterMetric(r.Context(), sqlstore.MetricDefinition{ID: m.ID, Unit: m.Unit, Describe: m.Describe, FirstSeen: s.o.Now()}); err != nil {
				return err
			}
		}
		if err := db.SetLocalMeta(r.Context(), consumerGoalsKey, string(in.Goals)); err != nil {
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
	if warnings == nil {
		warnings = []goals.Issue{}
	}
	return map[string]any{"revision": consumerRevision(string(in.Goals)), "warnings": warnings}, nil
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
	_, doc, err := consumerGoals(ctx, db)
	if err != nil {
		return "", err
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
