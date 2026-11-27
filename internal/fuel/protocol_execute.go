package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const protocolChat = "protocol"

// ProtocolTurnStore permits fault injection without replacing the SQL transaction.
type ProtocolTurnStore interface {
	AdmitTurn(context.Context, sqlstore.TurnAdmission) (sqlstore.Turn, bool, error)
	CommitTurn(context.Context, string, sqlstore.TurnCommit) (sqlstore.TurnReceipt, error)
	FailTurn(context.Context, string, time.Time, json.RawMessage) (sqlstore.Turn, error)
	GetTurn(context.Context, string) (sqlstore.Turn, error)
	CompleteTurnProjection(context.Context, string, []sqlstore.LocalEvent, time.Time) error
}

// ProtocolCommitGuard wraps admission, commit, reconciliation and projection.
// Account callers supply the original request lease. It runs the callback once.
type ProtocolCommitGuard func(context.Context, func() error) error

type ProtocolExecutor struct {
	Service   *Service
	Store     ProtocolTurnStore
	Readers   ProtocolReaders
	Transport Transport
	Guard     ProtocolCommitGuard
	Effort    string
	// revertCommit overrides COMMIT for fault injection.
	revertCommit func(context.Context, *sql.Conn) error
}

type ProtocolExecuteRequest struct {
	undo         protocolUndoSelection
	fixedReply   string
	Confirm      *ProtocolConfirm `json:"confirm,omitempty"`
	ClientOffset *int             `json:"client_offset,omitempty"`
	// EffectiveAtExplicit distinguishes a client timestamp from the ingress default.
	// A retry without a client timestamp keeps the original accepted instant.
	EffectiveAtExplicit bool
	// ClientID is the caller's stable idempotency key within this account.
	ClientID string
	// Context is validated ingress data and trusted server turn metadata.
	Context ProtocolContextRequest
	// Metadata carries optional JSON authorization audit data without credentials.
	Metadata json.RawMessage
}

type ProtocolFailure struct {
	SavedFacts bool               `json:"saved_facts,omitempty"`
	Transport  *CodexFailure      `json:"transport,omitempty"`
	Code       string             `json:"code"`
	Issues     []turnproto.Issue  `json:"issues,omitempty"`
	Execution  *ProtocolExecution `json:"execution,omitempty"`
}

// ProtocolResult distinguishes a durable failure from an unresolved commit.
// ReceiptJSON is the exact stored representation, including on replay.
type ProtocolResult struct {
	Profile     string
	TurnID      string
	State       sqlstore.TurnState
	Replay      bool
	Receipt     *ProtocolReceipt
	ReceiptJSON json.RawMessage
	Failure     *ProtocolFailure
}

// ProtocolReceipt is fuel.turn.receipt/1. Field meanings are stable within v1.
// Entry is the legacy entry projection. Changes are ordered executed intents:
// kind, local op_id, allocated item/row/spread/plan IDs, and before/after values.
// Nil after means removed. A move names both the old and replacement item.
// Days contains full account totals before and after, including unknown counts.
// Plans contains frozen per-item values, totals and evaluated budget previews.
// Reply contains only checked optional parts. Ask and clinical are code routing.
// Operation references in reply use local op_id; changes resolves stored IDs.
// This receipt confirms local commit only. It makes no remote export claim.
type ProtocolReceipt struct {
	MoveDays       []ProtocolMoveDayReceipt     `json:"move_days,omitempty"`
	ReplyMetrics   map[string]goals.Metric      `json:"reply_metrics,omitempty"`
	RevertBindings []protocolItemBinding        `json:"revert_bindings,omitempty"`
	Confirm        *ProtocolConfirmBlock        `json:"confirm,omitempty"`
	FixedReply     string                       `json:"fixed_reply,omitempty"`
	StoredAnswer   json.RawMessage              `json:"stored_answer,omitempty"`
	RevertedTurnID string                       `json:"reverted_turn_id,omitempty"`
	Goals          *ProtocolGoalsReceipt        `json:"goals_chat,omitempty"`
	ChoiceLabels   map[string]string            `json:"choice_labels,omitempty"`
	Weeks          map[string]ProtocolDayTotals `json:"weeks,omitempty"`
	Turn           ProtocolTurn                 `json:"turn"`
	Schema         string                       `json:"schema"`
	TurnID         string                       `json:"turn_id"`
	ContextID      string                       `json:"context_id"`
	Entry          Entry                        `json:"entry"`
	Changes        []ProtocolChange             `json:"changes"`
	Days           map[string]ProtocolDayTotals `json:"days"`
	Plans          []ProtocolPlanReceipt        `json:"plans"`
	Spreads        []Spread                     `json:"spreads"`
	Reply          json.RawMessage              `json:"reply"`
	Ask            []turnproto.Ask              `json:"ask"`
	Clinical       bool                         `json:"clinical"`
	Checks         []turnproto.Issue            `json:"checks"`
	ReplyDropped   []turnproto.Issue            `json:"reply_dropped"`
	AnswerHash     string                       `json:"answer_hash"`
	Execution      *ProtocolExecution           `json:"execution,omitempty"`
}

type ProtocolTotals struct {
	Values  map[string]float64 `json:"values"`
	Unknown map[string]int     `json:"unknown"`
}
type ProtocolDayTotals struct {
	Goals  *goals.Result  `json:"goals,omitempty"`
	Before ProtocolTotals `json:"before"`
	After  ProtocolTotals `json:"after"`
}
type ProtocolChange struct {
	Proportional   bool            `json:"proportional,omitempty"`
	BeforeBase     *turnproto.Food `json:"before_base,omitempty"`
	AfterBase      *turnproto.Food `json:"after_base,omitempty"`
	BeforeShare    *float64        `json:"before_share,omitempty"`
	AfterShare     *float64        `json:"after_share,omitempty"`
	OpID           string          `json:"op_id"`
	Kind           turnproto.Kind  `json:"kind"`
	ItemID         string          `json:"item_id,omitempty"`
	PreviousItemID string          `json:"previous_item_id,omitempty"`
	RowIDs         []string        `json:"row_ids"`
	SpreadID       string          `json:"spread_id,omitempty"`
	PlanID         string          `json:"plan_id,omitempty"`
	Before         *turnproto.Food `json:"before,omitempty"`
	After          *turnproto.Food `json:"after,omitempty"`
	Date           string          `json:"date,omitempty"`
	PreviousDate   string          `json:"previous_date,omitempty"`
	BeforeCount    *float64        `json:"before_count,omitempty"`
	AfterCount     *float64        `json:"after_count,omitempty"`
	BeforeAt       *time.Time      `json:"before_at,omitempty"`
	AfterAt        *time.Time      `json:"after_at,omitempty"`
}
type ProtocolPlanReceipt struct {
	Budgets    []previewBudget  `json:"budgets"`
	OpID       string           `json:"op_id"`
	ID         string           `json:"id"`
	Version    string           `json:"version"`
	Label      string           `json:"label"`
	Date       string           `json:"date"`
	Consumable bool             `json:"consumable"`
	Items      []turnproto.Food `json:"items"`
	Totals     ProtocolTotals   `json:"totals"`
	Goals      *goals.Result    `json:"goals,omitempty"`
}

func (e *ProtocolExecutor) guarded(ctx context.Context, fn func() error) error {
	// Track goal evidence under the write guard so another request cannot affect the reply.
	if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok && clock.profile == turnproto.GoalsProfile {
		run := fn
		fn = func() error {
			before, err := protocolReadGoalSafety(ctx, e.Service.local.db)
			if err != nil {
				return err
			}
			err = run()
			after, readErr := protocolReadGoalSafety(context.WithoutCancel(ctx), e.Service.local.db)
			if readErr == nil {
				a, _ := json.Marshal(before)
				b, _ := json.Marshal(after)
				clock.savedFacts = clock.savedFacts || !bytes.Equal(a, b)
			}
			return errors.Join(err, readErr)
		}
	}

	if e.Guard != nil {
		return e.Guard(ctx, fn)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func protocolRequestHash(r ProtocolExecuteRequest) string {
	if r.Confirm != nil {
		return protocolHash(struct {
			Confirm *ProtocolConfirm
			Mode    string
		}{r.Confirm, "confirm"})
	}
	effective := time.Time{}
	if r.EffectiveAtExplicit {
		effective = r.Context.Turn.EffectiveAt
	}
	photos := []string{}
	for _, p := range r.Context.CurrentPhotos {
		photos = append(photos, protocolHash(p.Bytes))
	}
	return protocolHash(struct {
		Message                      ProtocolMessage
		Mode, Via                    string
		EffectiveAt                  time.Time
		Photos, Dates, Items, Recent []string
		Plan                         string
		PlanReference                bool
		Selectors                    []ProtocolSelectorQuery
	}{r.Context.Message, r.Context.Turn.Mode, r.Context.Turn.Via, effective, photos, r.Context.Dates, r.Context.SelectedItemIDs, r.Context.SelectedRecentKeys, r.Context.SelectedPlanID, r.Context.PlanReference, r.Context.Selectors})
}

// Execute admits one turn and permits one repair attempt.
// The Service and Store must share one authoritative local database and one owner.
// Every writer must join the lifecycle barrier before enabling account traffic.
func (e *ProtocolExecutor) Execute(ctx context.Context, req ProtocolExecuteRequest) (ProtocolResult, error) {
	if req.Context.Turn.Mode == "goals" {
		return e.executeGoals(ctx, req)
	}
	profile := "compact/2"
	if protocolOptimized(e.Transport) {
		profile = "compact/3"
	}
	ctx = context.WithValue(ctx, protocolExecutionKey{}, &protocolExecutionClock{start: time.Now(), profile: profile})
	if e.Service == nil || e.Service.local == nil || e.Store == nil || (e.Transport == nil && req.Confirm == nil) || req.ClientID == "" {
		return ProtocolResult{}, errors.New("protocol: local service, consumer store, transport and client id required")
	}
	s := e.Service
	now := s.o.Now()
	req.Context.TrustedInstructions = ProtocolInstructions
	if req.Context.Turn.Profile != "" && req.Context.Turn.Profile != "minimum" {
		return ProtocolResult{}, errors.New("protocol: minimum profile required")
	}
	req.Context.Turn.Profile = "minimum"
	id := newID("en_")
	req.Context.Turn.TurnID = id
	req.Context.Turn.ContextID = newID("cx_")
	if req.Context.Turn.ReceivedAt.IsZero() {
		req.Context.Turn.ReceivedAt = now
	}
	if req.Context.Turn.EffectiveAt.IsZero() {
		req.Context.Turn.EffectiveAt = now
	}
	if req.Context.Turn.Date == "" {
		loc, err := protocolLoadLocation(req.Context.Turn.TZ)
		if err != nil {
			return ProtocolResult{}, err
		}
		req.Context.Turn.Date = accountDate(req.Context.Turn.EffectiveAt, loc)
	}
	hash := protocolRequestHash(req)
	var turn sqlstore.Turn
	var replay bool
	text := req.Context.Message.Text
	if text == "" {
		text = req.Context.Message.Transcript
	}
	photos := []string{}
	for _, p := range req.Context.CurrentPhotos {
		if p.ID == "" {
			return ProtocolResult{}, errors.New("protocol: current photos must already be stored")
		}
		photos = append(photos, p.ID)
	}
	user := FeedItem{ID: newID("fd_"), At: now, Role: "user", Text: &text, PhotoIDs: photos, EntryID: &id, Key: "u:" + id, Via: protocolLegacyVia(req.Context.Turn.Via)}
	if req.Context.Turn.Mode == "question" {
		user.IntentHint = "ask"
	} else if req.Context.Turn.Mode != "auto" {
		user.IntentHint = req.Context.Turn.Mode
	}
	if req.Confirm != nil {
		ctx = context.WithValue(ctx, protocolConfirmationAdmissionKey{}, protocolConfirmationAdmission{
			accountID: s.o.AccountID,
			validate: func(ctx context.Context) (string, error) {
				s.stateMu.Lock()
				defer s.stateMu.Unlock()
				p, err := e.livePending(ctx, req.Confirm.PendingID)
				if err != nil || p == nil || len(req.Context.CurrentPhotos) != 0 {
					return "", err
				}
				return p.Receipt.Entry.ClientID, nil
			},
		})
	}
	loc, err := protocolLoadLocation(req.Context.Turn.TZ)
	if err != nil {
		return ProtocolResult{}, err
	}
	ctx = context.WithValue(ctx, protocolLocationKey{}, loc)
	err = e.guarded(ctx, func() error {
		f := s.feed
		f.mu.Lock()
		defer f.mu.Unlock()
		user.Seq = 1
		if len(f.items) > 0 {
			user.Seq = f.items[len(f.items)-1].Seq + 1
		}
		user.ID = fmt.Sprintf("f%d", user.Seq)
		user.Blocks = []Block{}
		rawUser, er := json.Marshal(user)
		if er != nil {
			return er
		}
		metadata, er := json.Marshal(struct {
			Schema    string          `json:"schema"`
			Turn      ProtocolTurn    `json:"turn"`
			Audit     json.RawMessage `json:"audit"`
			InputHash string          `json:"input_hash"`
		}{"fuel.turn.admission/1", req.Context.Turn, req.Metadata, protocolInputHash(req)})
		if er != nil {
			return er
		}
		turn, replay, er = e.Store.AdmitTurn(ctx, sqlstore.TurnAdmission{ID: id, ClientID: req.ClientID, RequestHash: hash, Backend: req.Context.Turn.Provider, Profile: "minimum", At: now, Metadata: metadata, Events: []sqlstore.LocalEvent{{Stream: "feed", Data: rawUser}}})
		if er == nil && !replay {
			f.items = append(f.items, user)
			f.index(user)
		}
		return er
	})
	if err != nil {
		return ProtocolResult{}, err
	}
	if replay {
		return protocolStoredResult(turn, true)
	}
	if req.ClientOffset != nil && s.o.AccountID != "" {
		if *req.ClientOffset < -12*3600 || *req.ClientOffset > 14*3600 {
			return e.fail(ctx, turn, "offset", nil, nil)
		}
		if err := e.guarded(ctx, func() error {
			return s.protocolRememberOffset(ctx, req.ClientOffset)
		}); err != nil {
			return e.fail(ctx, turn, "offset", nil, err)
		}
	}
	if req.Confirm != nil {
		return e.finishConfirmation(ctx, turn, req, *req.Confirm)
	}

	readers := e.Readers
	if readers.Days == nil {
		planDB := s.local.db
		if db, ok := e.Store.(*sqlstore.Store); ok {
			planDB = db
		}
		readers = (&ProtocolServiceReader{Service: s, Plans: ProtocolPlanStore{Store: planDB}, PendingTelegram: s.o.PendingTelegram}).Readers()
	}
	if reader, ok := readers.Goals.(*ProtocolServiceReader); ok {
		readers.Goals = protocolLockedGoals{reader}
	}
	var duplicate bool
	var lastWrite string
	var built ProtocolContextResult
	err = e.guarded(ctx, func() error {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		var err error
		duplicate, req.Context.PendingQuestion, err = e.duplicateQuestion(ctx, req)
		if err != nil {
			return err
		}
		req.undo, err = e.selectUndo(ctx)
		if err != nil {
			return err
		}
		lastWrite, err = s.local.db.LocalMeta(ctx, "last_write")
		if err == nil {
			built, err = BuildProtocolContext(ctx, readers, req.Context)
		}
		return err
	})
	if err != nil {
		return e.fail(ctx, turn, "context", nil, err)
	}
	vc, err := e.validationContext(ctx, built)
	if err != nil {
		return e.fail(ctx, turn, "context", nil, err)
	}
	ids := []string{}
	for id, m := range vc.Metrics {
		if m.Active {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	schema, err := turnproto.Schema(turnproto.Minimum, ids)
	if err != nil {
		return e.fail(ctx, turn, "schema", nil, err)
	}
	providerData, err := protocolProviderContext(req.Context, built.Context)
	if err != nil {
		return e.fail(ctx, turn, "context", nil, err)
	}
	providerRequest := TransportRequest{Instructions: ProtocolInstructions, Context: providerData, Images: built.Images, Schema: schema, SchemaName: "fuel_turn_answer", Effort: e.Effort}
	if protocolOptimized(e.Transport) {
		providerRequest, err = protocolProviderRequest(req.Context, built, ids, e.Effort)
		if err != nil {
			return e.fail(ctx, turn, "schema", nil, err)
		}
	}
	var raw json.RawMessage
	var answer turnproto.Answer
	var normalized *turnproto.Normalized
	var simulated turnproto.Result
	var issues []turnproto.Issue
	photoRefused := false
	decode := turnproto.Decode
	if protocolOptimized(e.Transport) {
		decode = func(raw []byte, profile turnproto.Profile, ids []string) (turnproto.Answer, error) {
			return turnproto.DecodeProviderAt(raw, profile, ids, turnproto.When{Date: built.Context.Turn.Date})
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if duplicate {
			answer = turnproto.Answer{Schema: turnproto.AnswerSchema, ContextID: vc.ID, Operations: []turnproto.Operation{{OpID: "duplicate", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Choices: []turnproto.Choice{}, Missing: []string{"duplicate"}}}}, Reply: json.RawMessage(`{"parts":[],"widgets":[]}`)}
			if req.Context.PendingQuestion != nil && len(req.Context.PendingQuestion.Answer) > 0 {
				answer, err = turnproto.Decode(req.Context.PendingQuestion.Answer, turnproto.Minimum, ids)
				answer.ContextID = vc.ID
			}
		} else {
			if err = ctx.Err(); err != nil {
				return e.fail(ctx, turn, "cancelled", nil, err)
			}
			start := time.Now()
			var usage TransportUsage
			raw, usage, err = e.Transport.Call(ctx, providerRequest)
			protocolRecordUsage(ctx, usage, time.Since(start))
			ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock).raw = append([]byte(nil), raw...)
			if s.o.ProtocolDebugAll && len(raw) > 0 {
				name := turn.ID
				if attempt > 0 {
					name += fmt.Sprintf("-repair-%d", attempt)
				}
				if er := e.saveAnswer(ctx, name, raw); er != nil {
					log.Printf("fuel: could not save protocol model answer: %v", er)
				}
			}
			if err != nil {
				return e.fail(ctx, turn, "transport", nil, err)
			}
			if err = ctx.Err(); err != nil {
				return e.fail(ctx, turn, "cancelled", nil, err)
			}
			if line := protocolRawRefusal(raw, len(req.Context.CurrentPhotos) > 0); line != "" {
				req.fixedReply = line
				return e.finishConfirmation(ctx, turn, req, ProtocolConfirm{})
			}
			answer, err = decode(raw, turnproto.Minimum, ids)
			if err != nil {
				var envelope struct {
					Operations []json.RawMessage `json:"operations"`
				}
				if json.Unmarshal(raw, &envelope) != nil || envelope.Operations == nil {
					return e.fail(ctx, turn, "invalid_output", nil, err)
				}
			}
		}
		if err != nil && protocolRawConfirmation(raw) {
			return e.finishConfirmation(ctx, turn, req, ProtocolConfirm{})
		}
		if err == nil {
			if confirmation, ok := protocolPendingReference(answer); ok {
				if answer.ContextID != vc.ID {
					confirmation = ProtocolConfirm{}
				}
				return e.finishConfirmation(ctx, turn, req, confirmation)
			}
		}
		issues = nil
		if err != nil {
			issues = []turnproto.Issue{{Path: "$", Code: "decode", Message: err.Error()}}
		} else {
			normalized, issues = turnproto.Validate(answer, vc)
			for _, issue := range issues {
				photoRefused = photoRefused || issue.Code == "photo_mutation"
			}
			if protocolConfirmationIssue(issues) {
				return e.finishConfirmation(ctx, turn, req, ProtocolConfirm{})
			}
			if duplicate && len(issues) > 0 {
				answer, _ = protocolGuardAnswer(vc, answer, []turnproto.Issue{{Code: "target_guard", Path: "operations.duplicate"}})
				normalized, issues = turnproto.Validate(answer, vc)
			}
			if len(issues) > 0 {
				// Optional templates cannot block independent valid food adds.
				if stripped, ok := turnproto.DropDishes(answer); ok {
					if n, errs := turnproto.Validate(stripped, vc); len(errs) == 0 {
						answer, normalized, issues = stripped, n, nil
					}
				}
			}
			if len(issues) > 0 {
				if proposed, context, ok := protocolGuardProposal(vc, answer, issues); ok {
					answer, vc = proposed, context
					normalized, issues = turnproto.Validate(answer, vc)
				}
			}
			if len(issues) > 0 {
				if guarded, ok := protocolGuardAnswer(vc, answer, issues); ok {
					answer = guarded
					normalized, issues = turnproto.Validate(answer, vc)
				}
			}
			if len(issues) == 0 {
				simulated, issues = turnproto.Simulate(normalized)
			}
		}
		if len(issues) == 0 {
			break
		}
		if attempt == 1 || duplicate {
			return e.fail(ctx, turn, "invalid_operations", issues, nil)
		}
		// Keep the complete stable prefix and original context in the repair call.
		repair, _ := json.Marshal(struct {
			Issues []turnproto.Issue `json:"issues"`
		}{issues})
		providerRequest.Context = append(append(append([]byte(nil), providerRequest.Context[:len(providerRequest.Context)-1]...), []byte(`,"repair":`)...), repair...)
		providerRequest.Context = append(providerRequest.Context, '}')
		err = nil
	}
	for _, op := range normalized.Operations() {
		if op.Kind == turnproto.UndoLastKind {
			return e.undoLast(ctx, turn, req)
		}
	}
	var result ProtocolResult
	err = e.guarded(ctx, func() error {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		fresh, er := BuildProtocolContext(ctx, readers, req.Context)
		if er != nil {
			return er
		}
		if !bytes.Equal(built.JSON, fresh.JSON) {
			targeted := false
			for _, op := range answer.Operations {
				switch op.Kind {
				case turnproto.FixKind, turnproto.RemoveKind, turnproto.MoveKind, turnproto.MoveDayKind, turnproto.RelogKind:
					targeted = true
				}
			}
			if !targeted {
				return errors.New("protocol: context changed before commit")
			}
			current, err := e.validationContext(ctx, fresh)
			if err != nil {
				return err
			}
			answer.ContextID = current.ID
			answer, _ = protocolGuardAnswer(current, answer, []turnproto.Issue{{Code: "stale", Message: "context changed before commit"}})
			normalized, issues = turnproto.Validate(answer, current)
			if len(issues) != 0 {
				return errors.New("protocol: fresh clarification is invalid")
			}
			simulated, issues = turnproto.Simulate(normalized)
			if len(issues) != 0 {
				return errors.New("protocol: fresh clarification cannot be simulated")
			}
			built = fresh
			vc = current
			lastWrite, err = s.local.db.LocalMeta(ctx, "last_write")
			if err != nil {
				return err
			}
		}
		commit, receipt, journal, er := e.materialize(ctx, turn, built, normalized, simulated, answer)
		if er != nil {
			return er
		}
		receipt.StoredAnswer, _ = json.Marshal(answer)
		if len(vc.ConfirmationTargets) > 0 || protocolNeedsConfirmation(answer, vc, e.newestEntry(), built.Context.Turn.Date) || duplicate && protocolHasIntakeChanges(receipt) {
			pending, err := e.makePending(ctx, req, commit, receipt, journal, answer, vc, built.ItemKeys)
			if err != nil {
				return err
			}
			commit, receipt, journal = protocolEmptyReceipt(turn, built.Context.Turn, "")
			receipt.Confirm = &pending.Question
			commit.Operations = append(commit.Operations, protocolEvent(pending, protocolPendingStream))
		}
		if photoRefused {
			receipt.FixedReply = "Please send the removal or move request as text without a photo."
		}
		var revision *string
		if lastWrite != "" {
			revision = &lastWrite
		}
		commit.Checks = append(commit.Checks, sqlstore.MetadataCheck{Key: "last_write", Value: revision})
		receipt.AnswerHash = protocolHash(raw)
		receipt.Execution = protocolExecution(ctx)
		commit.Outcome, er = json.Marshal(receipt)
		if er != nil {
			return er
		}
		stored, er := e.Store.CommitTurn(ctx, turn.ID, commit)
		if er != nil {
			// Read durable state while the lifecycle guard still excludes deletion.
			resolved, readErr := e.Store.GetTurn(context.WithoutCancel(ctx), turn.ID)
			if readErr != nil {
				result = ProtocolResult{TurnID: turn.ID, State: sqlstore.TurnAccepted}
				return errors.Join(er, readErr)
			}
			if resolved.State != sqlstore.TurnCommitted {
				return er
			}
			stored = *resolved.Receipt
		}
		result, er = protocolStoredResult(sqlstore.Turn{ID: turn.ID, State: sqlstore.TurnCommitted, Receipt: &stored}, false)
		if er != nil {
			return er
		}
		s.journal.mu.Lock()
		s.journal.apply(journal)
		s.journal.mu.Unlock()
		// A failed cache publication does not undo the durable receipt.
		if er = s.cache.refreshLocalLocked(context.WithoutCancel(ctx), receipt.Entry.Date); er != nil {
			return er
		}
		return nil
	})
	if result.State == sqlstore.TurnCommitted || result.State == sqlstore.TurnAccepted {
		return result, err
	}
	if err != nil {
		return e.fail(ctx, turn, "commit_rejected", nil, err)
	}
	return result, nil
}

func (e *ProtocolExecutor) fail(ctx context.Context, t sqlstore.Turn, code string, issues []turnproto.Issue, cause error) (ProtocolResult, error) {
	if code == "commit_rejected" && cause != nil && strings.HasPrefix(cause.Error(), "protocol:") {
		issues = append(issues, turnproto.Issue{Code: "storage", Message: cause.Error()})
	}
	f := ProtocolFailure{Code: code, Issues: issues, Execution: protocolExecution(ctx)}
	if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok {
		f.SavedFacts = clock.savedFacts
	}
	var failure *CodexFailure
	if code == "transport" && errors.As(cause, &failure) {
		f.Code, f.Transport = failure.Class, failure
	}
	if !e.Service.o.ProtocolDebugAll && f.Transport == nil {
		if clock, ok := ctx.Value(protocolExecutionKey{}).(*protocolExecutionClock); ok && len(clock.raw) > 0 {
			if er := e.saveAnswer(context.WithoutCancel(ctx), t.ID, clock.raw); er != nil {
				f.Issues = append(f.Issues, turnproto.Issue{Path: "debug", Code: "debug_write", Message: "could not save model answer"})
			}
		}
	}

	raw, _ := json.Marshal(f)
	var saved sqlstore.Turn
	// Failure persistence may outlive a cancelled model, but still needs the lease.
	clean := context.WithoutCancel(ctx)
	err := e.guarded(clean, func() error {
		var er error
		saved, er = e.Store.FailTurn(clean, t.ID, e.Service.o.Now(), raw)
		return er
	})
	if err != nil {
		return ProtocolResult{TurnID: t.ID, State: sqlstore.TurnAccepted}, errors.Join(cause, err)
	}
	result, err := protocolStoredResult(saved, false)
	return result, err
}

func protocolStoredResult(t sqlstore.Turn, replay bool) (ProtocolResult, error) {
	r := ProtocolResult{TurnID: t.ID, State: t.State, Replay: replay, Profile: t.Profile}
	switch t.State {
	case sqlstore.TurnCommitted:
		if t.Receipt == nil {
			return r, errors.New("protocol: committed turn has no receipt")
		}
		var receipt ProtocolReceipt
		if err := json.Unmarshal(t.Receipt.Outcome, &receipt); err != nil {
			return r, err
		}
		if receipt.Schema != "fuel.turn.receipt/1" || receipt.TurnID != t.ID {
			return r, errors.New("protocol: unsupported receipt")
		}
		r.Receipt = &receipt
		r.ReceiptJSON = append(json.RawMessage(nil), t.Receipt.Outcome...)
	case sqlstore.TurnFailed:
		r.Failure = &ProtocolFailure{}
		if err := json.Unmarshal(t.Failure, r.Failure); err != nil {
			return r, err
		}
	case sqlstore.TurnAccepted:
	default:
		return r, errors.New("protocol: unknown turn state")
	}
	return r, nil
}

func protocolCopyJSON(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func protocolFood(it ProtocolItem, base bool) turnproto.Food {
	nutrients, amount, custom := it.Nutrients, it.Effective, it.Custom
	if base {
		nutrients, amount, custom = it.BaseNutrients, it.Base, it.BaseCustom
	}
	f := turnproto.Food{Item: it.Name, Kind: it.Kind, PortionG: amount.PortionG, VolumeML: amount.VolumeML, PortionBasis: "unspecified", FoodClass: "other", Custom: custom, Assumption: "none"}
	_ = protocolCopyJSON(nutrients, &f.Nutrients)
	_ = protocolCopyJSON(it.Levers, &f.Levers)
	return f
}

func protocolContextItem(it ProtocolItem, loc *time.Location) turnproto.Item {
	clock := it.EatenAt.In(loc).Format("15:04")
	f, b := protocolFood(it, false), protocolFood(it, true)
	share := 1.0
	if b.PortionG != nil && *b.PortionG > 0 && f.PortionG != nil {
		share = *f.PortionG / *b.PortionG
	} else if b.VolumeML != nil && *b.VolumeML > 0 && f.VolumeML != nil {
		share = *f.VolumeML / *b.VolumeML
	} else if b.Kcal > 0 {
		share = f.Kcal / b.Kcal
	}
	out := turnproto.Item{CreatedAt: it.CreatedAt, EntryID: it.EntryID, EatenAt: it.EatenAt, ID: it.ItemID, Version: it.Version, When: turnproto.When{Date: it.RecordDate, Time: &clock}, Base: b, Food: f, Share: share, FuelOwned: it.Source == "fuel", PhotoIDs: it.PhotoIDs, CanMove: true, CanRemove: true, AllowedForms: []string{"share", "portion_g", "volume_ml", "portion_g_delta", "volume_ml_delta", "count_delta"}}
	if it.Unit != nil && it.UnitCount != nil {
		var u turnproto.Unit
		_ = protocolCopyJSON(it.Unit, &u)
		out.Dish = &turnproto.Association{SpreadID: it.SpreadID, DishID: it.DishID, Unit: u, Count: *it.UnitCount}
	}
	return out
}

func (e *ProtocolExecutor) validationContext(ctx context.Context, b ProtocolContextResult) (turnproto.Context, error) {
	c := b.Context
	loc, err := protocolLoadLocation(c.Turn.TZ)
	if err != nil {
		return turnproto.Context{}, err
	}
	v := turnproto.Context{IncompleteDates: map[string]bool{}, ID: c.Turn.ContextID, Profile: turnproto.Minimum, Mode: c.Turn.Mode, Today: accountDate(c.Turn.ReceivedAt, loc), Message: strings.TrimSpace(c.Message.Text + " " + c.Message.Transcript), GoalsRevision: c.Goals.Revision, Metrics: map[string]turnproto.Metric{}, Items: map[string]turnproto.Item{}, Recent: map[string]turnproto.Source{}, Plans: map[string]turnproto.FrozenPlan{}, Staples: map[string]turnproto.Staple{}, Dates: map[string]turnproto.DateContext{}}
	if cfg := c.Goals.LeverSettings; cfg != nil {
		if cfg.CoffeeDefault != nil {
			v.CoffeeDefaultBrew = *cfg.CoffeeDefault
		}
		if cfg.Estimator != nil {
			v.PulsesDryToCooked = cfg.Estimator.PulsesDryToCooked
		}
	}
	if c.PendingQuestion != nil {
		v.PendingQuestionID = c.PendingQuestion.ID
	}
	for _, m := range c.Goals.Metrics {
		v.Metrics[m.ID] = turnproto.Metric{Unit: m.Unit, Describe: m.Describe, Active: m.Active}
	}
	for _, day := range c.Days.Items {
		v.IncompleteDates[day.Date] = !day.Complete || day.Unavailable
		v.Dates[day.Date] = turnproto.DateContext{TargetsAvailable: c.Goals.Document != nil || c.Goals.LegacyTargets != nil}
		for _, it := range day.Items {
			pi := protocolContextItem(it, loc)
			// Legacy context has no base levers. Recover them from the exact row group.
			rows, er := e.protocolRows(ctx, it.RecordDate)
			if er != nil {
				return v, er
			}
			key := b.ItemKeys[it.ItemID]
			if key == "" {
				key = it.ItemID
			}
			if g := itemGroup(rows, key); g != nil {
				ls := reduceLevers(g)
				base := Levers{}
				for i, p := range base.ptrs() {
					*p = ls.base[i].ptr()
				}
				if ls.brew != "" {
					base.BrewMethod = &ls.brew
				}
				_ = protocolCopyJSON(base, &pi.Base.Levers)
				bm, _, _ := groupBase(g)
				pi.Share = protocolGroupShare(g, bm)
			}
			v.Items[it.ItemID] = pi
		}
	}
	for i := -7; i <= 1; i++ {
		if _, supplied := v.Dates[dateAdd(v.Today, i)]; !supplied {
			v.IncompleteDates[dateAdd(v.Today, i)] = true
		}
		v.Dates[dateAdd(v.Today, i)] = turnproto.DateContext{Projected: i > 0}
	}
	for _, r := range c.Recent.Items {
		it := protocolContextItem(r.Item, loc)
		v.Recent[r.Key] = turnproto.Source{Version: r.Version, Item: it, Selected: c.selectedRecent[r.Key]}
	}
	for _, p := range c.Plans.Items {
		purpose := "comparison"
		if p.Consumable {
			purpose = "meal"
		}
		fp := turnproto.FrozenPlan{Version: p.Version, Purpose: purpose, Selected: p.ID == c.Plans.DefaultPlanID, Consumed: p.Consumed, ConfirmedMeal: p.ID == c.Plans.DefaultPlanID}
		for _, f := range p.Items {
			fp.Items = append(fp.Items, turnproto.Item{Food: f, Base: f, Share: 1, FuelOwned: true})
		}
		v.Plans[p.ID] = fp
		for _, m := range p.InactiveMetrics {
			if _, ok := v.Metrics[m.ID]; !ok {
				v.Metrics[m.ID] = turnproto.Metric{Unit: m.Unit, Describe: m.Describe}
			}
		}
	}
	for _, st := range c.Staples.Items {
		f := turnproto.Food{Item: st.Key, Kind: "food", PortionG: protocolFloat(100), PortionBasis: "label", FoodClass: "other", Custom: st.Custom, Assumption: "none"}
		_ = protocolCopyJSON(protocolNutrients(st.macros(100)), &f.Nutrients)
		legacy := Levers{}
		for i, p := range legacy.ptrs() {
			*p = st.leverAmounts(100)[i]
		}
		if st.BrewMethod != "" {
			legacy.BrewMethod = &st.BrewMethod
			f.Kind = "drink"
		}
		_ = protocolCopyJSON(legacy, &f.Levers)
		v.Staples[st.Key] = turnproto.Staple{Per100G: f, CarbsBasis: "total"}
	}
	for _, p := range c.Photos.Items {
		if p.Availability != "available" {
			continue
		}
		if p.Role == "current" {
			v.PhotoIDs = append(v.PhotoIDs, p.ID)
		} else {
			v.EvidencePhotoIDs = append(v.EvidencePhotoIDs, p.ID)
		}
	}
	v.PhotoLog = len(v.PhotoIDs) > 0 && (v.Mode == "auto" || v.Mode == "log")
	if c.Duplicates.AdditionsBlocked {
		v.DuplicateSets = append(v.DuplicateSets, turnproto.DuplicateSet{Complete: false})
	}
	addDuplicate := func(d ProtocolDuplicateItem) {
		v.DuplicateSets = append(v.DuplicateSets, turnproto.DuplicateSet{Name: d.Name, Date: c.Turn.Date, CandidateIDs: []string{d.ItemID}, Complete: true})
	}
	for _, d := range c.Duplicates.Local.Items {
		addDuplicate(d)
	}
	for _, t := range c.Duplicates.Telegram.Items {
		if t.Outcome == "pending" || t.Outcome == StatusPending || len(t.Items) == 0 && strings.TrimSpace(t.Text) == "" {
			v.DuplicateSets = append(v.DuplicateSets, turnproto.DuplicateSet{Complete: true, Unresolved: true})
		}
		for _, d := range t.Items {
			addDuplicate(d)
		}
	}
	return v, nil
}

// protocolGroupShare retains shares for items with only custom metric amounts.
func protocolGroupShare(g *group, base Macros) float64 {
	share := shareOf(g, g.c.effective(), base)
	_, portion, volume := groupBase(g)
	if !hasItemMetrics(g.rows) || portion != nil || volume != nil {
		return share
	}
	for _, key := range []string{"kcal", "protein_g", "carbs_g", "fat_g", "volume_ml"} {
		if value := base.Get(key); value.OK && value.V > 0 {
			return share
		}
	}
	for i := len(g.rows) - 1; i >= 0; i-- {
		if value, ok := ItemMetricValue(g.rows[i].Data, "share_after"); ok && value > 0 && value <= 4 {
			return value
		}
	}
	return share
}

func protocolFloat(v float64) *float64 { return &v }

// protocolRejectUnstoredMetrics limits writers without metric integration.
// Saved dish templates lack per-unit metric storage.
// Protocol proportional fixes add metric deltas to the supported row reducer.
// Adds, relogs, undo and frozen plans retain metrics, including custom precision.
func protocolRejectUnstoredMetrics(f turnproto.Food, operation ...string) error {
	if len(operation) == 0 || operation[0] != "save_dishes" {
		return nil
	}
	known := f.SugarG != nil
	for _, v := range f.Custom {
		known = known || v != nil
	}
	if known {
		return fmt.Errorf("protocol: %s metric writer is not integrated", operation[0])
	}
	return nil
}

func protocolFoodMetrics(f turnproto.Food) ItemMetrics {
	return ItemMetrics{SugarG: f.SugarG, Custom: f.Custom}
}

// protocolMetricDelta preserves unknowns and does not round custom values.
func protocolMetricDelta(before, after ItemMetrics) ItemMetrics {
	out := ItemMetrics{Custom: map[string]*float64{}}
	if before.SugarG != nil && after.SugarG != nil {
		out.SugarG = protocolFloat(*after.SugarG - *before.SugarG)
	}
	for id, value := range after.Custom {
		out.Custom[id] = nil
		if old := before.Custom[id]; old != nil && value != nil {
			out.Custom[id] = protocolFloat(*value - *old)
		}
	}
	return out
}

func protocolAddAt(w turnproto.When, t ProtocolTurn, account bool) (time.Time, error) {
	loc, err := protocolLoadLocation(t.TZ)
	if err != nil {
		return time.Time{}, err
	}
	day := &w.Date
	if account && t.Via == "telegram" && w.Date == t.Date && w.Date == accountDate(t.EffectiveAt, loc) {
		// A queued message keeps its clock when the model keeps its date.
		day = nil
	}
	_, at, refusal := resolveDay(day, w.Time, t.ReceivedAt, loc, t.Date, t.EffectiveAt)
	if refusal != "" {
		return time.Time{}, errors.New("protocol: " + refusal)
	}
	return at, nil
}

// Moves preserve the selected item's clock, including a stated replacement.
func protocolMoveAt(w turnproto.When, t ProtocolTurn, account bool) time.Time {
	loc, _ := protocolLoadLocation(t.TZ)
	clock := t.EffectiveAt.In(loc).Format("15:04")
	if w.Time != nil {
		clock = *w.Time
	}
	minute, _ := parseHHMM(clock)
	return moveClock(w.Date, minute, loc, account)
}

func protocolAssociation(a *turnproto.Association, spreads map[string]string) SpreadItem {
	if a == nil {
		return SpreadItem{}
	}
	id := a.SpreadID
	if a.SaveOpID != "" {
		id = spreads[a.SaveOpID]
	}
	return SpreadItem{SpreadID: id, DishID: a.DishID, Unit: &Unit{Label: a.Unit.Label, Plural: a.Unit.Plural, G: a.Unit.G, ML: a.Unit.ML}, UnitCount: protocolFloat(a.Count)}
}

func protocolEffectiveFood(g *group, want turnproto.Food) turnproto.Food {
	var got turnproto.Food
	_ = protocolCopyJSON(want, &got)
	got.Item = protocolGroupName(g)
	m := g.c.effective()
	base, _, _ := groupBase(g)
	got.PortionG, got.VolumeML = amountsAfter(g, m, base)
	_ = protocolCopyJSON(protocolNutrients(m), &got.Nutrients)
	metrics := itemMetricsForGroup(g)
	got.SugarG, got.Custom = metrics.SugarG, metrics.Custom
	ls := reduceLevers(g)
	l := Levers{}
	for i, p := range l.ptrs() {
		*p = ls.amount[i].ptr()
	}
	if ls.brew != "" {
		l.BrewMethod = &ls.brew
	}
	_ = protocolCopyJSON(l, &got.Levers)
	return got
}

func protocolSameFood(a, b turnproto.Food) bool {
	// Row format does not retain estimation evidence or food class.
	a.ScaleG = nil
	b.ScaleG = nil
	a.StapleKey = nil
	b.StapleKey = nil
	a.PortionBasis = ""
	b.PortionBasis = ""
	a.FoodClass = ""
	b.FoodClass = ""
	a.Assumption = ""
	b.Assumption = ""
	// Missing custom values and explicit nulls both mean unknown.
	custom := map[string]bool{}
	for id := range a.Custom {
		custom[id] = true
	}
	for id := range b.Custom {
		custom[id] = true
	}
	for id := range custom {
		if !protocolSameMetric(a.Custom[id], b.Custom[id]) {
			return false
		}
	}
	a.Custom = nil
	b.Custom = nil
	if !protocolSameMetric(a.SugarG, b.SugarG) {
		return false
	}
	a.SugarG, b.SugarG = nil, nil
	empty := func(l *turnproto.LegacyLevers) bool {
		return l == nil || reflect.DeepEqual(*l, turnproto.LegacyLevers{})
	}
	if empty(a.Levers) {
		a.Levers = nil
	}
	if empty(b.Levers) {
		b.Levers = nil
	}
	return reflect.DeepEqual(a, b)
}

// protocolSameMetric allows floating-point roundoff from adding correction deltas.
// It never quantizes stored values or equates unknown with zero.
func protocolSameMetric(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if *a == *b {
		return true
	}
	largest := math.Max(math.Abs(*a), math.Abs(*b))
	ulp := math.Nextafter(largest, math.Inf(1)) - largest
	return math.Abs(*a-*b) <= 8*ulp
}

func (e *ProtocolExecutor) materialize(ctx context.Context, t sqlstore.Turn, b ProtocolContextResult, n *turnproto.Normalized, r turnproto.Result, answer turnproto.Answer) (sqlstore.TurnCommit, ProtocolReceipt, journalRec, error) {
	s := e.Service
	c := b.Context
	at := s.o.Now()
	for _, op := range n.Operations() {
		move, ok := op.Payload.(turnproto.Move)
		if day, isDay := op.Payload.(turnproto.MoveDay); isDay {
			move, ok = turnproto.Move{When: day.When}, true
		}
		if ok {
			found := false
			for _, d := range c.Days.Items {
				found = found || d.Date == move.When.Date
			}
			if !found {
				loc, _ := protocolLoadLocation(c.Turn.TZ)
				reader := ProtocolServiceReader{Service: s}
				d, err := reader.ProtocolDay(context.WithValue(ctx, protocolLocationKey{}, loc), move.When.Date)
				if err != nil {
					return sqlstore.TurnCommit{}, ProtocolReceipt{}, journalRec{}, err
				}
				c.Days.Items = append(c.Days.Items, d)
			}
		}
	}
	entry := Entry{Chat: protocolChat, ID: t.ID, ClientID: t.ClientID, Date: c.Turn.Date, EatenAt: c.Turn.EffectiveAt, CreatedAt: t.AcceptedAt, Intent: "question", ReqHash: t.RequestHash, UserText: c.Message.Text, PhotoIDs: []string{}, ItemIDs: []string{}, Via: protocolLegacyVia(c.Turn.Via), Clinical: answer.ClinicalTopic}
	if c.Message.Transcript != "" {
		entry.Transcript = &c.Message.Transcript
		if entry.UserText == "" {
			entry.UserText = c.Message.Transcript
		}
	}
	for _, p := range c.Photos.Items {
		if p.Role == "current" {
			entry.PhotoIDs = append(entry.PhotoIDs, p.ID)
		}
	}
	receipt := ProtocolReceipt{Turn: c.Turn, Schema: "fuel.turn.receipt/1", TurnID: t.ID, ContextID: c.Turn.ContextID, Changes: []ProtocolChange{}, Days: map[string]ProtocolDayTotals{}, Plans: []ProtocolPlanReceipt{}, Spreads: []Spread{}, Ask: []turnproto.Ask{}, Checks: r.Checks}
	for _, op := range n.Operations() {
		if day, ok := op.Payload.(turnproto.MoveDay); ok {
			count := 0
			for _, step := range r.Steps {
				if step.OpID == op.OpID && step.Kind == turnproto.MoveKind {
					count++
				}
			}
			if count == 0 && len(n.Operations()) == 1 {
				receipt.FixedReply = "Nothing changed."
			}
			if count > 0 {
				receipt.MoveDays = append(receipt.MoveDays, ProtocolMoveDayReceipt{OpID: op.OpID, From: day.From, To: day.When.Date, Count: count})
			}
		}
	}
	receipt.ReplyMetrics = map[string]goals.Metric{}
	for _, m := range c.Goals.Metrics {
		receipt.ReplyMetrics[m.ID] = goals.Metric{ID: m.ID, Label: m.Label, Unit: m.Unit}
	}
	receipt.ChoiceLabels = map[string]string{}
	for _, day := range c.Days.Items {
		for _, it := range day.Items {
			label := it.Name
			if amount := protocolFoodAmount(protocolFood(it, false)); amount != "" {
				label += " (" + amount + ")"
			}
			loc, _ := protocolLoadLocation(c.Turn.TZ)
			label += " at " + it.EatenAt.In(loc).Format("15:04")
			receipt.ChoiceLabels[it.ItemID] = label
		}
	}
	commit := sqlstore.TurnCommit{At: at}
	if c.Goals.Document != nil {
		for _, m := range c.Goals.Document.Metrics {
			commit.Metrics = append(commit.Metrics, sqlstore.MetricDefinition{ID: m.ID, Unit: m.Unit, Describe: m.Describe, FirstSeen: at})
		}
	}
	journal := journalRec{T: "txn", At: at}
	fail := func(err error) (sqlstore.TurnCommit, ProtocolReceipt, journalRec, error) {
		return sqlstore.TurnCommit{}, ProtocolReceipt{}, journalRec{}, err
	}
	days := map[string][]Value{}
	for _, day := range c.Days.Items {
		rows, err := e.protocolRows(ctx, day.Date)
		if err != nil {
			return fail(err)
		}
		days[day.Date] = rows
	}
	spreads := map[string]string{}
	current := map[string]Item{}
	rowValues := []sqlstore.LocalValue{}
	appendOp := func(op Op) error {
		op.State = OpDone
		op.DoneAt = at
		op.ValueID = op.ID
		value := localValue(op, s.local.food)
		rowValues = append(rowValues, value)
		journal.Ops = append(journal.Ops, op)
		var data map[string]any
		if err := json.Unmarshal([]byte(value.Raw), &data); err != nil {
			return err
		}
		days[op.Date] = append(days[op.Date], Value{ID: op.ID, RecordDate: op.Date, CreatedAt: op.CreatedAt, Data: data, VariableID: s.local.food})
		return nil
	}
	for _, intent := range turnproto.WriteIntents(r) {
		change := ProtocolChange{OpID: intent.OpID, Kind: intent.Kind, RowIDs: []string{}}
		switch {
		case intent.Plan != nil:
			p, err := protocolFreezePlan(*intent.Plan, strings.TrimSpace(c.Message.Text+" "+c.Message.Transcript), at)
			if err != nil {
				return fail(err)
			}
			if p.Consumable {
				commit.Operations = append(commit.Operations, sqlstore.TurnOperation{Plan: &p})
			}
			change.PlanID = p.ID
			pr := ProtocolPlanReceipt{OpID: intent.OpID, ID: p.ID, Version: p.Version, Label: p.Label, Date: intent.Plan.Plan.Date, Consumable: p.Consumable, Items: intent.Plan.Plan.Items, Totals: ProtocolTotals{intent.Plan.Totals.Values, intent.Plan.Totals.Unknown}}
			if c.Goals.Document != nil {
				for _, input := range c.Goals.Inputs.Items {
					if input.Date == pr.Date {
						copyInput := input
						copyInput.Intake = protocolSumMaps(input.Intake, pr.Totals.Values)
						copyInput.WeekIntake = protocolSumMaps(input.WeekIntake, pr.Totals.Values)
						copyInput.Unknown = protocolSumCounts(input.Unknown, pr.Totals.Unknown)
						evaluated := copyInput.evaluate(*c.Goals.Document)
						pr.Goals = &evaluated
					}
				}
			}
			if legacy := c.Goals.LegacyTargets; legacy != nil && legacy.Date == pr.Date {
				states := legacy.Macros
				if len(legacy.Budgets) > 0 {
					states = nil
					for _, budget := range legacy.Budgets {
						states = append(states, budget.MacroState)
					}
				}
				for _, state := range states {
					key := state.Key
					if key == "alcohol_g_week" {
						key = "alcohol_g"
					}
					if key == "fluids_ml" {
						key = "water_ml"
					}
					budget := previewBudget{Key: state.Key, Label: state.Label, Unit: state.Unit, Kind: state.Kind, Consumed: state.Consumed, Target: state.Target}
					if pr.Totals.Unknown[key] == 0 {
						if value, ok := pr.Totals.Values[key]; ok {
							budget.Adds = protocolFloat(value)
							budget.After = protocolFloat(round1(state.Consumed + value))
							if state.Target != nil {
								budget.LeftAfter = protocolFloat(round1(*state.Target - *budget.After))
							}
						}
					}
					pr.Budgets = append(pr.Budgets, budget)
				}
			}
			receipt.Plans = append(receipt.Plans, pr)
		case intent.ConsumePlan != nil:
			commit.Operations = append(commit.Operations, sqlstore.TurnOperation{Consume: &sqlstore.PlanSelection{ID: intent.ConsumePlan.Key, Version: intent.ConsumePlan.Version}})
			change.PlanID = intent.ConsumePlan.Key
		case intent.Spread != nil:
			sp := Spread{ID: "sp_" + randHex(8), CreatedAt: at, Title: intent.Spread.Title, PhotoIDs: intent.Spread.PhotoIDs, EntryID: &entry.ID}
			for _, dish := range intent.Spread.Dishes {
				var d Dish
				if err := protocolCopyJSON(dish.Dish, &d); err != nil {
					return fail(err)
				}
				d.ID = dish.ID
				sp.Dishes = append(sp.Dishes, d)
			}
			if err := sp.validate(); err != nil {
				return fail(err)
			}
			journal.Spread = &sp
			entry.SpreadID = sp.ID
			spreads[intent.OpID] = sp.ID
			receipt.Spreads = append(receipt.Spreads, sp)
			change.SpreadID = sp.ID
		case intent.NewItem != nil:
			ni := intent.NewItem
			if err := protocolRejectUnstoredMetrics(ni.Item.Food); err != nil {
				return fail(err)
			}
			localEntry := entry
			localEntry.Date = ni.Item.When.Date
			var err error
			localEntry.EatenAt, err = protocolAddAt(ni.Item.When, c.Turn, s.o.AccountID != "")
			if err != nil {
				return fail(err)
			}
			var mi ModelItem
			if err := protocolCopyJSON(ni.Item.Food, &mi); err != nil {
				return fail(err)
			}
			mi.spread = protocolAssociation(ni.Item.Dish, spreads)
			if intent.Kind == turnproto.RelogKind {
				mi.StapleKey = nil
			}
			// Store the normalized simulation without legacy name-based estimation.
			var data map[string]any
			if err := protocolCopyJSON(ni.Item.Food, &data); err != nil {
				return fail(err)
			}
			it := Item{SpreadItem: mi.spread, ID: newID("it_"), EntryID: entry.ID, Date: localEntry.Date, Name: mi.Item, PortionG: mi.PortionG, Basis: mi.PortionBasis, Kind: mi.Kind, Orig: macrosFromData(data), EatenAt: localEntry.EatenAt, levers: mi.Levers.vals(), brew: mi.Levers.brew()}
			if mi.StapleKey != nil {
				it.StapleKey = *mi.StapleKey
			}
			it.ItemMetrics = protocolFoodMetrics(ni.Item.Food)
			if err := it.ItemMetrics.validate(ni.Item.Food.CarbsG); err != nil {
				return fail(err)
			}
			photoRef := strings.Join(ni.Item.PhotoIDs, ",")
			if intent.Kind == turnproto.RelogKind && ni.Source.Kind != "plan" {
				it.Basis = "repeat"
				photoRef = ""
			}
			opID := newID("op_")
			op := Op{ID: opID, Kind: "original", EntryID: entry.ID, ItemID: it.ID, RowItemID: it.ID, Date: it.Date, Data: originalRowData(it, opID, photoRef), Macros: it.Orig, CreatedAt: at, Attempts: 1, LastTry: at}
			if err := appendOp(op); err != nil {
				return fail(err)
			}
			got := protocolEffectiveFood(itemGroup(days[it.Date], it.ID), ni.Item.Food)
			if !protocolSameFood(got, ni.Item.Food) {
				return fail(errors.New("protocol: legacy builder changes simulated new item"))
			}
			journal.Items = append(journal.Items, it)
			entry.ItemIDs = append(entry.ItemIDs, it.ID)
			if entry.Intent == "question" {
				entry.Intent = "log"
				entry.Date = it.Date
				entry.EatenAt = it.EatenAt
			}
			change.ItemID = it.ID
			change.RowIDs = []string{op.ID}
			change.After = &got
			change.AfterCount = spreadItemFromGroup(itemGroup(days[it.Date], it.ID)).UnitCount
			change.AfterAt = &it.EatenAt
			change.Date = it.Date
		case intent.Mutation != nil:
			m := intent.Mutation
			key := b.ItemKeys[m.ItemID]
			if key == "" {
				key = m.ItemID
			}
			it, ok := current[m.ItemID]
			if !ok {
				it, ok = s.journal.Item(key)
			}
			if !ok {
				it, ok = externalItem(key, m.Before.When.Date, days[m.Before.When.Date])
			}
			if !ok {
				return fail(errors.New("protocol: mutation target missing from local rows"))
			}
			g := itemGroup(days[it.Date], it.ID)
			if g == nil || g.c.undone {
				return fail(errors.New("protocol: mutation target is no longer active"))
			}
			it.Name = protocolGroupName(g)
			before := protocolEffectiveFood(g, m.Before.Food)
			if !protocolSameFood(before, m.Before.Food) {
				return fail(errors.New("protocol: mutation source differs from simulation"))
			}
			change.Before = &before
			change.BeforeCount = spreadItemForRows(spreadItemFromGroup(g), g).UnitCount
			change.BeforeAt = &it.EatenAt
			change.ItemID = it.ID
			change.Date = it.Date
			if isExternalKey(it.ID) {
				journal.Items = append(journal.Items, it)
			}
			var op *Op
			switch intent.Kind {
			case turnproto.FixKind:
				change.Proportional = m.Change.Form != "revised"
				if err := protocolRejectUnstoredMetrics(m.After.Food, m.Change.Form); err != nil {
					return fail(err)
				}
				if m.Change.Form == "revised" {
					if err := protocolRejectUnstoredMetrics(m.Before.Food, "revised"); err != nil {
						return fail(err)
					}
					op = s.protocolRevision(it, g, m.After.Food)
					if op != nil {
						change.BeforeBase, change.AfterBase = &m.Before.Base, &m.After.Food
						change.BeforeShare, change.AfterShare = protocolFloat(m.Before.Share), protocolFloat(1)
					}
				} else {
					tgt := protocolMutationTarget(m)
					var ae *apiError
					op, ae = s.absoluteCorrection(it, days[it.Date], tgt, "fix", nil)
					if ae != nil {
						return fail(fmt.Errorf("protocol: legacy fix rejected: %v", ae))
					}
				}
				if m.Change.Form != "revised" {
					beforeMetrics, afterMetrics := protocolFoodMetrics(before), protocolFoodMetrics(m.After.Food)
					if op == nil && !reflect.DeepEqual(beforeMetrics, afterMetrics) {
						zero := g.c.effective()
						for _, value := range zero.fields() {
							if value.OK {
								*value = known(0)
							}
						}
						created := s.newCorrectionOp(it, requiredKnown(zero), "fix", nil)
						leverScaleDeltas(reduceLevers(g), m.After.Share).putInto(created.Data)
						created.Data["share_after"] = math.Round(m.After.Share*1000) / 1000
						op = &created
					}
					if op != nil {
						protocolMetricDelta(beforeMetrics, afterMetrics).putInto(op.Data)
					}
				}
				if op != nil {
					if isExternalKey(it.ID) && (!s.o.Consumer || s.local.export) {
						state := []string{}
						for _, row := range g.rows {
							state = append(state, row.ID)
						}
						sort.Strings(state)
						s.deterministicOp(op, "op_fix_"+strings.TrimPrefix(it.ID, "v:")+"_"+shortHash(fixTgtString(protocolMutationTarget(m))+"|"+strings.Join(state, ",")))
					}
					if err := appendOp(*op); err != nil {
						return fail(err)
					}
					change.RowIDs = append(change.RowIDs, op.ID)
				}
				got := protocolEffectiveFood(itemGroup(days[it.Date], it.ID), m.After.Food)
				if !protocolSameFood(got, m.After.Food) {
					return fail(errors.New("protocol: legacy revision cannot represent simulated values"))
				}
				change.After = &got
				change.AfterCount = spreadItemForRows(spreadItemFromGroup(g), itemGroup(days[it.Date], it.ID)).UnitCount
				change.AfterAt = &it.EatenAt
			case turnproto.RemoveKind, turnproto.MoveKind:
				undo := s.newCorrectionOp(it, requiredKnown(g.c.cancel()), "undo", nil)
				itemMetricsForGroup(g).scale(-1).putInto(undo.Data)
				leverCancel(reduceLevers(g)).putInto(undo.Data)
				// Local consumer reverts can restore this source for another removal.
				if isExternalKey(it.ID) && (!s.o.Consumer || s.local.export) {
					s.deterministicOp(&undo, "op_undo_"+strings.TrimPrefix(it.ID, "v:"))
				}
				if intent.Kind == turnproto.MoveKind {
					if m.After.When.Date == it.Date {
						if !reflect.DeepEqual(m.After.When.Time, m.Before.When.Time) {
							return fail(errors.New("protocol: legacy move cannot change the time within the same day"))
						}
						change.After = &before
						change.AfterCount = change.BeforeCount
						change.AfterAt = change.BeforeAt
						break
					}
					eff := g.c.effective()
					base, _, _ := groupBase(g)
					portion, _ := amountsAfter(g, eff, base)
					basis, _ := g.orig.Data["portion_basis"].(string)
					if basis == "" {
						basis = "unspecified"
					}
					ls := reduceLevers(g)
					moved := Item{SpreadItem: spreadItemFromGroup(g), ID: newID("it_"), EntryID: entry.ID, Date: m.After.When.Date, Name: it.Name, PortionG: portion, Basis: basis, Kind: it.Kind, Orig: requiredKnown(eff), EatenAt: protocolMoveAt(m.After.When, c.Turn, s.o.Consumer && s.o.AccountID != ""), levers: ls.amount, brew: ls.brew}
					moved.ItemMetrics = itemMetricsForGroup(g)
					opID := newID("op_")
					photo, _ := g.orig.Data["photo_ref"].(string)
					data := originalRowData(moved, opID, photo)
					data["moved_from"] = strings.TrimPrefix(it.ID, "v:")
					data["moved_from_date"] = it.Date
					move := Op{ID: opID, Kind: "original", EntryID: entry.ID, ItemID: moved.ID, RowItemID: moved.ID, Date: moved.Date, Data: data, Macros: moved.Orig, CreatedAt: at, Attempts: 1, LastTry: at}
					if err := appendOp(move); err != nil {
						return fail(err)
					}
					undo.Data["moved_to"] = moved.Date
					undo.PairOp = move.ID
					undo.CreatedAt = at.Add(time.Millisecond)
					journal.Items = append(journal.Items, moved)
					entry.MovedIDs = append(entry.MovedIDs, moved.ID)
					current[m.ItemID] = moved
					change.PreviousItemID = it.ID
					change.ItemID = moved.ID
					change.PreviousDate = it.Date
					change.Date = moved.Date
					change.After = &m.After.Food
					change.AfterCount = change.BeforeCount
					change.AfterAt = &moved.EatenAt
					change.RowIDs = append(change.RowIDs, move.ID)
				}
				if err := appendOp(undo); err != nil {
					return fail(err)
				}
				op = &undo
				change.RowIDs = append(change.RowIDs, undo.ID)
			}
			if entry.Intent == "question" || entry.Intent == "log" {
				entry.Intent = "correct"
			}
			if op != nil {
				entry.FixOps = append(entry.FixOps, change.RowIDs...)
				entry.FixLines = append(entry.FixLines, FixLine{OpID: op.ID, ItemID: it.ID, Text: it.Name})
			}
		}
		receipt.Changes = append(receipt.Changes, change)
	}
	for _, operation := range n.Operations() {
		if ask, ok := operation.Payload.(turnproto.Ask); ok {
			receipt.Ask = append(receipt.Ask, ask)
		}
	}
	// Capture complete day numbers before and after, not just touched contributions.
	for _, day := range c.Days.Items {
		before := ProtocolTotals{day.Totals, day.Unknown}
		after := ProtocolTotals{protocolSumMaps(day.Totals, nil), protocolSumCounts(day.Unknown, nil)}
		if delta, ok := r.Days[day.Date]; ok {
			for k, v := range delta.After.Values {
				after.Values[k] += v - delta.Before.Values[k]
			}
			for k, v := range delta.After.Unknown {
				after.Unknown[k] += v - delta.Before.Unknown[k]
			}
		}
		legacyTotals := totalsFromRows(days[day.Date])
		for _, key := range AllKeys {
			metric := key
			if metric == "volume_ml" {
				metric = "water_ml"
			}
			after.Values[metric] = float64(legacyTotals.Sum[key]) / 10
			after.Unknown[metric] = legacyTotals.Unknown[key]
		}
		receipt.Days[day.Date] = ProtocolDayTotals{Before: before, After: after}
	}
	if c.Goals.Document != nil {
		for _, input := range c.Goals.Inputs.Items {
			day, ok := receipt.Days[input.Date]
			if !ok {
				continue
			}
			input.Intake = day.After.Values
			input.Unknown = day.After.Unknown
			input.WeekIntake = protocolSumMaps(input.WeekIntake, nil)
			for date, change := range r.Days {
				if date >= mondayOf(input.Date) && date <= input.Date {
					for metric, value := range change.After.Values {
						input.WeekIntake[metric] += value - change.Before.Values[metric]
					}
				}
			}
			evaluated := input.evaluate(*c.Goals.Document)
			day.Goals = &evaluated
			receipt.Days[input.Date] = day
		}
	}
	if legacy := c.Goals.LegacyTargets; c.Goals.Document == nil && legacy != nil {
		day, ok := receipt.Days[legacy.Date]
		if ok {
			doc := goals.Doc{Schema: goals.Schema}
			seen := map[string]bool{}
			states := append(append([]MacroState{}, legacy.Macros...), legacy.Intake...)
			for _, budget := range legacy.Budgets {
				states = append(states, budget.MacroState)
			}
			for _, state := range states {
				key := state.Key
				if key == "fluids_ml" {
					key = "water_ml"
				}
				if state.Target == nil || seen[key] {
					continue
				}
				if _, ok := day.After.Values[key]; !ok {
					continue
				}
				kind := state.Kind
				if kind != "floor" && kind != "cap" {
					kind = "range"
				}
				doc.Targets = append(doc.Targets, goals.Target{Metric: key, Kind: kind, Value: goals.Value{Abs: state.Target}})
				seen[key] = true
			}
			evaluated := goals.Evaluate(doc, goals.Input{Date: legacy.Date, Intake: day.After.Values, Unknown: day.After.Unknown})
			day.Goals = &evaluated
			receipt.Days[legacy.Date] = day
		}
	}
	week := ProtocolDayTotals{Before: ProtocolTotals{Values: map[string]float64{}, Unknown: map[string]int{}}, After: ProtocolTotals{Values: map[string]float64{}, Unknown: map[string]int{}}}
	for date, day := range receipt.Days {
		if date >= mondayOf(c.Turn.Date) && date <= c.Turn.Date {
			week.Before.Values = protocolSumMaps(week.Before.Values, day.Before.Values)
			week.Before.Unknown = protocolSumCounts(week.Before.Unknown, day.Before.Unknown)
			week.After.Values = protocolSumMaps(week.After.Values, day.After.Values)
			week.After.Unknown = protocolSumCounts(week.After.Unknown, day.After.Unknown)
		}
	}
	week.Goals = receipt.Days[c.Turn.Date].Goals
	receipt.Weeks = map[string]ProtocolDayTotals{mondayOf(c.Turn.Date): week}
	replyCtx := turnproto.ReplyContext{Sources: map[string]turnproto.ReplySource{}, UnavailableSource: true}
	for date, day := range receipt.Days {
		metrics := []string{}
		for k := range day.After.Values {
			metrics = append(metrics, k)
		}
		sort.Strings(metrics)
		source := turnproto.ReplySource{Metrics: metrics}
		if day.Goals != nil {
			for _, state := range day.Goals.States {
				if state.Unresolved == "" {
					source.BudgetMetrics = append(source.BudgetMetrics, state.Metric)
				}
			}
		}
		replyCtx.Sources["day:"+date] = source
	}
	for key, week := range receipt.Weeks {
		source := turnproto.ReplySource{}
		for metric := range week.After.Values {
			source.Metrics = append(source.Metrics, metric)
		}
		if week.Goals != nil {
			for _, state := range week.Goals.States {
				if state.Period == "week" && state.Unresolved == "" {
					source.BudgetMetrics = append(source.BudgetMetrics, state.Metric)
				}
			}
		}
		replyCtx.Sources["week:"+key] = source
	}
	for _, p := range receipt.Plans {
		replyCtx.RecommendationRequested = replyCtx.RecommendationRequested || !p.Consumable
	}
	receipt.Clinical = answer.ClinicalTopic
	reply, dropped := turnproto.DecodeReply(answer.Reply, n, replyCtx)
	receipt.Reply, _ = json.Marshal(reply)
	receipt.ReplyDropped = dropped
	if entry.Intent == "correct" {
		// Committed protocol changes have one frozen, complete confirmation.
		entry.FixLines = []FixLine{{Text: protocolConfirmation(receipt)}}
	}
	receipt.RevertBindings = protocolRevertBindings(receipt, days)
	receipt.Entry = entry
	journal.Entry = &entry
	rawJournal, err := json.Marshal(journal)
	if err != nil {
		return fail(err)
	}
	commit.Operations = append(commit.Operations, sqlstore.TurnOperation{Rows: &sqlstore.TurnRows{Events: []sqlstore.LocalEvent{{Stream: "journal", Data: rawJournal}}, Values: rowValues, Export: s.local.export}})
	return commit, receipt, journal, nil
}

func protocolSumMaps(a, b map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] += v
	}
	return out
}
func protocolSumCounts(a, b map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] += v
	}
	return out
}

func protocolGroupName(g *group) string {
	if name := baseName(g); name != "" {
		return name
	}
	name, _ := g.orig.Data["item"].(string)
	return name
}

// protocolLockedGoals avoids recursively locking the executor's snapshot lock.
type protocolLockedGoals struct{ reader *ProtocolServiceReader }

func (r protocolLockedGoals) ProtocolGoals(ctx context.Context, date string) (ProtocolGoalsData, error) {
	if r.reader.Service.o.Consumer {
		return r.reader.ProtocolGoals(ctx, date)
	}
	if _, err := os.Stat(filepath.Join(r.reader.Service.o.StateDir, "goals.json")); !errors.Is(err, os.ErrNotExist) {
		return r.reader.ProtocolGoals(ctx, date)
	}
	snap, err := r.reader.protocolLegacySnapshot(date)
	if err != nil {
		return ProtocolGoalsData{}, err
	}
	legacy := &ProtocolLegacyGoals{Date: date, Macros: snap.Macros, Intake: snap.Intake, Budgets: snap.Budgets, Levers: snap.Levers}
	return ProtocolGoalsData{Inputs: protocolCollection([]ProtocolGoalInput{}), Legacy: legacy, Revision: "legacy_" + protocolHash(legacy)}, nil
}

func protocolLegacyVia(via string) string {
	if via == ViaTelegram {
		return via
	}
	return ""
}

func protocolMutationTarget(m *turnproto.MutationWrite) FixTarget {
	switch m.Change.Form {
	case "portion_g", "portion_g_delta":
		return FixTarget{PortionG: m.After.Food.PortionG}
	case "volume_ml", "volume_ml_delta":
		return FixTarget{VolumeML: m.After.Food.VolumeML}
	default:
		// Express increases as absolute base amounts in the existing stored format.
		// Keep the unrounded product so nutrient scaling uses the simulated share.
		if m.After.Share > 1 {
			if base := m.Before.Base.PortionG; base != nil && *base > 0 {
				return FixTarget{PortionG: protocolFloat(*base * m.After.Share)}
			}
			if base := m.Before.Base.VolumeML; base != nil && *base > 0 {
				return FixTarget{VolumeML: protocolFloat(*base * m.After.Share)}
			}
		}
		return FixTarget{Share: &m.After.Share}
	}
}

func (e *ProtocolExecutor) protocolRows(ctx context.Context, date string) ([]Value, error) {
	rows, err := e.Service.local.ByDate(ctx, date)
	if err != nil {
		return nil, err
	}
	food := rows[:0]
	for _, row := range rows {
		if row.VariableID == e.Service.local.food {
			food = append(food, row)
		}
	}
	return food, nil
}

// ErrProtocolTurnDisabled means the caller must return 503 protocol_unavailable.
var ErrProtocolTurnDisabled = errors.New("protocol: consumer local service required")

// ErrProtocolTurnRequest means the caller must return 400 invalid_request.
var ErrProtocolTurnRequest = errors.New("protocol: invalid turn request")

// ProtocolTurnRequest is the adapter between validated ingress and the executor.
// The caller authenticates, validates uploads and selects a backend before calling.
// A request context must retain its account lease until this function returns.
// Use a request job context that survives disconnect but honors lifecycle cancellation.
type ProtocolTurnRequest struct {
	// Request holds the client ID, explicit-time flag, context and audit metadata.
	// Context carries validated message, stored photos, dates and explicit selections.
	// Turn supplies the account TZ, mode, trusted channel, provider and model.
	// The executor allocates IDs, supplies missing times and pins the minimum profile.
	// StateRevision is required; use the ingress revision or a stable admission marker.
	// TrustedInstructions is ignored. Metadata must be JSON without credentials.
	Request ProtocolExecuteRequest
	// Transport is the selected real or fake single-call provider. It must not retry.
	Transport Transport
	// Effort is the configured reasoning effort passed to Transport.Call.
	Effort string
}

// ProtocolTurnResponse contains existing build 57 payloads, not a new wire envelope.
type ProtocolTurnResponse struct {
	// HTTPStatus is 202 while accepted, otherwise 200 for a terminal entry payload.
	HTTPStatus int
	// TurnID is the durable entry ID used by the polling route.
	TurnID string
	// State is accepted, committed or failed in the authoritative turn store.
	State sqlstore.TurnState
	// Replay is true when the turn was already admitted, including all polls.
	Replay bool
	// Log is the POST response. Failed answers contain a clear no-write message.
	Log LogResponse
	// Entry is the GET entry response with the same required arrays and snapshot.
	// Polling refreshes its cards and snapshot after later corrections.
	Entry entryResponse
	// LogJSON is the saved POST response. Write these bytes for exact final replay.
	LogJSON json.RawMessage
}

// RunProtocolTurn admits, executes, projects and renders one protocol turn.
// It never invokes a fallback. Call only behind turn_protocol_enabled.
// Map ErrProtocolTurnRequest to 400, sqlstore.ErrConflict to 409,
// accounts.ErrUnauthorized to 401, accounts.ErrQuota to 429, sql.ErrNoRows to 404,
// and ErrProtocolTurnDisabled or other storage/context errors to 503.
// Use the existing error envelope, including status and error.retryable.
// A nonempty TurnID on error may already be committed. Retry that ID, not a backend.
// Invalid operation lists get one repair attempt before a terminal failed payload.
func RunProtocolTurn(ctx context.Context, s *Service, req ProtocolTurnRequest) (ProtocolTurnResponse, error) {
	e, err := protocolTurnExecutor(s)
	if err != nil {
		return ProtocolTurnResponse{}, err
	}
	if req.Transport == nil || req.Request.ClientID == "" || req.Request.Context.Turn.Provider == "" || req.Request.Context.Turn.Model == "" || req.Request.Context.Turn.StateRevision == "" || req.Request.Context.Turn.Profile != "" && req.Request.Context.Turn.Profile != "minimum" || len(req.Request.Metadata) > 0 && !json.Valid(req.Request.Metadata) {
		return ProtocolTurnResponse{}, ErrProtocolTurnRequest
	}
	if _, err := protocolLoadLocation(req.Request.Context.Turn.TZ); err != nil {
		return ProtocolTurnResponse{}, ErrProtocolTurnRequest
	}
	if !protocolOneOf(req.Request.Context.Turn.Mode, "auto", "log", "question", "later", "goals") || !protocolOneOf(req.Request.Context.Turn.Via, "app", "web", "telegram") {
		return ProtocolTurnResponse{}, ErrProtocolTurnRequest
	}
	for _, photo := range req.Request.Context.CurrentPhotos {
		if photo.ID == "" {
			return ProtocolTurnResponse{}, ErrProtocolTurnRequest
		}
	}
	if _, ok := TelegramPrincipalFromContext(ctx); ok {
		// The adapter timestamp carries no new phone offset.
		req.Request.ClientOffset = nil
	}
	e.Transport, e.Effort = req.Transport, req.Effort
	result, err := e.Execute(ctx, req.Request)
	if err != nil {
		return ProtocolTurnResponse{TurnID: result.TurnID, State: result.State, Replay: result.Replay}, err
	}
	return e.protocolTurnResponse(ctx, result)
}

func protocolTurnExecutor(s *Service) (*ProtocolExecutor, error) {
	// The ingress flag gates new dispatch, not a stored turn's pinned backend.
	if s == nil || !s.o.Consumer || s.local == nil {
		return nil, ErrProtocolTurnDisabled
	}
	e := &ProtocolExecutor{Service: s, Store: s.local.db}
	e.Guard = func(ctx context.Context, fn func() error) error {
		if s.o.AccountID != "" {
			return s.withAccountWrites(ctx, func(context.Context) error { return fn() })
		}
		return s.commitStore(ctx, func(context.Context) error { return fn() })
	}
	return e, nil
}

// protocolSaveAnswer stores only provider output, never context or photos.
func protocolSaveAnswer(dir, id string, raw []byte) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, id+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(raw)
	return errors.Join(err, file.Close())
}

// protocolRevision writes the simulated values using existing revision metadata.
func (s *Service) protocolRevision(it Item, g *group, food turnproto.Food) *Op {
	before := protocolEffectiveFood(g, food)
	base, bp, _ := groupBase(g)
	if protocolSameFood(before, food) && protocolGroupShare(g, base) == 1 {
		return nil
	}
	var data map[string]any
	_ = protocolCopyJSON(food, &data)
	after, current := macrosFromData(data), g.c.effective()
	var delta Macros
	for i, value := range delta.fields() {
		old, next := current.Get(AllKeys[i]), after.Get(AllKeys[i])
		if old.OK && next.OK {
			*value = known(next.V - old.V)
		}
	}
	op := s.newCorrectionOp(it, requiredKnown(delta), "revise", nil)
	portion, _ := amountsAfter(g, current, base)
	if portion == nil {
		portion = bp
	}
	from, to := valuesOf(current, portion), valuesOf(after, food.PortionG)
	ls := reduceLevers(g)
	from.Levers = ls.amount.asMap()
	var levers Levers
	_ = protocolCopyJSON(food.Levers, &levers)
	to.Levers = levers.vals().asMap()
	if levers.BrewMethod != nil {
		to.BrewMethod = *levers.BrewMethod
		op.Data["brew_method"] = *levers.BrewMethod
	}
	var leverDelta leverVals
	for i, next := range levers.vals() {
		if next.OK {
			leverDelta[i] = known(next.V - ls.amount[i].V)
		}
	}
	leverDelta.putInto(op.Data)
	fromValues, toValues := map[string]any{}, map[string]any{}
	_ = protocolCopyJSON(from, &fromValues)
	_ = protocolCopyJSON(to, &toValues)
	beforeMetrics, afterMetrics := protocolFoodMetrics(before), protocolFoodMetrics(food)
	beforeMetrics.putInto(fromValues)
	afterMetrics.putInto(toValues)
	protocolMetricDelta(beforeMetrics, afterMetrics).putInto(op.Data)
	meta := map[string]any{"from": fromValues, "to": toValues, "reason": "restated by the user", "by": "user", "item": food.Item}
	if current.VolumeML.OK || current.CaffeineMG.OK || current.AlcoholG.OK || after.VolumeML.OK || after.CaffeineMG.OK || after.AlcoholG.OK {
		meta["intake"] = recalIntake{VolumeML: food.VolumeML, CaffeineMG: food.CaffeineMG, AlcoholG: food.AlcoholG}
	}
	op.Data["recalibrated"], op.Data["share_after"] = meta, 1.0
	if food.PortionG != nil {
		op.Data["portion_g_after"] = *food.PortionG
	}
	if food.VolumeML != nil {
		op.Data["volume_ml_after"] = *food.VolumeML
	}
	return &op
}

// In account mode protocol_debug_dir is a switch: any nonempty value enables it.
// The account directory owns all debug files and account deletion removes them.
func (e *ProtocolExecutor) saveAnswer(ctx context.Context, id string, raw []byte) error {
	dir := e.Service.o.ProtocolDebugDir
	if dir == "" {
		return nil
	}
	if e.Service.o.AccountID != "" {
		dir = filepath.Join(e.Service.o.StateDir, "protocol-debug")
	}
	return e.guarded(ctx, func() error {
		e.Service.stateMu.Lock()
		defer e.Service.stateMu.Unlock()
		if err := protocolSaveAnswer(dir, id, raw); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		type saved struct {
			name string
			at   time.Time
		}
		files := []saved{}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				files = append(files, saved{entry.Name(), info.ModTime()})
			}
		}
		sort.Slice(files, func(i, j int) bool {
			if files[i].at.Equal(files[j].at) {
				return files[i].name < files[j].name
			}
			return files[i].at.Before(files[j].at)
		})
		for len(files) > 200 {
			if err := os.Remove(filepath.Join(dir, files[0].name)); err != nil {
				return err
			}
			files = files[1:]
		}
		return nil
	})
}
