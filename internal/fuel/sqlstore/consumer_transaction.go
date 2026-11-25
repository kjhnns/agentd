package sqlstore

import (
	"context"
	"database/sql"
	"errors"
)

// ConsumerTransaction provides account metadata and domain writes in one transaction.
// Callers must use its methods instead of Store methods inside the callback.
type ConsumerTransaction struct{ tx *sql.Tx }

// ConsumerTransact commits all callback writes together or rolls them all back.
// SQLite takes the writer lock before the callback reads revisions or receipts.
func (s *Store) ConsumerTransact(ctx context.Context, fn func(*ConsumerTransaction) error) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&ConsumerTransaction{tx.Tx}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// LocalMeta reads metadata from the transaction snapshot.
func (t *ConsumerTransaction) LocalMeta(ctx context.Context, key string) (string, error) {
	var value string
	err := t.tx.QueryRowContext(ctx, `SELECT value FROM store_metadata WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

// SetLocalMeta stages metadata until the transaction commits.
func (t *ConsumerTransaction) SetLocalMeta(ctx context.Context, key, value string) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO store_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// UpsertWorkout stages a source-pair update and preserves the first identity.
func (t *ConsumerTransaction) UpsertWorkout(ctx context.Context, w Workout) (Workout, error) {
	return upsertWorkout(ctx, t.tx, w)
}

// UpsertWeight stages a source-pair update and preserves the first identity.
func (t *ConsumerTransaction) UpsertWeight(ctx context.Context, w Weight) (Weight, error) {
	return upsertWeight(ctx, t.tx, w)
}

// ListWorkoutButtons reads active buttons for resolving workout defaults.
func (t *ConsumerTransaction) ListWorkoutButtons(ctx context.Context) ([]WorkoutButton, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+workoutButtonColumns+` FROM workout_buttons WHERE deleted_at IS NULL ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkoutButton{}
	for rows.Next() {
		b, err := scanWorkoutButton(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListMetricDefinitions reads retained meanings under the publication lock.
func (t *ConsumerTransaction) ListMetricDefinitions(ctx context.Context) ([]MetricDefinition, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT id,unit,describe,first_seen FROM metric_registry ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MetricDefinition{}
	for rows.Next() {
		m, err := scanMetric(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RegisterMetric stages a new meaning without changing retained definitions.
func (t *ConsumerTransaction) RegisterMetric(ctx context.Context, m MetricDefinition) (MetricDefinition, error) {
	return registerMetric(ctx, t.tx, m)
}
