package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const protocolPendingStream = "journal"

type ProtocolConfirm struct {
	PendingID string `json:"pending_id"`
	Accept    bool   `json:"accept"`
}
type ProtocolConfirmBlock struct {
	Type        string `json:"type"`
	PendingID   string `json:"pending_id"`
	Question    string `json:"question"`
	AcceptLabel string `json:"accept_label"`
	RefuseLabel string `json:"refuse_label"`
}
type protocolItemBinding struct {
	ID      string `json:"id"`
	Date    string `json:"date"`
	Version string `json:"version"`
	Epoch   int64  `json:"epoch"`
}

// A pending event freezes the validated writes and their item versions.
// Consumption is another event in the same transaction as the accepted writes.
type protocolPendingAction struct {
	ID        string                `json:"id"`
	CreatedAt time.Time             `json:"created_at"`
	ExpiresAt time.Time             `json:"expires_at"`
	Consumed  bool                  `json:"consumed"`
	InputHash string                `json:"input_hash,omitempty"`
	Question  ProtocolConfirmBlock  `json:"question"`
	Bindings  []protocolItemBinding `json:"bindings"`
	Goals     string                `json:"goals"`
	Commit    sqlstore.TurnCommit   `json:"commit"`
	Receipt   ProtocolReceipt       `json:"receipt"`
	Journal   journalRec            `json:"journal"`
}

func protocolEvent(v any, stream string) sqlstore.TurnOperation {
	raw, _ := json.Marshal(struct {
		T       string    `json:"t"`
		At      time.Time `json:"at"`
		Pending any       `json:"pending"`
	}{"protocol_pending", time.Now(), v})
	return sqlstore.TurnOperation{Rows: &sqlstore.TurnRows{Events: []sqlstore.LocalEvent{{Stream: stream, Data: raw}}}}
}
func (e *ProtocolExecutor) pending(ctx context.Context, id string) (*protocolPendingAction, error) {
	events, err := e.Service.local.db.LocalEvents(ctx, protocolPendingStream)
	if err != nil {
		return nil, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		var event struct {
			T       string                `json:"t"`
			Pending protocolPendingAction `json:"pending"`
		}
		if err := json.Unmarshal(events[i], &event); err != nil {
			return nil, err
		}
		if event.T != "protocol_pending" {
			continue
		}
		p := event.Pending
		if p.ID == id {
			return &p, nil
		}
		// A newer structured question supersedes the previous question.
		return nil, nil
	}
	return nil, nil
}

// livePending checks the same frozen state for admission and execution.
// The caller holds the domain write guard and state lock.
func (e *ProtocolExecutor) livePending(ctx context.Context, id string) (*protocolPendingAction, error) {
	p, err := e.pending(ctx, id)
	if err != nil || p == nil {
		return nil, err
	}
	s := e.Service
	now := s.o.Now()
	if p.Consumed || now.Before(p.CreatedAt) || !now.Before(p.ExpiresAt) {
		return nil, nil
	}
	goals, err := s.local.db.LocalMeta(ctx, consumerGoalsKey)
	if err != nil || goals != p.Goals {
		return nil, err
	}
	for _, op := range p.Commit.Operations {
		if op.Consume != nil {
			plan, err := s.local.db.GetPlan(ctx, op.Consume.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if plan.Version != op.Consume.Version || plan.ConsumedAt != nil {
				return nil, nil
			}
		}
	}
	for _, b := range p.Bindings {
		current, err := e.itemBinding(ctx, b.ID, b.Date)
		if err != nil {
			return nil, err
		}
		if current.Version != b.Version || current.Epoch != b.Epoch {
			return nil, nil
		}
	}
	return p, nil
}
func (e *ProtocolExecutor) itemBinding(ctx context.Context, id, date string) (protocolItemBinding, error) {
	rows, err := e.protocolRows(ctx, date)
	if err != nil {
		return protocolItemBinding{}, err
	}
	epoch, err := e.itemEpoch(ctx, id)
	return protocolItemBinding{ID: id, Date: date, Version: protocolGroupVersion(rows, id), Epoch: epoch}, err
}
func protocolNeedsConfirmation(a turnproto.Answer, c turnproto.Context, newest, date string) bool {
	ids := map[string]bool{}
	for _, op := range a.Operations {
		if day, ok := op.Payload.(turnproto.MoveDay); ok {
			for _, ref := range day.Except {
				if ref.Disambiguator != nil && ref.Disambiguator.Kind == "order" {
					return true
				}
			}
		}
		for _, ref := range turnproto.MutationRefsInContext(op, c) {
			it := c.Items[ref.ItemID]
			ids[it.ID] = true
			if it.When.Date != date && (newest == "" || it.EntryID != newest) {
				return true
			}
			if ref.Disambiguator != nil && ref.Disambiguator.Kind == "order" {
				return true
			}
		}
	}
	return len(ids) > 4
}
func (e *ProtocolExecutor) newestEntry() string {
	s := e.Service
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	var newest *Entry
	for _, entry := range s.journal.entries {
		if len(entry.ItemIDs) == 0 && len(entry.MovedIDs) == 0 {
			continue
		}
		if newest == nil || entry.CreatedAt.After(newest.CreatedAt) || entry.CreatedAt.Equal(newest.CreatedAt) && entry.ID > newest.ID {
			newest = entry
		}
	}
	if newest != nil {
		return newest.ID
	}
	return ""
}
func (e *ProtocolExecutor) makePending(ctx context.Context, req ProtocolExecuteRequest, commit sqlstore.TurnCommit, receipt ProtocolReceipt, journal journalRec, answer turnproto.Answer, vc turnproto.Context, itemKeys map[string]string) (*protocolPendingAction, error) {
	now := e.Service.o.Now()
	p := &protocolPendingAction{ID: newID("pa_"), CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), InputHash: protocolInputHash(req), Commit: commit, Receipt: receipt, Journal: journal}
	p.Commit.Checks = nil
	p.Commit.Outcome = nil
	p.Question = ProtocolConfirmBlock{Type: "confirm", PendingID: p.ID, Question: protocolPendingQuestionText(receipt), AcceptLabel: "Yes", RefuseLabel: "No"}
	var err error
	p.Goals, err = e.Service.local.db.LocalMeta(ctx, consumerGoalsKey)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for _, c := range receipt.Changes {
		if c.Before != nil {
			id, date := c.ItemID, c.Date
			if c.PreviousItemID != "" {
				id, date = c.PreviousItemID, c.PreviousDate
			}
			ids[id] = date
		}
	}
	// Relog sources stay bound even though relog adds a new item.
	for _, op := range answer.Operations {
		if relog, ok := op.Payload.(turnproto.Relog); ok {
			var it turnproto.Item
			if relog.Source.Kind == "item" {
				it = vc.Items[relog.Source.Key]
			}
			if relog.Source.Kind == "recent" {
				it = vc.Recent[relog.Source.Key].Item
			}
			if it.ID != "" {
				id := itemKeys[it.ID]
				if id == "" {
					id = it.ID
				}
				ids[id] = it.When.Date
			}
		}
	}
	keys := make([]string, 0, len(ids))
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		b, err := e.itemBinding(ctx, id, ids[id])
		if err != nil {
			return nil, err
		}
		p.Bindings = append(p.Bindings, b)
	}
	return p, nil
}
func protocolEmptyReceipt(t sqlstore.Turn, turn ProtocolTurn, line string) (sqlstore.TurnCommit, ProtocolReceipt, journalRec) {
	turn.TurnID = t.ID
	r := ProtocolReceipt{Schema: "fuel.turn.receipt/1", TurnID: t.ID, Turn: turn, ContextID: turn.ContextID, FixedReply: line, Days: map[string]ProtocolDayTotals{}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
	r.Entry = Entry{ID: t.ID, ClientID: t.ClientID, ReqHash: t.RequestHash, Chat: protocolChat, Intent: "question", Date: turn.Date, EatenAt: turn.EffectiveAt, CreatedAt: t.AcceptedAt, ItemIDs: []string{}, PhotoIDs: []string{}}
	j := journalRec{T: "txn", At: t.AcceptedAt, Entry: &r.Entry}
	raw, _ := json.Marshal(j)
	return sqlstore.TurnCommit{At: t.AcceptedAt, Operations: []sqlstore.TurnOperation{{Rows: &sqlstore.TurnRows{Events: []sqlstore.LocalEvent{{Stream: "journal", Data: raw}}}}}}, r, j
}
func (e *ProtocolExecutor) finishConfirmation(ctx context.Context, t sqlstore.Turn, req ProtocolExecuteRequest, confirm ProtocolConfirm) (ProtocolResult, error) {
	var out ProtocolResult
	err := e.guarded(ctx, func() error {
		s := e.Service
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		commit, receipt, journal := protocolEmptyReceipt(t, req.Context.Turn, "This confirmation is unavailable. Please send your request again.")
		if req.fixedReply != "" {
			receipt.FixedReply = req.fixedReply
		}
		p, err := e.livePending(ctx, confirm.PendingID)
		if err != nil {
			return err
		}
		valid := p != nil
		if valid && confirm.Accept && len(req.Context.CurrentPhotos) > 0 {
			for _, change := range p.Receipt.Changes {
				if change.Kind == turnproto.FixKind {
					valid = false
					receipt.FixedReply = "Please confirm this change without a photo."
				}
				if change.Kind == turnproto.RemoveKind || change.Kind == turnproto.MoveKind {
					valid = false
					receipt.FixedReply = "Please send the removal or move request as text without a photo."
				}
			}
		}
		if valid {
			if confirm.Accept {
				// The stored list owns every value. The accepting answer supplies only its id.
				var accepted protocolPendingAction
				if err := protocolCopyJSON(p, &accepted); err != nil {
					return err
				}
				commit, receipt, journal = accepted.Commit, accepted.Receipt, accepted.Journal
				for i := range commit.Operations {
					if rows := commit.Operations[i].Rows; rows != nil {
						for j := range rows.Values {
							var data map[string]any
							if err := json.Unmarshal([]byte(rows.Values[j].Raw), &data); err != nil {
								return err
							}
							if data["entry_id"] == p.Receipt.TurnID {
								data["entry_id"] = t.ID
							}
							raw, _ := json.Marshal(data)
							rows.Values[j].Raw = string(raw)
						}
					}
				}
				receipt.Entry.ClientID, receipt.Entry.ReqHash = t.ClientID, t.RequestHash
				receipt.Entry.CreatedAt = t.AcceptedAt
				receipt.TurnID, receipt.Entry.ID, receipt.Turn.TurnID = t.ID, t.ID, t.ID
				for i := range receipt.Spreads {
					if receipt.Spreads[i].EntryID != nil && *receipt.Spreads[i].EntryID == p.Receipt.TurnID {
						id := t.ID
						receipt.Spreads[i].EntryID = &id
					}
				}
				protocolRebindJournal(&journal, p.Receipt.TurnID, &receipt.Entry)
				// Replace the frozen journal envelope with the accepting entry identity.
				for i := range commit.Operations {
					if rows := commit.Operations[i].Rows; rows != nil {
						for j := range rows.Events {
							if rows.Events[j].Stream == "journal" {
								var event journalRec
								_ = json.Unmarshal(rows.Events[j].Data, &event)
								protocolRebindJournal(&event, p.Receipt.TurnID, &receipt.Entry)
								rows.Events[j].Data, _ = json.Marshal(event)
							}
						}
					}
				}
				days := map[string][]Value{}
				for _, binding := range receipt.RevertBindings {
					if _, ok := days[binding.Date]; !ok {
						rows, err := e.protocolRows(ctx, binding.Date)
						if err != nil {
							return err
						}
						days[binding.Date] = rows
					}
				}
				for date, day := range receipt.Days {
					if _, ok := days[date]; !ok {
						rows, err := e.protocolRows(ctx, date)
						if err != nil {
							return err
						}
						days[date] = rows
					}
					day.Before = protocolPendingTotals(days[date])
					receipt.Days[date] = day
				}
				for _, op := range commit.Operations {
					if op.Rows != nil {
						for _, value := range op.Rows.Values {
							var data map[string]any
							_ = json.Unmarshal([]byte(value.Raw), &data)
							days[value.Date] = append(days[value.Date], Value{ID: value.ID, RecordDate: value.Date, CreatedAt: value.At, Data: data, VariableID: value.Variable})
						}
					}
				}
				for date, day := range receipt.Days {
					day.After = protocolPendingTotals(days[date])
					day.Goals = nil
					receipt.Days[date] = day
				}
				// Optional prose and budget previews belong to the question's snapshot.
				receipt.Reply, receipt.Weeks = nil, nil
				receipt.RevertBindings = protocolRevertBindings(receipt, days)
			} else {
				receipt.FixedReply = "Cancelled. Nothing changed."
			}
			commit.Operations = append(commit.Operations, protocolEvent(protocolPendingAction{ID: p.ID, Consumed: true}, protocolPendingStream))
		}
		last, err := s.local.db.LocalMeta(ctx, "last_write")
		if err != nil {
			return err
		}
		if last != "" {
			commit.Checks = []sqlstore.MetadataCheck{{Key: "last_write", Value: &last}}
		}
		commit.At = s.o.Now()
		receipt.Execution = protocolExecution(ctx)
		commit.Outcome, err = json.Marshal(receipt)
		if err != nil {
			return err
		}
		stored, err := e.Store.CommitTurn(ctx, t.ID, commit)
		if err != nil {
			return err
		}
		out, err = protocolStoredResult(sqlstore.Turn{ID: t.ID, State: sqlstore.TurnCommitted, Receipt: &stored}, false)
		if err != nil {
			return err
		}
		s.journal.mu.Lock()
		s.journal.apply(journal)
		s.journal.mu.Unlock()
		return s.cache.refreshLocalLocked(ctx, receipt.Entry.Date)
	})
	if err != nil && out.State == "" {
		return e.fail(ctx, t, "commit_rejected", nil, err)
	}
	return out, err
}
func protocolPendingReference(a turnproto.Answer) (ProtocolConfirm, bool) {
	for _, op := range a.Operations {
		if op.Kind == turnproto.UndoLastKind {
			return ProtocolConfirm{}, false
		}
	}
	for _, op := range a.Operations {
		if p, ok := op.Payload.(turnproto.Pending); ok {
			if len(a.Operations) != 1 || a.ClinicalTopic {
				return ProtocolConfirm{}, true
			}
			return ProtocolConfirm{PendingID: p.PendingID, Accept: op.Kind == turnproto.AcceptPendingKind}, true
		}
	}
	return ProtocolConfirm{}, false
}
func protocolConfirmationIssue(issues []turnproto.Issue) bool {
	for _, i := range issues {
		if i.Code == "confirmation" {
			return true
		}
	}
	return false
}

// Inspect operation structure before repair can discard a confirmation reference.
func protocolRawConfirmation(raw []byte) bool {
	var envelope struct {
		Operations []struct {
			Kind    string `json:"kind"`
			Payload struct {
				Duplicate struct {
					QuestionID json.RawMessage `json:"question_id"`
				} `json:"duplicate"`
			} `json:"payload"`
		} `json:"operations"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return false
	}
	for _, op := range envelope.Operations {
		if op.Kind == "undo_last" {
			return false
		}
	}
	for _, op := range envelope.Operations {
		if op.Kind == "accept_pending" || op.Kind == "reject_pending" {
			return true
		}
		if q := op.Payload.Duplicate.QuestionID; len(q) > 0 && string(q) != "null" {
			return true
		}
	}
	return false
}

func protocolRawRefusal(raw []byte, photo bool) string {
	var envelope struct {
		Operations []struct {
			Kind    string `json:"kind"`
			Payload struct {
				Target  turnproto.ItemRef   `json:"target"`
				Targets []turnproto.ItemRef `json:"targets"`
			} `json:"payload"`
		} `json:"operations"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	for _, op := range envelope.Operations {
		if op.Kind == "undo_last" {
			return ""
		}
	}
	ids := map[string]bool{}
	for _, op := range envelope.Operations {
		if photo && (op.Kind == "remove" || op.Kind == "move" || op.Kind == "move_day") {
			return "Please send the removal or move request as text without a photo."
		}
		if op.Kind == "fix" || op.Kind == "remove" {
			if op.Payload.Target.ItemID != "" {
				ids[op.Payload.Target.ItemID] = true
			}
		}
		if op.Kind == "move" {
			for _, ref := range op.Payload.Targets {
				ids[ref.ItemID] = true
			}
		}
	}
	if len(ids) > 12 {
		return "Please make changes to at most twelve stored items at a time. Do this in steps."
	}
	return ""
}

func (e *ProtocolExecutor) itemEpoch(ctx context.Context, id string) (int64, error) {
	u := url.URL{Scheme: "file", Path: e.Service.o.StorePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var epoch int64
	key := strings.TrimPrefix(id, "v:")
	err = db.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM local_values WHERE json_extract(raw,'$.item_id') IN (?,?) OR id=?`, id, key, key).Scan(&epoch)
	return epoch, err
}

func (c *ProtocolConfirm) UnmarshalJSON(raw []byte) error {
	var wire struct {
		PendingID string `json:"pending_id"`
		Accept    *bool  `json:"accept"`
	}
	if err := decodeStrict(bytes.NewReader(raw), &wire); err != nil {
		return err
	}
	if strings.TrimSpace(wire.PendingID) == "" || wire.Accept == nil {
		return errors.New("confirmation needs pending_id and accept")
	}
	c.PendingID, c.Accept = wire.PendingID, *wire.Accept
	return nil
}

// Change only structural entry references when a stored action gets its own turn.
func protocolRebindJournal(j *journalRec, old string, entry *Entry) {
	if j.Entry != nil && j.Entry.ID == old {
		j.Entry = entry
	}
	for i := range j.Items {
		if j.Items[i].EntryID == old {
			j.Items[i].EntryID = entry.ID
		}
	}
	for i := range j.Ops {
		if j.Ops[i].EntryID == old {
			j.Ops[i].EntryID = entry.ID
		}
		if j.Ops[i].Data["entry_id"] == old {
			j.Ops[i].Data["entry_id"] = entry.ID
		}
	}
	if j.Spread != nil && j.Spread.EntryID != nil && *j.Spread.EntryID == old {
		id := entry.ID
		j.Spread.EntryID = &id
	}
}

func protocolPendingTotals(rows []Value) ProtocolTotals {
	totals := totalsFromRows(rows)
	out := ProtocolTotals{Values: map[string]float64{}}
	for _, key := range AllKeys {
		metric := key
		if metric == "volume_ml" {
			metric = "water_ml"
		}
		out.Values[metric] = float64(totals.Sum[key]) / 10
	}
	metrics := itemMetricTotals(rows, itemMetricIDs(rows)...)
	for key, total := range metrics {
		out.Values[key] = total.Consumed
	}
	out.Unknown = accountUnknown(totals, metrics)
	return out
}

func protocolPendingQuestionText(r ProtocolReceipt) string {
	parts := []string{}
	summaries := map[string]ProtocolMoveDayReceipt{}
	for _, day := range r.MoveDays {
		summaries[day.OpID] = day
	}
	rendered := map[string]bool{}
	for _, c := range r.Changes {
		if day, ok := summaries[c.OpID]; ok && c.Kind == turnproto.MoveKind {
			if !rendered[c.OpID] {
				parts = append(parts, protocolMoveDayLine(day, true))
				rendered[c.OpID] = true
			}
			continue
		}
		switch c.Kind {
		case turnproto.FixKind:
			if c.Before == nil || c.After == nil {
				continue
			}
			line := "Change " + protocolItemLabel(c.Before.Item)
			if protocolFoodAmount(*c.Before) != protocolFoodAmount(*c.After) {
				line += " from " + protocolFoodAmount(*c.Before) + " to " + protocolFoodAmount(*c.After)
			} else if values := protocolChangeValues(c, r.ReplyMetrics); len(values) > 0 {
				line += ": " + protocolNaturalList(values)
			}
			parts = append(parts, line+"?")
		case turnproto.RemoveKind:
			if c.Before == nil {
				continue
			}
			line := "Remove " + protocolItemLabel(c.Before.Item)
			if amount := protocolFoodAmount(*c.Before); amount != "" {
				line += " (" + amount + ")"
			}
			if c.BeforeAt != nil {
				loc, err := protocolLoadLocation(r.Turn.TZ)
				if err == nil {
					line += " logged at " + c.BeforeAt.In(loc).Format("15:04")
				}
			}
			parts = append(parts, line+"?")
		case turnproto.AddKind, turnproto.RelogKind:
			if c.After != nil {
				parts = append(parts, "Log "+protocolItemLabel(c.After.Item)+" ("+protocolFoodSummary(*c.After)+")?")
			}
		case turnproto.MoveKind:
			if c.Before != nil {
				parts = append(parts, "Move "+protocolItemLabel(c.Before.Item)+" to "+protocolDayWords(c.Date, r.Turn.Date)+"?")
			}
		}
	}
	if len(parts) == 0 {
		return "Apply these changes?"
	}
	return strings.Join(parts, " ")
}
