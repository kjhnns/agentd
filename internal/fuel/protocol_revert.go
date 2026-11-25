package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

// protocolGroupVersion includes every row, including an undo marker.
func protocolGroupVersion(rows []Value, id string) string {
	g := itemGroup(rows, id)
	values := map[string]any{}
	if g != nil {
		for _, row := range g.rows {
			values[row.ID] = row.Data
		}
	}
	return protocolHash(values)
}
func protocolRevertBindings(r ProtocolReceipt, days map[string][]Value) []protocolItemBinding {
	ids := map[string]string{}
	for _, change := range r.Changes {
		if len(change.RowIDs) == 0 {
			continue
		}
		if change.ItemID != "" {
			ids[change.ItemID] = change.Date
		}
		if change.PreviousItemID != "" {
			ids[change.PreviousItemID] = change.PreviousDate
		}
	}
	keys := []string{}
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	out := []protocolItemBinding{}
	for _, id := range keys {
		out = append(out, protocolItemBinding{ID: id, Date: ids[id], Version: protocolGroupVersion(days[ids[id]], id)})
	}
	return out
}
func (s *Service) handleProtocolRevert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID string `json:"client_id"`
	}
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, 4096), &in); err != nil || !clientIDRe.MatchString(in.ClientID) {
		writeErr(w, errf(400, "bad_input", false, "client_id is required"))
		return
	}
	e, err := protocolTurnExecutor(s)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	result, err := e.revert(r.Context(), r.PathValue("turn_id"), in.ClientID)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	out, err := e.protocolTurnResponse(r.Context(), result)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	writeProtocolLog(w, out)
}

// Revert hides exactly the receipt's appended rows, restoring the prior reducer state.
// The receipt and tombstones commit under the same SQLite writer transaction.
func (e *ProtocolExecutor) revert(ctx context.Context, id, clientID string) (ProtocolResult, error) {
	var result ProtocolResult
	err := e.guarded(ctx, func() error {
		s := e.Service
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if !s.o.Consumer || s.local.export {
			return errf(409, "revert_unavailable", false, "this store cannot revert a turn")
		}
		original, err := e.Store.GetTurn(ctx, id)
		if err != nil {
			return err
		}
		if original.Receipt == nil {
			return errf(409, "revert_unavailable", false, "turn has no committed receipt")
		}
		var old ProtocolReceipt
		if err := json.Unmarshal(original.Receipt.Outcome, &old); err != nil {
			return err
		}
		u := url.URL{Scheme: "file", Path: s.o.StorePath}
		q := u.Query()
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "foreign_keys(1)")
		u.RawQuery = q.Encode()
		db, err := sql.Open("sqlite", u.String())
		if err != nil {
			return err
		}
		defer db.Close()
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		hash := protocolHash(struct{ Route, ID string }{"revert", id})
		var priorID, priorHash string
		err = conn.QueryRowContext(ctx, "SELECT id,request_hash FROM turns WHERE client_id=?", clientID).Scan(&priorID, &priorHash)
		if err == nil {
			if priorHash != hash {
				return sqlstore.ErrConflict
			}
			var raw []byte
			if err := conn.QueryRowContext(ctx, "SELECT outcome FROM turn_receipts WHERE turn_id=?", priorID).Scan(&raw); err != nil {
				return err
			}
			var receipt ProtocolReceipt
			if err := json.Unmarshal(raw, &receipt); err != nil {
				return err
			}
			result = ProtocolResult{TurnID: priorID, State: sqlstore.TurnCommitted, Replay: true, Receipt: &receipt, ReceiptJSON: raw}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		conflict := func() error {
			return errf(409, "revert_conflict", false, "turn cannot be reverted because its affected state changed or is not reversible")
		}
		if old.RevertedTurnID != "" || len(old.RevertBindings) == 0 {
			return conflict()
		}
		var used int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM turn_receipts WHERE json_extract(outcome,'$.reverted_turn_id')=?`, id).Scan(&used); err != nil {
			return err
		}
		if used != 0 {
			return conflict()
		}
		for _, b := range old.RevertBindings {
			rows, err := e.protocolRows(ctx, b.Date)
			if err != nil {
				return err
			}
			if protocolGroupVersion(rows, b.ID) != b.Version {
				return conflict()
			}
			// Any later revert involving this item also invalidates the original receipt.
			var later int
			if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM turn_receipts r, json_each(r.outcome,'$.revert_bindings') b WHERE json_extract(r.outcome,'$.reverted_turn_id') IS NOT NULL AND json_extract(b.value,'$.id')=? AND r.rowid>(SELECT rowid FROM turn_receipts WHERE turn_id=?)`, b.ID, id).Scan(&later); err != nil {
				return err
			}
			if later > 0 {
				return conflict()
			}
		}
		// Only consumed plans belong to this intake reversal. Saved artifacts stay.
		for _, c := range old.Changes {
			if c.PlanID == "" || c.Kind != "relog" {
				continue
			}
			res, err := conn.ExecContext(ctx, "UPDATE plans SET consumed_at=NULL,consumed_by=NULL WHERE id=? AND consumed_by=? AND consumed_at IS NOT NULL", c.PlanID, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return conflict()
			}
		}
		now := s.o.Now()
		turnID := newID("en_")
		t := sqlstore.Turn{ID: turnID, ClientID: clientID, RequestHash: hash, AcceptedAt: now}
		_, receipt, journal := protocolEmptyReceipt(t, old.Turn, protocolRevertSummary(old))
		receipt.RevertedTurnID = id
		receipt.RevertBindings = old.RevertBindings
		for date, totals := range old.Days {
			receipt.Days[date] = ProtocolDayTotals{Before: totals.After, After: totals.Before}
		}
		for _, c := range old.Changes {
			for _, rowID := range c.RowIDs {
				res, err := conn.ExecContext(ctx, "UPDATE local_values SET deleted=1 WHERE id=? AND deleted=0", rowID)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n != 1 {
					return conflict()
				}
				if _, err := conn.ExecContext(ctx, "DELETE FROM food_rows WHERE id=?", rowID); err != nil {
					return err
				}
			}
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		metadata, _ := json.Marshal(struct {
			Turn ProtocolTurn `json:"turn"`
		}{receipt.Turn})
		at := now.UTC().Format(time.RFC3339Nano)
		if _, err := conn.ExecContext(ctx, `INSERT INTO turns(id,client_id,request_hash,state,backend,profile,accepted_at,updated_at,metadata) VALUES(?,?,?,'committed','code','revert/1',?,?,?)`, turnID, clientID, hash, at, at, metadata); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO turn_receipts(turn_id,outcome,committed_at) VALUES(?,?,?)`, turnID, raw, at); err != nil {
			return err
		}
		event, _ := json.Marshal(journal)
		inserted, err := conn.ExecContext(ctx, `INSERT INTO local_events(stream,payload) VALUES('journal',?)`, event)
		if err != nil {
			return err
		}
		seq, err := inserted.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO journal(kind,at,entry_id,payload,event_key) VALUES('txn',?,?,?,?)`, at, turnID, event, fmt.Sprintf("local:%d", seq)); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO store_metadata(key,value) VALUES('last_write',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, at+":"+turnID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return err
		}
		result = ProtocolResult{TurnID: turnID, State: sqlstore.TurnCommitted, Receipt: &receipt, ReceiptJSON: raw}
		s.journal.mu.Lock()
		s.journal.apply(journal)
		s.journal.mu.Unlock()
		return s.cache.refreshLocalLocked(ctx, receipt.Entry.Date)
	})
	return result, err
}

func (e *ProtocolExecutor) wasReverted(ctx context.Context, id string) (bool, error) {
	u := url.URL{Scheme: "file", Path: e.Service.o.StorePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return false, err
	}
	defer db.Close()
	var count int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM turn_receipts WHERE json_extract(outcome,'$.reverted_turn_id')=?`, id).Scan(&count)
	return count > 0, err
}

func protocolRevertSummary(r ProtocolReceipt) string {
	lines := []string{}
	roots := map[string]string{}
	seen := map[string]bool{}
	for _, c := range r.Changes {
		if len(c.RowIDs) == 0 {
			continue
		}
		root := c.ItemID
		if c.PreviousItemID != "" {
			root = c.PreviousItemID
		}
		if original := roots[root]; original != "" {
			root = original
		}
		if root != "" {
			roots[c.ItemID] = root
			if seen[root] {
				continue
			}
			seen[root] = true
		}
		if c.Before != nil {
			line := "Restored " + protocolItemLabel(c.Before.Item) + " to " + protocolAmountEnergy(*c.Before)
			date := c.Date
			if c.PreviousDate != "" {
				date = c.PreviousDate
			}
			if date != "" {
				line += " for " + protocolDayWords(date, r.Turn.Date)
			}
			lines = append(lines, line+".")
		} else if c.After != nil {
			lines = append(lines, "Removed "+protocolItemLabel(c.After.Item)+" ("+protocolFoodAmount(*c.After)+").")
		}
		if c.PlanID != "" && c.Kind == "relog" {
			lines[len(lines)-1] = strings.TrimSuffix(lines[len(lines)-1], ".") + "; the plan is available again."
		}
	}
	if len(lines) == 0 {
		return "Reverted the changes from this turn."
	}
	return strings.Join(lines, " ")
}
