package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

type protocolUndoKey struct{}

// Keep the selection outside model data and retain it across Telegram retries.
type protocolUndoSelection struct {
	TurnID  string `json:"turn_id,omitempty"`
	Event   int64  `json:"event,omitempty"`
	Food    int64  `json:"food,omitempty"`
	Refusal string `json:"refusal,omitempty"`
}

type protocolUndoReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The caller holds stateMu while building the food context.
func (e *ProtocolExecutor) selectUndo(ctx context.Context) (protocolUndoSelection, error) {
	s := e.Service
	if !s.o.Consumer || s.local.export {
		return protocolUndoSelection{Refusal: protocolUndoUnavailable}, nil
	}
	u := url.URL{Scheme: "file", Path: s.o.StorePath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return protocolUndoSelection{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return protocolUndoSelection{}, err
	}
	defer tx.Rollback()
	return protocolSelectUndo(ctx, tx, s.o.Now())
}

// Food changes include fraction choices and imported edits without new rows.
// Ignore feed publication, goals, plans, workouts and weights.
func protocolSelectUndo(ctx context.Context, db protocolUndoReader, now time.Time) (protocolUndoSelection, error) {
	var out protocolUndoSelection
	var rowID string
	err := db.QueryRowContext(ctx, `SELECT seq,id FROM local_values WHERE food=1 ORDER BY seq DESC LIMIT 1`).Scan(&out.Food, &rowID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	var raw []byte
	var committed string
	err = db.QueryRowContext(ctx, `SELECT e.seq,COALESCE(r.outcome,'null'),COALESCE(r.committed_at,'')
 FROM local_events e LEFT JOIN turn_receipts r ON r.turn_id=json_extract(e.payload,'$.entry.id')
 WHERE e.stream='food_import' OR (e.stream='journal' AND (
 json_type(e.payload,'$.fraction')='object' OR
 EXISTS (SELECT 1 FROM json_each(e.payload,'$.ops') op JOIN local_values v
 ON v.id=json_extract(op.value,'$.op_id') WHERE v.food=1)
 OR (json_extract(r.outcome,'$.reverted_turn_id') IS NOT NULL
 AND e.seq=(SELECT min(first.seq) FROM local_events first
 WHERE first.stream='journal' AND json_extract(first.payload,'$.entry.id')=r.turn_id))))
 ORDER BY e.seq DESC LIMIT 1`).Scan(&out.Event, &raw, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		out.Refusal = protocolNothingToUndo
		if rowID != "" {
			out.Refusal = protocolUndoUnsupported
		}
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var receipt ProtocolReceipt
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return out, err
	}
	if receipt.RevertedTurnID != "" {
		out.Refusal = protocolUndoConflict
		return out, nil
	}
	// A row without a matching chat receipt must never expose an older turn.
	belongs := false
	for _, change := range receipt.Changes {
		for _, id := range change.RowIDs {
			belongs = belongs || id == rowID
		}
	}
	if !belongs || len(receipt.RevertBindings) == 0 {
		out.Refusal = protocolUndoUnsupported
		return out, nil
	}
	at, err := time.Parse(time.RFC3339Nano, committed)
	if err != nil {
		return out, err
	}
	if !now.IsZero() && now.Sub(at) > 24*time.Hour {
		out.Refusal = protocolNothingToUndo
		return out, nil
	}
	out.TurnID = receipt.TurnID
	return out, nil
}
