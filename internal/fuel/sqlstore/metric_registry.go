package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MetricDefinition retains the first meaning of an account's custom metric id.
// Goals validation owns vocabulary and size limits. Labels are not definitions.
type MetricDefinition struct {
	ID        string
	Unit      string
	Describe  string
	FirstSeen time.Time
}

// MetricConflictError reports an attempt to redefine a retained metric meaning.
type MetricConflictError struct {
	ID       string
	Stored   MetricDefinition
	Incoming MetricDefinition
}

func (e *MetricConflictError) Error() string {
	return fmt.Sprintf("sqlstore: metric %s definition conflict", e.ID)
}
func (e *MetricConflictError) Unwrap() error { return ErrConflict }

func scanMetric(row scanner) (MetricDefinition, error) {
	var m MetricDefinition
	var at string
	err := row.Scan(&m.ID, &m.Unit, &m.Describe, &at)
	if err == nil {
		m.FirstSeen, err = time.Parse(time.RFC3339Nano, at)
	}
	return m, err
}

func registerMetric(ctx context.Context, tx *sql.Tx, m MetricDefinition) (MetricDefinition, error) {
	if m.ID == "" || m.Unit == "" || m.Describe == "" || m.FirstSeen.IsZero() {
		return MetricDefinition{}, errors.New("sqlstore: incomplete metric definition")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO metric_registry(id,unit,describe,first_seen) VALUES(?,?,?,?) ON CONFLICT(id) DO NOTHING`, m.ID, m.Unit, m.Describe, stamp(m.FirstSeen))
	if err != nil {
		return MetricDefinition{}, err
	}
	old, err := scanMetric(tx.QueryRowContext(ctx, `SELECT id,unit,describe,first_seen FROM metric_registry WHERE id=?`, m.ID))
	if err != nil {
		return MetricDefinition{}, err
	}
	if old.Unit != m.Unit || old.Describe != m.Describe {
		return MetricDefinition{}, &MetricConflictError{m.ID, old, m}
	}
	return old, nil
}

// RegisterMetric inserts a definition or returns the identical retained meaning.
// Retrying never changes FirstSeen. Removed ids remain available for old plans.
func (s *Store) RegisterMetric(ctx context.Context, m MetricDefinition) (MetricDefinition, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return MetricDefinition{}, err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return MetricDefinition{}, err
	}
	defer tx.Rollback()
	stored, err := registerMetric(ctx, tx.Tx, m)
	if err != nil {
		return MetricDefinition{}, err
	}
	if err = tx.Commit(); err != nil {
		return MetricDefinition{}, err
	}
	return stored, nil
}

func (s *Store) ListMetricDefinitions(ctx context.Context) ([]MetricDefinition, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,unit,describe,first_seen FROM metric_registry ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MetricDefinition{}
	for rows.Next() {
		m, e := scanMetric(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
