package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
)

// ProjectionConflictError rejects a write that would leave a different projection.
type ProjectionConflictError struct {
	Table string
	ID    string
}

func (e *ProjectionConflictError) Error() string {
	return fmt.Sprintf("sqlstore: conflicting %s projection for %s", e.Table, e.ID)
}
func (e *ProjectionConflictError) Unwrap() error { return ErrConflict }

func projectionJSONEqual(a, b []byte) bool {
	var x, y any
	da, db := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	da.UseNumber()
	db.UseNumber()
	return da.Decode(&x) == nil && db.Decode(&y) == nil && reflect.DeepEqual(x, y)
}

func checkLocalValue(ctx context.Context, tx *sql.Tx, v LocalValue) error {
	var raw []byte
	var same bool
	err := tx.QueryRowContext(ctx, `SELECT raw,
 variable=?2 AND record_date=?3 AND created_at=?4 AND coalesce(op_id,'')=?5
 AND (?6='' OR coalesce(remote_id,'')=?6) AND own=?7 AND food=?8 AND deleted=0
 FROM local_values WHERE id=?1`, v.ID, v.Variable, v.Date, stamp(v.At), v.OpID, v.RemoteID, v.Own, v.Food).Scan(&raw, &same)
	if err != nil {
		return err
	}
	if !same || !projectionJSONEqual(raw, []byte(v.Raw)) {
		return &ProjectionConflictError{"local_values", v.ID}
	}
	if v.Food && v.Own && v.OpID != "" {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM local_values WHERE own=1 AND food=1 AND op_id=? AND id<>?`, v.OpID, v.ID).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return &ProjectionConflictError{"food_rows", v.ID}
		}
	}
	return nil
}

func checkFoodProjection(ctx context.Context, tx *sql.Tx, v LocalValue) error {
	r, err := scanRow(tx.QueryRowContext(ctx, `SELECT `+rowColumns+` FROM food_rows WHERE id=?`, v.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || r.Source != SourceFueld || r.OpID != v.OpID || r.RecordDate != v.Date || !r.CreatedAt.Equal(v.At) || (v.RemoteID != "" && r.VariablesValueID != v.RemoteID) || !projectionJSONEqual(r.Data, []byte(v.Raw)) {
		return &ProjectionConflictError{"food_rows", v.ID}
	}
	return nil
}

// Only turn callers enable these checks. Legacy mirrors keep their replay rules.
func mirrorLocalChecked(ctx context.Context, tx *sql.Tx, kind, key string, payload json.RawMessage, strict bool) error {
	if err := mirrorLegacy(ctx, tx, kind, key, payload); err != nil {
		return err
	}
	if !strict {
		return nil
	}
	var query, table string
	switch kind {
	case "journal":
		table = "journal"
		query = `SELECT payload,kind IS json_extract(?1,'$.t') AND at IS json_extract(?1,'$.at') AND entry_id IS json_extract(?1,'$.entry.id') AND op_id IS json_extract(?1,'$.op_id') FROM journal WHERE event_key=?2`
	case "feed":
		table = "feed"
		query = `SELECT payload,(json_extract(?1,'$.seq') IS NULL OR local_seq IS json_extract(?1,'$.seq')) AND entry_id IS json_extract(?1,'$.entry_id') AND at IS json_extract(?1,'$.at') FROM feed WHERE id=json_extract(?1,'$.id') AND ?2 IS NOT NULL`
	case "operation":
		table = "operations"
		query = `SELECT payload,entry_id IS json_extract(?1,'$.entry_id') AND item_id IS json_extract(?1,'$.item_id') AND record_date IS json_extract(?1,'$.date') AND created_at IS json_extract(?1,'$.created_at') AND state IS json_extract(?1,'$.state') FROM operations WHERE op_id=json_extract(?1,'$.op_id') AND ?2 IS NOT NULL`
	case "records":
		table = "records"
		query = `SELECT payload,record_id IS json_extract(?1,'$.record_id') AND record_type IS json_extract(?1,'$.type') AND variable IS json_extract(?1,'$.var') AND kind IS json_extract(?1,'$.kind') AND record_date IS json_extract(?1,'$.record_date') AND at IS json_extract(?1,'$.at') AND state IS json_extract(?1,'$.state') AND variables_value_id IS nullif(json_extract(?1,'$.value_id'),'') FROM records WHERE op_id=json_extract(?1,'$.op_id') AND ?2 IS NOT NULL`
	default:
		// Idempotency upserts replace every intended field.
		return nil
	}
	var raw []byte
	var same bool
	err := tx.QueryRowContext(ctx, query, string(payload), key).Scan(&raw, &same)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !same || !projectionJSONEqual(raw, payload) {
		return &ProjectionConflictError{table, key}
	}
	if kind == "journal" {
		var event struct {
			Spread json.RawMessage `json:"spread"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return err
		}
		if len(event.Spread) != 0 && string(event.Spread) != "null" {
			err := tx.QueryRowContext(ctx, `SELECT body,created_at IS json_extract(?1,'$.created_at') AND entry_id IS json_extract(?1,'$.entry_id') FROM spreads WHERE id=json_extract(?1,'$.spread_id')`, string(event.Spread)).Scan(&raw, &same)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err != nil || !same || !projectionJSONEqual(raw, event.Spread) {
				return &ProjectionConflictError{"spreads", key}
			}
		}
	}
	return nil
}
