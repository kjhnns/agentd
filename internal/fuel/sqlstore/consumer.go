package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// ErrConsumerSchema means this handle has not enabled consumer access.
var ErrConsumerSchema = errors.New("sqlstore: consumer schema is not enabled")

func (s *Store) requireConsumerSchema(ctx context.Context) error {
	if !s.consumerSchema {
		return ErrConsumerSchema
	}
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 7 {
		return ErrConsumerSchema
	}
	return nil
}

// ButtonPreference customizes a recent key or a workout:<id> key.
// Nil fields keep the default display. Hidden removes the entire slot.
type ButtonPreference struct {
	Key       string
	PinRank   *int
	Hidden    bool
	Label     *string
	Scale     *float64
	UpdatedAt time.Time
}

type WorkoutButton struct {
	ID        string
	Label     string
	Kcal      float64
	Minutes   int
	CreatedAt time.Time
	DeletedAt *time.Time
}

type Workout struct {
	ID         string
	RecordDate string
	Label      string
	Kcal       float64
	Minutes    int
	Source     string
	SourceID   *string
	ButtonID   *string
	CreatedAt  time.Time
	DeletedAt  *time.Time
}

type Weight struct {
	ID         string
	RecordDate string
	Kg         float64
	Source     string
	SourceID   *string
	CreatedAt  time.Time
	DeletedAt  *time.Time
}

// WorkoutDay holds active workouts and their totals from the same read.
type WorkoutDay struct {
	Workouts []Workout
	Kcal     float64
	Minutes  int
}

func finiteNonnegative(v float64) bool { return v >= 0 && !math.IsInf(v, 0) }

func (s *Store) UpsertButton(ctx context.Context, p ButtonPreference) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	if p.Key == "" || p.UpdatedAt.IsZero() || (p.Scale != nil && (!finiteNonnegative(*p.Scale) || *p.Scale == 0)) {
		return errors.New("sqlstore: invalid button preference")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO buttons(key,pin_rank,hidden,label,scale,updated_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(key) DO UPDATE SET pin_rank=excluded.pin_rank,hidden=excluded.hidden,label=excluded.label,scale=excluded.scale,updated_at=excluded.updated_at`, p.Key, p.PinRank, p.Hidden, p.Label, p.Scale, stamp(p.UpdatedAt))
	return err
}

// ListButtons includes hidden preferences so ranking can suppress their slots.
func (s *Store) ListButtons(ctx context.Context) ([]ButtonPreference, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key,pin_rank,hidden,label,scale,updated_at FROM buttons ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ButtonPreference{}
	for rows.Next() {
		var p ButtonPreference
		var at string
		if err := rows.Scan(&p.Key, &p.PinRank, &p.Hidden, &p.Label, &p.Scale, &at); err != nil {
			return nil, err
		}
		p.UpdatedAt, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteButton hides a key even when it has no saved preference yet.
func (s *Store) DeleteButton(ctx context.Context, key string, at time.Time) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	if key == "" || at.IsZero() {
		return errors.New("sqlstore: delete needs key and time")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO buttons(key,hidden,updated_at) VALUES(?,1,?) ON CONFLICT(key) DO UPDATE SET hidden=1,updated_at=excluded.updated_at`, key, stamp(at))
	return err
}

const workoutButtonColumns = `id,label,kcal,minutes,created_at,deleted_at`
const workoutColumns = `id,record_date,label,kcal,minutes,source,source_id,button_id,created_at,deleted_at`
const weightColumns = `id,record_date,kg,source,source_id,created_at,deleted_at`

func consumerTimes(created string, deleted *string) (time.Time, *time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return at, nil, err
	}
	if deleted == nil {
		return at, nil, nil
	}
	d, err := time.Parse(time.RFC3339Nano, *deleted)
	return at, &d, err
}

func scanWorkoutButton(sc scanner) (WorkoutButton, error) {
	var b WorkoutButton
	var created string
	var deleted *string
	err := sc.Scan(&b.ID, &b.Label, &b.Kcal, &b.Minutes, &created, &deleted)
	if err == nil {
		b.CreatedAt, b.DeletedAt, err = consumerTimes(created, deleted)
	}
	return b, err
}

func scanWorkout(sc scanner) (Workout, error) {
	var w Workout
	var created string
	var deleted *string
	err := sc.Scan(&w.ID, &w.RecordDate, &w.Label, &w.Kcal, &w.Minutes, &w.Source, &w.SourceID, &w.ButtonID, &created, &deleted)
	if err == nil {
		w.CreatedAt, w.DeletedAt, err = consumerTimes(created, deleted)
	}
	return w, err
}

func scanWeight(sc scanner) (Weight, error) {
	var w Weight
	var created string
	var deleted *string
	err := sc.Scan(&w.ID, &w.RecordDate, &w.Kg, &w.Source, &w.SourceID, &created, &deleted)
	if err == nil {
		w.CreatedAt, w.DeletedAt, err = consumerTimes(created, deleted)
	}
	return w, err
}

// Upserts preserve creation times and tombstones. Use Delete methods to delete.
func (s *Store) UpsertWorkoutButton(ctx context.Context, b WorkoutButton) (WorkoutButton, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return WorkoutButton{}, err
	}
	if b.ID == "" || b.CreatedAt.IsZero() || !finiteNonnegative(b.Kcal) || b.Minutes < 0 || b.DeletedAt != nil {
		return WorkoutButton{}, errors.New("sqlstore: invalid workout button")
	}
	return scanWorkoutButton(s.db.QueryRowContext(ctx, `INSERT INTO workout_buttons(id,label,kcal,minutes,created_at) VALUES(?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET label=excluded.label,kcal=excluded.kcal,minutes=excluded.minutes RETURNING `+workoutButtonColumns, b.ID, b.Label, b.Kcal, b.Minutes, stamp(b.CreatedAt)))
}

func (s *Store) ListWorkoutButtons(ctx context.Context) ([]WorkoutButton, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+workoutButtonColumns+` FROM workout_buttons WHERE deleted_at IS NULL ORDER BY created_at,id`)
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

func validConsumerIdentity(id, date, source string, created time.Time) bool {
	return id != "" && validDate(date) && !created.IsZero() && (source == "button" || source == "api" || source == "import")
}

// consumerIdentity resolves the source pair without allowing an ID to change owners.
// The table name comes only from the two accessors below.
func consumerIdentity(ctx context.Context, tx *sql.Tx, table, id, source string, sourceID *string) (string, error) {
	var oldSource string
	var oldSourceID *string
	err := tx.QueryRowContext(ctx, `SELECT source,source_id FROM `+table+` WHERE id=?`, id).Scan(&oldSource, &oldSourceID)
	if err == nil {
		if oldSource != source || (oldSourceID == nil) != (sourceID == nil) || (oldSourceID != nil && *oldSourceID != *sourceID) {
			return "", ErrConflict
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if sourceID != nil {
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT id FROM `+table+` WHERE source=? AND source_id=?`, source, *sourceID).Scan(&existing)
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return id, nil
}

// UpsertWorkout counts each non-null source pair once, retaining its first ID.
func (s *Store) UpsertWorkout(ctx context.Context, w Workout) (Workout, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Workout{}, err
	}
	if !validConsumerIdentity(w.ID, w.RecordDate, w.Source, w.CreatedAt) || !finiteNonnegative(w.Kcal) || w.Minutes < 0 || w.DeletedAt != nil {
		return Workout{}, errors.New("sqlstore: invalid workout")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workout{}, err
	}
	defer tx.Rollback()
	out, err := upsertWorkout(ctx, tx, w)
	if err != nil {
		return Workout{}, err
	}
	return out, tx.Commit()
}

func upsertWorkout(ctx context.Context, tx *sql.Tx, w Workout) (Workout, error) {
	if !validConsumerIdentity(w.ID, w.RecordDate, w.Source, w.CreatedAt) || !finiteNonnegative(w.Kcal) || w.Minutes < 0 || w.DeletedAt != nil {
		return Workout{}, errors.New("sqlstore: invalid workout")
	}
	id, err := consumerIdentity(ctx, tx, "workouts", w.ID, w.Source, w.SourceID)
	if err != nil {
		return Workout{}, err
	}
	out, err := scanWorkout(tx.QueryRowContext(ctx, `INSERT INTO workouts(id,record_date,label,kcal,minutes,source,source_id,button_id,created_at) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET record_date=excluded.record_date,label=excluded.label,kcal=excluded.kcal,minutes=excluded.minutes,button_id=excluded.button_id RETURNING `+workoutColumns, id, w.RecordDate, w.Label, w.Kcal, w.Minutes, w.Source, w.SourceID, w.ButtonID, stamp(w.CreatedAt)))
	if err != nil {
		return Workout{}, err
	}
	return out, nil
}

// ListWorkouts returns active rows in an inclusive date range, oldest first.
func (s *Store) ListWorkouts(ctx context.Context, from, through string) ([]Workout, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	if !validDate(from) || !validDate(through) || from > through {
		return nil, errors.New("sqlstore: invalid date range")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+workoutColumns+` FROM workouts WHERE deleted_at IS NULL AND record_date BETWEEN ? AND ? ORDER BY record_date,created_at,id`, from, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workout{}
	for rows.Next() {
		w, err := scanWorkout(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) WorkoutsOfDate(ctx context.Context, date string) (WorkoutDay, error) {
	rows, err := s.ListWorkouts(ctx, date, date)
	if err != nil {
		return WorkoutDay{}, err
	}
	out := WorkoutDay{Workouts: rows}
	for _, w := range rows {
		out.Kcal += w.Kcal
		out.Minutes += w.Minutes
	}
	return out, nil
}

// UpsertWeight applies the same source identity rule as UpsertWorkout.
func (s *Store) UpsertWeight(ctx context.Context, w Weight) (Weight, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Weight{}, err
	}
	if !validConsumerIdentity(w.ID, w.RecordDate, w.Source, w.CreatedAt) || !finiteNonnegative(w.Kg) || w.Kg == 0 || w.DeletedAt != nil {
		return Weight{}, errors.New("sqlstore: invalid weight")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Weight{}, err
	}
	defer tx.Rollback()
	out, err := upsertWeight(ctx, tx, w)
	if err != nil {
		return Weight{}, err
	}
	return out, tx.Commit()
}

func upsertWeight(ctx context.Context, tx *sql.Tx, w Weight) (Weight, error) {
	if !validConsumerIdentity(w.ID, w.RecordDate, w.Source, w.CreatedAt) || !finiteNonnegative(w.Kg) || w.Kg == 0 || w.DeletedAt != nil {
		return Weight{}, errors.New("sqlstore: invalid weight")
	}
	id, err := consumerIdentity(ctx, tx, "weights", w.ID, w.Source, w.SourceID)
	if err != nil {
		return Weight{}, err
	}
	out, err := scanWeight(tx.QueryRowContext(ctx, `INSERT INTO weights(id,record_date,kg,source,source_id,created_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET record_date=excluded.record_date,kg=excluded.kg RETURNING `+weightColumns, id, w.RecordDate, w.Kg, w.Source, w.SourceID, stamp(w.CreatedAt)))
	if err != nil {
		return Weight{}, err
	}
	return out, nil
}

func (s *Store) ListWeights(ctx context.Context, from, through string) ([]Weight, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	if !validDate(from) || !validDate(through) || from > through {
		return nil, errors.New("sqlstore: invalid date range")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+weightColumns+` FROM weights WHERE deleted_at IS NULL AND record_date BETWEEN ? AND ? ORDER BY record_date,created_at,id`, from, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Weight{}
	for rows.Next() {
		w, err := scanWeight(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// NewestWeight returns sql.ErrNoRows when no active weight exists on or before date.
// Creation time and then ID break ties within a date.
func (s *Store) NewestWeight(ctx context.Context, date string) (Weight, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Weight{}, err
	}
	if !validDate(date) {
		return Weight{}, errors.New("sqlstore: invalid date")
	}
	return scanWeight(s.db.QueryRowContext(ctx, `SELECT `+weightColumns+` FROM weights WHERE deleted_at IS NULL AND record_date<=? ORDER BY record_date DESC,created_at DESC,id DESC LIMIT 1`, date))
}

func (s *Store) deleteConsumer(ctx context.Context, table, id string, at time.Time) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	if id == "" || at.IsZero() {
		return errors.New("sqlstore: delete needs id and time")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET deleted_at=coalesce(deleted_at,?) WHERE id=?`, stamp(at), id)
	return err
}

// Deletes retain the first tombstone and succeed for missing IDs.
func (s *Store) DeleteWorkoutButton(ctx context.Context, id string, at time.Time) error {
	return s.deleteConsumer(ctx, "workout_buttons", id, at)
}
func (s *Store) DeleteWorkout(ctx context.Context, id string, at time.Time) error {
	return s.deleteConsumer(ctx, "workouts", id, at)
}
func (s *Store) DeleteWeight(ctx context.Context, id string, at time.Time) error {
	return s.deleteConsumer(ctx, "weights", id, at)
}
