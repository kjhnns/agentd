package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

const consumerGoalsKey = "consumer.goals/1"

func consumerRevision(raw string) *string {
	if raw == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(raw))
	rev := hex.EncodeToString(sum[:])
	return &rev
}

func consumerGoals(ctx context.Context, db *sqlstore.Store) (string, *goals.Doc, error) {
	raw, err := db.LocalMeta(ctx, consumerGoalsKey)
	if err != nil || raw == "" {
		return raw, nil, err
	}
	doc, err := goals.Decode([]byte(raw))
	return raw, &doc, err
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

func consumerCheckRevision(ctx context.Context, db *sqlstore.Store, base json.RawMessage) error {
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

func (s *Service) consumerPutGoals(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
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
	if err := consumerCheckRevision(r.Context(), db, in.Base); err != nil {
		return nil, err
	}
	definitions, err := db.ListMetricDefinitions(r.Context())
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
	// Retain definitions before publishing the document that uses them.
	for _, m := range doc.Metrics {
		if _, err := db.RegisterMetric(r.Context(), sqlstore.MetricDefinition{ID: m.ID, Unit: m.Unit, Describe: m.Describe, FirstSeen: s.o.Now()}); err != nil {
			return nil, err
		}
	}
	if err := db.SetLocalMeta(r.Context(), consumerGoalsKey, string(in.Goals)); err != nil {
		return nil, err
	}
	if warnings == nil {
		warnings = []goals.Issue{}
	}
	return map[string]any{"revision": consumerRevision(string(in.Goals)), "warnings": warnings}, nil
}

func (s *Service) consumerDeleteGoals(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	var in struct {
		Base json.RawMessage `json:"base_revision"`
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	if err := consumerCheckRevision(r.Context(), db, in.Base); err != nil {
		return nil, err
	}
	if err := db.SetLocalMeta(r.Context(), consumerGoalsKey, ""); err != nil {
		return nil, err
	}
	return map[string]any{"revision": nil, "warnings": []goals.Issue{}}, nil
}

func (s *Service) consumerToday(ctx context.Context, db *sqlstore.Store) (string, error) {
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
