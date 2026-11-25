package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// consumerTx pins its connection until commit or rollback finishes.
// Discard it if COMMIT fails because SQLite may still have an open transaction.
type consumerTx struct {
	*sql.Tx
	conn *sql.Conn
}

func (s *Store) beginConsumerTx(ctx context.Context) (*consumerTx, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &consumerTx{Tx: tx, conn: conn}, nil
}

func (tx *consumerTx) Commit() error {
	err := tx.Tx.Commit()
	if err != nil {
		_ = tx.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = tx.conn.Close()
	return err
}

func (tx *consumerTx) Rollback() error {
	err := tx.Tx.Rollback()
	if err != nil && !errors.Is(err, sql.ErrTxDone) {
		_ = tx.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = tx.conn.Close()
	return err
}

// Turn is a durable, account-local request reservation. One database owns one account.
//
// Recovery state machine:
//   - Admission atomically creates accepted and its supplied user feed events.
//   - CommitTurn atomically changes accepted to committed with all encoded rows,
//     journal projections, export obligations, plans, consumption and the receipt.
//   - FailTurn atomically changes accepted to failed with a terminal JSON outcome.
//     Both terminal states are immutable. Repeated admission returns stored state.
//   - CompleteTurnProjection atomically publishes legacy reply events and marks the
//     receipt projected. A committed receipt remains pending until that succeeds.
//
// After a crash, an absent reservation may be admitted. An accepted reservation
// has no committed domain effects. The caller must not dispatch its model again:
// fail the interrupted attempt, or reconcile a known in-flight commit first.
// For committed, replay the receipt and resume pending projection and exports.
// Never repeat domain writes or the model. For failed, replay Failure only.
// If commit acknowledgement is uncertain, reopen and read the turn and receipt
// before reporting an outcome. Do not infer rollback from a timeout alone.
//
// Callers hold the account lifecycle lease across admission, commit, failure and
// projection. They recheck authorization and versions under their mutation locks.
// This package cannot authorize an account or schedule recovery. Only the caller
// receiving replay=false from AdmitTurn may dispatch the first model attempt.
type Turn struct {
	ID          string
	ClientID    string
	RequestHash string
	State       TurnState
	Backend     string
	Profile     string
	AcceptedAt  time.Time
	UpdatedAt   time.Time
	Metadata    json.RawMessage
	Failure     json.RawMessage
	Receipt     *TurnReceipt
}

type TurnState string

const (
	TurnAccepted  TurnState = "accepted"
	TurnCommitted TurnState = "committed"
	TurnFailed    TurnState = "failed"
)

// TurnStateError rejects a transition out of a terminal state.
type TurnStateError struct {
	ID    string
	State TurnState
}

func (e *TurnStateError) Error() string { return fmt.Sprintf("sqlstore: turn %s is %s", e.ID, e.State) }
func (e *TurnStateError) Unwrap() error { return ErrConflict }

// TurnAdmission pins the backend, profile and caller-encoded audit metadata.
// Metadata can retain token, scope, generation and request context without secrets.
// Events contain the already-encoded accepted user line in the legacy format.
type TurnAdmission struct {
	ID          string
	ClientID    string
	RequestHash string
	Backend     string
	Profile     string
	At          time.Time
	Metadata    json.RawMessage
	Events      []LocalEvent
}

// TurnReceipt retains exact JSON for replay, rendering and pending projection.
type TurnReceipt struct {
	TurnID      string
	Outcome     json.RawMessage
	CommittedAt time.Time
	ProjectedAt *time.Time
}

func jsonOrNull(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`null`)
	}
	return raw
}

const turnColumns = `id,client_id,request_hash,state,backend,profile,accepted_at,updated_at,metadata,failure`

func scanTurn(row scanner) (Turn, error) {
	var t Turn
	var accepted, updated string
	var failure []byte
	err := row.Scan(&t.ID, &t.ClientID, &t.RequestHash, &t.State, &t.Backend, &t.Profile, &accepted, &updated, &t.Metadata, &failure)
	t.Failure = failure
	if err == nil {
		t.AcceptedAt, err = time.Parse(time.RFC3339Nano, accepted)
	}
	if err == nil {
		t.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	}
	return t, err
}

func scanTurnReceipt(row scanner) (TurnReceipt, error) {
	var r TurnReceipt
	var at string
	var projected sql.NullString
	err := row.Scan(&r.TurnID, &r.Outcome, &at, &projected)
	if err == nil {
		r.CommittedAt, err = time.Parse(time.RFC3339Nano, at)
	}
	if err == nil && projected.Valid {
		var t time.Time
		t, err = time.Parse(time.RFC3339Nano, projected.String)
		r.ProjectedAt = &t
	}
	return r, err
}

const receiptColumns = `turn_id,outcome,committed_at,projected_at`

func receiptInTx(ctx context.Context, tx *sql.Tx, id string) (TurnReceipt, error) {
	return scanTurnReceipt(tx.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM turn_receipts WHERE turn_id=?`, id))
}

// AdmitTurn reserves client identity forever. Same-hash retries return the stored
// outcome and replay=true, even when backend or profile configuration changed.
func (s *Store) AdmitTurn(ctx context.Context, in TurnAdmission) (Turn, bool, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Turn{}, false, err
	}
	if in.ClientID == "" || in.RequestHash == "" {
		return Turn{}, false, errors.New("sqlstore: admission needs client id and request hash")
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return Turn{}, false, err
	}
	defer tx.Rollback()
	old, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE client_id=?`, in.ClientID))
	if err == nil {
		if old.RequestHash != in.RequestHash {
			return Turn{}, false, ErrConflict
		}
		if old.State == TurnCommitted {
			r, e := receiptInTx(ctx, tx.Tx, old.ID)
			if e != nil {
				return Turn{}, false, e
			}
			old.Receipt = &r
		}
		return old, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Turn{}, false, err
	}
	in.Metadata = jsonOrNull(in.Metadata)
	if in.ID == "" || in.Backend == "" || in.Profile == "" || in.At.IsZero() || !json.Valid(in.Metadata) {
		return Turn{}, false, errors.New("sqlstore: invalid turn admission")
	}
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM turns WHERE id=?`, in.ID).Scan(&exists); err != nil {
		return Turn{}, false, err
	}
	if exists != 0 {
		return Turn{}, false, ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO turns(id,client_id,request_hash,state,backend,profile,accepted_at,updated_at,metadata) VALUES(?,?,?,'accepted',?,?,?,?,?)`, in.ID, in.ClientID, in.RequestHash, in.Backend, in.Profile, stamp(in.At), stamp(in.At), []byte(in.Metadata))
	if err != nil {
		return Turn{}, false, err
	}
	if len(in.Events) > 0 {
		if err = commitLocalChecked(ctx, tx.Tx, in.Events, nil, false, true); err != nil {
			return Turn{}, false, err
		}
	}
	t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id=?`, in.ID))
	if err != nil {
		return Turn{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return Turn{}, false, err
	}
	return t, false, nil
}

func (s *Store) GetTurn(ctx context.Context, id string) (Turn, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Turn{}, err
	}
	// A transaction keeps the state and receipt in the same snapshot.
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return Turn{}, err
	}
	defer tx.Rollback()
	t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id=?`, id))
	if err == nil && t.State == TurnCommitted {
		var r TurnReceipt
		r, err = receiptInTx(ctx, tx.Tx, id)
		t.Receipt = &r
	}
	return t, err
}

// ListAcceptedTurns supports reconciliation without redispatching a model.
func (s *Store) ListAcceptedTurns(ctx context.Context) ([]Turn, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE state='accepted' ORDER BY accepted_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Turn{}
	for rows.Next() {
		t, e := scanTurn(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TurnRows is an ordered batch of encoded local writes. Corrections and moves use
// the existing append-only row and journal envelopes. Dish templates are supplied
// in journal events as the existing spread object. No food fields are re-encoded.
type TurnRows struct {
	Events []LocalEvent
	Values []LocalValue
	Export bool
}

// TurnOperation contains exactly one row batch, new frozen plan or consumption.
// Consumption and its corresponding encoded food rows belong to the same commit.
type TurnOperation struct {
	Rows    *TurnRows
	Plan    *Plan
	Consume *PlanSelection
}

// MetadataCheck compares a caller-owned revision inside the transaction.
// A nil Value requires the key to be absent. Callers must maintain these revisions
// for every writer whose changes can invalidate their simulated operations.
type MetadataCheck struct {
	Key   string
	Value *string
}

type TurnCommit struct {
	At         time.Time
	Operations []TurnOperation
	Metrics    []MetricDefinition
	Checks     []MetadataCheck
	Outcome    json.RawMessage
}

// CommitTurn applies an ordered operation list and receipt in one transaction.
// A committed retry returns the original receipt without applying its arguments.
// The caller supplies normalized food and complete legacy replay envelopes.
func (s *Store) CommitTurn(ctx context.Context, id string, in TurnCommit) (TurnReceipt, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return TurnReceipt{}, err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return TurnReceipt{}, err
	}
	defer tx.Rollback()
	t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id=?`, id))
	if err != nil {
		return TurnReceipt{}, err
	}
	if t.State == TurnCommitted {
		return receiptInTx(ctx, tx.Tx, id)
	}
	if t.State != TurnAccepted {
		return TurnReceipt{}, &TurnStateError{id, t.State}
	}
	if in.At.Before(t.AcceptedAt) || in.At.IsZero() || !json.Valid(in.Outcome) {
		return TurnReceipt{}, errors.New("sqlstore: invalid turn receipt or time")
	}
	for _, check := range in.Checks {
		var value string
		err = tx.QueryRowContext(ctx, `SELECT value FROM store_metadata WHERE key=?`, check.Key).Scan(&value)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return TurnReceipt{}, err
		}
		if (check.Value == nil && err == nil) || (check.Value != nil && (err != nil || value != *check.Value)) {
			return TurnReceipt{}, ErrConflict
		}
	}
	for _, m := range in.Metrics {
		if _, err = registerMetric(ctx, tx.Tx, m); err != nil {
			return TurnReceipt{}, err
		}
	}
	for _, op := range in.Operations {
		n := 0
		if op.Rows != nil {
			n++
		}
		if op.Plan != nil {
			n++
		}
		if op.Consume != nil {
			n++
		}
		if n != 1 {
			return TurnReceipt{}, errors.New("sqlstore: turn operation needs exactly one action")
		}
		switch {
		case op.Rows != nil:
			err = commitLocalChecked(ctx, tx.Tx, op.Rows.Events, op.Rows.Values, op.Rows.Export, true)
		case op.Plan != nil:
			err = insertPlan(ctx, tx.Tx, *op.Plan)
			if errors.Is(err, ErrConflict) {
				err = &ProjectionConflictError{"plans", op.Plan.ID}
			}
		case op.Consume != nil:
			_, err = consumePlan(ctx, tx.Tx, *op.Consume, in.At, id)
		}
		if err != nil {
			return TurnReceipt{}, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO turn_receipts(turn_id,outcome,committed_at) VALUES(?,?,?)`, id, []byte(in.Outcome), stamp(in.At))
	if err != nil {
		return TurnReceipt{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE turns SET state='committed',updated_at=? WHERE id=?`, stamp(in.At), id); err != nil {
		return TurnReceipt{}, err
	}
	r, err := receiptInTx(ctx, tx.Tx, id)
	if err != nil {
		return TurnReceipt{}, err
	}
	if err = tx.Commit(); err != nil {
		return TurnReceipt{}, err
	}
	return r, nil
}

// FailTurn stores the first terminal failure. Repeating failure preserves it.
// A committed turn cannot be failed, even after cancellation or timeout.
func (s *Store) FailTurn(ctx context.Context, id string, at time.Time, outcome json.RawMessage) (Turn, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return Turn{}, err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return Turn{}, err
	}
	defer tx.Rollback()
	t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id=?`, id))
	if err != nil {
		return Turn{}, err
	}
	if t.State == TurnFailed {
		return t, nil
	}
	if t.State != TurnAccepted {
		return Turn{}, &TurnStateError{id, t.State}
	}
	if at.IsZero() || at.Before(t.AcceptedAt) || !json.Valid(outcome) {
		return Turn{}, errors.New("sqlstore: invalid failure outcome or time")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE turns SET state='failed',updated_at=?,failure=? WHERE id=?`, stamp(at), []byte(outcome), id); err != nil {
		return Turn{}, err
	}
	t, err = scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id=?`, id))
	if err != nil {
		return Turn{}, err
	}
	if err = tx.Commit(); err != nil {
		return Turn{}, err
	}
	return t, nil
}

func (s *Store) GetTurnReceipt(ctx context.Context, id string) (TurnReceipt, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return TurnReceipt{}, err
	}
	return scanTurnReceipt(s.db.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM turn_receipts WHERE turn_id=?`, id))
}

// PendingTurnProjections is the durable receipt outbox for reply publication.
// Existing export_outbox rows separately track remote Variables delivery.
func (s *Store) PendingTurnProjections(ctx context.Context) ([]TurnReceipt, error) {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+receiptColumns+` FROM turn_receipts WHERE projected_at IS NULL ORDER BY committed_at,turn_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TurnReceipt{}
	for rows.Next() {
		r, e := scanTurnReceipt(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CompleteTurnProjection publishes caller-encoded reply envelopes exactly once.
// Rebuild memory from LocalEvents after a crash between SQL commit and publication.
func (s *Store) CompleteTurnProjection(ctx context.Context, id string, events []LocalEvent, at time.Time) error {
	if err := s.requireConsumerSchema(ctx); err != nil {
		return err
	}
	tx, err := s.beginConsumerTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := receiptInTx(ctx, tx.Tx, id)
	if err != nil {
		return err
	}
	if r.ProjectedAt != nil {
		return nil
	}
	if at.IsZero() || at.Before(r.CommittedAt) {
		return errors.New("sqlstore: invalid projection time")
	}
	if err = commitLocalChecked(ctx, tx.Tx, events, nil, false, true); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE turn_receipts SET projected_at=? WHERE turn_id=?`, stamp(at), id); err != nil {
		return err
	}
	return tx.Commit()
}
