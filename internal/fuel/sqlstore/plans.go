package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Plan stores frozen caller-encoded items without interpreting food semantics.
// Metadata retains source message and selection evidence. Comparisons set
// Consumable=false. There is no expiry or update API for the frozen artifact.
type Plan struct {
	ID         string
	Version    string
	Label      string
	Items      json.RawMessage
	Metadata   json.RawMessage
	Consumable bool
	CreatedAt  time.Time
	ConsumedAt *time.Time
	ConsumedBy string
}

// PlanSelection pins the version read before simulation.
type PlanSelection struct {
	ID      string
	Version string
}

type PlanConsumedError struct{ ID string }

func (e *PlanConsumedError) Error() string {
	return fmt.Sprintf("sqlstore: plan %s already consumed", e.ID)
}
func (e *PlanConsumedError) Unwrap() error { return ErrConflict }

type PlanNotConsumableError struct{ ID string }

func (e *PlanNotConsumableError) Error() string {
	return fmt.Sprintf("sqlstore: plan %s is a comparison", e.ID)
}

var ErrPlanAmbiguous = errors.New("sqlstore: select an explicit plan")

const planColumns = `id,version,label,items,metadata,consumable,created_at,consumed_at,coalesce(consumed_by,'')`

func scanPlan(row scanner) (Plan, error) {
	var p Plan
	var created string
	var consumed sql.NullString
	err := row.Scan(&p.ID, &p.Version, &p.Label, &p.Items, &p.Metadata, &p.Consumable, &created, &consumed, &p.ConsumedBy)
	if err == nil {
		p.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	}
	if err == nil && consumed.Valid {
		var at time.Time
		at, err = time.Parse(time.RFC3339Nano, consumed.String)
		p.ConsumedAt = &at
	}
	return p, err
}

func insertPlan(ctx context.Context, tx *sql.Tx, p Plan) error {
	var items []json.RawMessage
	if p.ID == "" || p.Version == "" || p.CreatedAt.IsZero() || p.ConsumedAt != nil || p.ConsumedBy != "" || json.Unmarshal(p.Items, &items) != nil || len(items) == 0 || !json.Valid(jsonOrNull(p.Metadata)) {
		return errors.New("sqlstore: invalid frozen plan")
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO plans(id,version,label,items,metadata,consumable,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, p.ID, p.Version, p.Label, []byte(p.Items), []byte(jsonOrNull(p.Metadata)), p.Consumable, stamp(p.CreatedAt))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) CreatePlan(ctx context.Context, p Plan) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = insertPlan(ctx, tx.Tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetPlan(ctx context.Context, id string) (Plan, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Plan{}, err
	}
	return scanPlan(s.db.QueryRowContext(ctx, `SELECT `+planColumns+` FROM plans WHERE id=?`, id))
}

// ListPlans returns every unconsumed artifact, including comparison previews.
func (s *Store) ListPlans(ctx context.Context) ([]Plan, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+planColumns+` FROM plans WHERE consumed_at IS NULL ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Plan{}
	for rows.Next() {
		p, e := scanPlan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SelectPlan accepts an explicit id or the sole unconsumed meal plan for an empty
// id. Callers resolve conversational references and old-plan confirmation policy.
func (s *Store) SelectPlan(ctx context.Context, id string) (Plan, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Plan{}, err
	}
	if id != "" {
		p, err := s.GetPlan(ctx, id)
		if err != nil {
			return Plan{}, err
		}
		if err = planEligible(p); err != nil {
			return Plan{}, err
		}
		return p, nil
	}
	plans, err := s.ListPlans(ctx)
	if err != nil {
		return Plan{}, err
	}
	var chosen Plan
	for _, p := range plans {
		if !p.Consumable {
			continue
		}
		if chosen.ID != "" {
			return Plan{}, ErrPlanAmbiguous
		}
		chosen = p
	}
	if chosen.ID == "" {
		return Plan{}, sql.ErrNoRows
	}
	return chosen, nil
}

func planEligible(p Plan) error {
	if p.ConsumedAt != nil {
		return &PlanConsumedError{p.ID}
	}
	if !p.Consumable {
		return &PlanNotConsumableError{p.ID}
	}
	return nil
}

func consumePlan(ctx context.Context, tx *sql.Tx, sel PlanSelection, at time.Time, turnID string) (json.RawMessage, error) {
	p, err := scanPlan(tx.QueryRowContext(ctx, `SELECT `+planColumns+` FROM plans WHERE id=?`, sel.ID))
	if err != nil {
		return nil, err
	}
	if err = planEligible(p); err != nil {
		return nil, err
	}
	if sel.Version != p.Version {
		return nil, ErrConflict
	}
	if at.IsZero() || at.Before(p.CreatedAt) {
		return nil, errors.New("sqlstore: invalid plan consumption time")
	}
	_, err = tx.ExecContext(ctx, `UPDATE plans SET consumed_at=?,consumed_by=? WHERE id=?`, stamp(at), nullable(turnID), p.ID)
	if err != nil {
		return nil, err
	}
	return p.Items, nil
}

// ConsumePlan returns frozen items once. Use CommitTurn with a Consume operation
// when consumption must be atomic with food writes. Never consume then log in a
// separate transaction. Failed consumption returns no items.
func (s *Store) ConsumePlan(ctx context.Context, sel PlanSelection, at time.Time) (json.RawMessage, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	items, err := consumePlan(ctx, tx.Tx, sel, at, "")
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return items, nil
}
