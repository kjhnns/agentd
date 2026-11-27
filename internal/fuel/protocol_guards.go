package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

type ProtocolPendingQuestion struct {
	Question  string          `json:"question,omitempty"`
	Answer    json.RawMessage `json:"-"`
	ID        string          `json:"id"`
	CreatedAt time.Time       `json:"created_at"`
	Purpose   string          `json:"purpose"`
}

func protocolInputHash(r ProtocolExecuteRequest) string {
	photos := []string{}
	for _, p := range r.Context.CurrentPhotos {
		photos = append(photos, protocolHash(p.Bytes))
	}
	text := r.Context.Message.Text
	if text == "" {
		text = r.Context.Message.Transcript
	} else if r.Context.Message.Transcript != "" {
		text += "\n" + r.Context.Message.Transcript
	}
	return protocolHash(struct {
		Text, Mode, Date, Bucket string
		Photos                   []string
	}{strings.TrimSpace(text), r.Context.Turn.Mode, r.Context.Turn.Date, protocolInputBucket(r), photos})
}

// Read committed outcomes through durable admission events, including after restart.
func (e *ProtocolExecutor) duplicateQuestion(ctx context.Context, req ProtocolExecuteRequest) (bool, *ProtocolPendingQuestion, error) {
	events, err := e.Service.local.db.LocalEvents(ctx, "feed")
	if err != nil {
		return false, nil, err
	}
	same := false
	var pending *ProtocolPendingQuestion
	seen := map[string]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		var f FeedItem
		if err := json.Unmarshal(events[i], &f); err != nil {
			return false, nil, err
		}
		if f.Role != "user" || f.EntryID == nil || *f.EntryID == req.Context.Turn.TurnID || seen[*f.EntryID] {
			continue
		}
		seen[*f.EntryID] = true
		age := req.Context.Turn.ReceivedAt.Sub(f.At)
		if age < 0 || age >= 30*time.Minute {
			continue
		}
		t, err := e.Store.GetTurn(ctx, *f.EntryID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, nil, err
		}
		if t.State != sqlstore.TurnCommitted || t.Receipt == nil {
			continue
		}
		var r ProtocolReceipt
		if err := json.Unmarshal(t.Receipt.Outcome, &r); err != nil {
			return false, nil, err
		}
		var metadata struct {
			InputHash string `json:"input_hash"`
		}
		if err := json.Unmarshal(t.Metadata, &metadata); err != nil {
			return false, nil, err
		}
		reverted, err := e.wasReverted(ctx, t.ID)
		if err != nil {
			return false, nil, err
		}
		if reverted {
			continue
		}
		wrote := !protocolHasIntakeChanges(r) && len(r.Spreads) > 0
		for _, change := range r.Changes {
			if change.After == nil || change.ItemID == "" {
				continue
			}
			rows, er := e.protocolRows(ctx, change.Date)
			if er != nil {
				return false, nil, er
			}
			g := itemGroup(rows, change.ItemID)
			wrote = wrote || g != nil && !g.c.undone
		}
		for _, p := range r.Plans {
			wrote = wrote || p.Consumable
		}
		if age <= 10*time.Minute && wrote && metadata.InputHash == protocolInputHash(req) {
			same = true
			pending = &ProtocolPendingQuestion{ID: t.ID, CreatedAt: t.AcceptedAt, Purpose: "confirm_duplicate", Answer: r.StoredAnswer}
		}
		if pending == nil {
			for _, a := range r.Ask {
				if protocolContains(a.Missing, "duplicate") {
					pending = &ProtocolPendingQuestion{ID: t.ID, CreatedAt: t.AcceptedAt, Purpose: "confirm_duplicate"}
				}
			}
		}
	}
	if !same {
		pending = nil
		events, err := e.Service.local.db.LocalEvents(ctx, protocolPendingStream)
		if err != nil {
			return false, nil, err
		}
		seen := map[string]bool{}
		for i := len(events) - 1; i >= 0; i-- {
			var event struct {
				T       string                `json:"t"`
				Pending protocolPendingAction `json:"pending"`
			}
			if err := json.Unmarshal(events[i], &event); err != nil {
				return false, nil, err
			}
			p := event.Pending
			if event.T != "protocol_pending" || seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			if p.Consumed || !req.Context.Turn.ReceivedAt.Before(p.ExpiresAt) {
				continue
			}
			pending = &ProtocolPendingQuestion{ID: p.ID, CreatedAt: p.CreatedAt, Purpose: "confirm", Question: p.Question.Question}
			break
		}
	}
	return same, pending, nil
}
func protocolGuardAnswer(c turnproto.Context, a turnproto.Answer, issues []turnproto.Issue) (turnproto.Answer, bool) {
	guard := false
	duplicate := false
	for _, i := range issues {
		guard = guard || i.Code == "target_guard" || i.Code == "stale" || i.Code == "ownership" || i.Code == "representation" || i.Code == "confirmation" || i.Code == "photo_mutation"
		duplicate = duplicate || i.Path == "operations.duplicate" || strings.Contains(i.Message, "Telegram")
	}
	if !guard {
		return a, false
	}
	ids := map[string]bool{}
	for _, op := range a.Operations {
		refs := []turnproto.ItemRef{}
		switch p := op.Payload.(type) {
		case turnproto.Fix:
			refs = []turnproto.ItemRef{p.Target}
		case turnproto.Remove:
			refs = []turnproto.ItemRef{p.Target}
		case turnproto.Move:
			refs = p.Targets
		case turnproto.MoveDay:
			refs = p.Except
		case turnproto.Relog:
			refs = []turnproto.ItemRef{{ItemID: p.Source.Key, Version: p.Source.Version}}
		case turnproto.Ask:
			for _, ch := range p.Choices {
				refs = append(refs, turnproto.ItemRef{ItemID: ch.ItemID})
			}
		}
		for _, r := range refs {
			it, ok := c.Items[r.ItemID]
			if !ok {
				continue
			}
			for id, twin := range c.Items {
				if !twin.Hidden && twin.When.Date == it.When.Date && turnproto.NameKey(twin.Food.Item) == turnproto.NameKey(it.Food.Item) {
					ids[id] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		for id, it := range c.Items {
			if !it.Hidden {
				ids[id] = true
			}
		}
	}
	keys := []string{}
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	choices := []turnproto.Choice{}
	for _, id := range keys[:min(len(keys), 60)] {
		it := c.Items[id]
		choices = append(choices, turnproto.Choice{ItemID: id, Version: it.Version, Label: string([]rune(it.Food.Item)[:min(80, len([]rune(it.Food.Item)))])})
	}
	missing := []string{"item"}
	if duplicate {
		missing = []string{"duplicate"}
		choices = []turnproto.Choice{}
	}
	a.Operations = []turnproto.Operation{{OpID: "guard", Kind: turnproto.AskKind, Payload: turnproto.Ask{Purpose: "clarify", Choices: choices, Missing: missing}}}
	a.Reply = json.RawMessage(`{"parts":[],"widgets":[]}`)
	return a, true
}

func protocolInputBucket(r ProtocolExecuteRequest) string {
	if !r.EffectiveAtExplicit {
		return ""
	}
	return r.Context.Turn.EffectiveAt.UTC().Format("2006-01-02T15:04")
}

// Propose a guarded target without treating model evidence as user consent.
func protocolGuardProposal(c turnproto.Context, a turnproto.Answer, issues []turnproto.Issue) (turnproto.Answer, turnproto.Context, bool) {
	if len(issues) != 1 || issues[0].Code != "target_guard" {
		return a, c, false
	}
	index := -1
	var ref turnproto.ItemRef
	for i, op := range a.Operations {
		refs := turnproto.MutationRefs(op)
		if len(refs) == 0 {
			continue
		}
		if index != -1 || len(refs) != 1 {
			return a, c, false
		}
		if op.Kind != turnproto.FixKind && op.Kind != turnproto.RemoveKind {
			return a, c, false
		}
		index, ref = i, refs[0]
	}
	if index < 0 {
		return a, c, false
	}
	it, ok := c.Items[ref.ItemID]
	if !ok || it.Hidden || it.Version != ref.Version || c.IncompleteDates[it.When.Date] {
		return a, c, false
	}
	candidates := map[string]turnproto.Item{}
	for _, candidate := range c.Items {
		if !candidate.Hidden && candidate.When.Date == it.When.Date && turnproto.NameKey(candidate.Food.Item) == turnproto.NameKey(it.Food.Item) {
			candidates[candidate.ID] = candidate
		}
	}
	path := issues[0].Path
	if len(candidates) == 1 {
		if !strings.HasSuffix(path, ".evidence") || a.Operations[index].Kind != turnproto.FixKind || len(c.PhotoIDs) == 0 {
			return a, c, false
		}
	} else {
		if !strings.HasSuffix(path, ".target.disambiguator") || turnproto.VerifiedTwinPick(it, ref.Disambiguator, c) {
			return a, c, false
		}
		at := func(x turnproto.Item) time.Time {
			if !x.CreatedAt.IsZero() {
				return x.CreatedAt
			}
			return x.EatenAt
		}
		for _, candidate := range candidates {
			if at(candidate).IsZero() {
				return a, c, false
			}
			if at(candidate).After(at(it)) {
				it = candidate
			}
		}
		count := 0
		for _, candidate := range candidates {
			if at(candidate).Equal(at(it)) {
				count++
			}
		}
		if count != 1 {
			return a, c, false
		}
	}
	ref = turnproto.ItemRef{ItemID: it.ID, Version: it.Version}
	a.Operations = append([]turnproto.Operation(nil), a.Operations...)
	switch p := a.Operations[index].Payload.(type) {
	case turnproto.Fix:
		p.Target = ref
		a.Operations[index].Payload = p
	case turnproto.Remove:
		p.Target = ref
		a.Operations[index].Payload = p
	}
	c.ConfirmationTargets = map[string]string{it.ID: it.Version}
	if _, errs := turnproto.Validate(a, c); len(errs) > 0 {
		return a, c, false
	}
	return a, c, true
}
