package fuel

import (
	"context"
	"sort"
	"strings"
	"time"
)

type ProtocolDuplicateItem struct {
	ItemID      string         `json:"item_id"`
	EntryID     string         `json:"entry_id"`
	Date        string         `json:"date"`
	Name        string         `json:"name"`
	Effective   ProtocolAmount `json:"effective"`
	Source      string         `json:"source"`
	MessageTime time.Time      `json:"message_time"`
	Outcome     string         `json:"outcome"`
}
type ProtocolTelegramTurn struct {
	EntryID     string                  `json:"entry_id"`
	Date        string                  `json:"date"`
	MessageTime time.Time               `json:"message_time"`
	EffectiveAt time.Time               `json:"effective_at"`
	Text        string                  `json:"text"`
	Items       []ProtocolDuplicateItem `json:"items"`
	Outcome     string                  `json:"outcome"`
	State       string                  `json:"state,omitempty"`
}
type ProtocolDuplicates struct {
	Local            ProtocolCollection[ProtocolDuplicateItem] `json:"local"`
	Telegram         ProtocolCollection[ProtocolTelegramTurn]  `json:"telegram"`
	Complete         bool                                      `json:"complete"`
	OmittedCount     int                                       `json:"omitted_count"`
	AdditionsBlocked bool                                      `json:"additions_blocked"`
}

// BuildProtocolDuplicates retains pending turns and closes the guard on overflow.
func BuildProtocolDuplicates(items []ProtocolItem, telegram ProtocolCollection[ProtocolTelegramTurn], text string, turn ProtocolTurn, complete bool) (ProtocolDuplicates, error) {
	out := ProtocolDuplicates{Local: protocolCollection([]ProtocolDuplicateItem{}), Telegram: telegram}
	out.Local.Complete = complete
	for _, it := range items {
		anchor := turn.ReceivedAt
		if anchor.IsZero() {
			anchor = turn.EffectiveAt
		}
		age := anchor.Sub(it.CreatedAt)
		if it.RecordDate != turn.Date || age < 0 || age > 10*time.Minute {
			continue
		}
		// Match shared significant words as the existing chat guard does.
		match := protocolPhrase(text, it.Name)
		for _, a := range it.Aliases {
			match = match || protocolPhrase(text, a)
		}
		words := nameWords(text)
		for word := range nameWords(it.Name) {
			if words[word] {
				match = true
			}
		}
		// A photo-only turn cannot rule out any recent food by its caption.
		if !match && strings.TrimSpace(text) != "" {
			continue
		}
		out.Local.Items = append(out.Local.Items, ProtocolDuplicateItem{ItemID: it.ItemID, EntryID: it.EntryID, Date: it.RecordDate, Name: it.Name, Effective: it.Effective, Source: it.Source, MessageTime: it.CreatedAt, Outcome: "done"})
	}
	sort.Slice(out.Local.Items, func(i, j int) bool {
		a, b := out.Local.Items[i], out.Local.Items[j]
		if !a.MessageTime.Equal(b.MessageTime) {
			return a.MessageTime.Before(b.MessageTime)
		}
		return a.ItemID < b.ItemID
	})
	if turn.Via == ViaTelegram {
		out.Telegram = protocolCollection([]ProtocolTelegramTurn{})
	} else {
		out.Telegram.Items = []ProtocolTelegramTurn{}
		for _, t := range telegram.Items {
			if t.Outcome == StatusPending {
				t.State, t.Outcome = t.Outcome, "pending"
			}
			delta := t.EffectiveAt.Sub(turn.EffectiveAt)
			if delta >= -3*time.Hour && delta <= 3*time.Hour {
				out.Telegram.Items = append(out.Telegram.Items, t)
			}
		}
		sort.Slice(out.Telegram.Items, func(i, j int) bool {
			a, b := out.Telegram.Items[i], out.Telegram.Items[j]
			if !a.MessageTime.Equal(b.MessageTime) {
				return a.MessageTime.Before(b.MessageTime)
			}
			return a.EntryID < b.EntryID
		})
	}
	for len(out.Local.Items) > 24 {
		out.Local.omit(0)
	}
	for len(out.Telegram.Items) > 20 {
		out.Telegram.omit(0)
	}
	update := func() {
		out.Complete = out.Local.Complete && out.Telegram.Complete && !out.Local.Unavailable && !out.Telegram.Unavailable
		out.OmittedCount = out.Local.OmittedCount + out.Telegram.OmittedCount
		out.AdditionsBlocked = !out.Complete
	}
	update()
	for protocolSize(out, 24*1024, "duplicates") != nil {
		if len(out.Local.Items) == 0 && len(out.Telegram.Items) == 0 {
			break
		}
		if len(out.Telegram.Items) == 0 || (len(out.Local.Items) > 0 && out.Local.Items[0].MessageTime.Before(out.Telegram.Items[0].MessageTime)) {
			out.Local.omit(0)
		} else {
			out.Telegram.omit(0)
		}
		update()
	}
	return out, protocolSize(out, 24*1024, "duplicates")
}
func protocolEntryOutcome(s *Service, e Entry) string {
	if state := s.entryStatus(e); state != StatusPending {
		return state
	}
	return "pending"
}

func (r *ProtocolServiceReader) protocolPendingTelegram(ctx context.Context) (ProtocolCollection[ProtocolTelegramTurn], error) {
	if r.pendingTelegram != nil {
		return protocolCopy(*r.pendingTelegram)
	}
	if r.PendingTelegram == nil {
		out := protocolCollection([]ProtocolTelegramTurn{})
		// Account contexts cannot claim a complete guard without the job reader.
		if r.Service.o.AccountID != "" {
			out.Complete, out.Unavailable = false, true
		}
		return out, nil
	}
	pending, err := r.PendingTelegram.ProtocolPendingTelegram(ctx, r.Service.o.AccountID)
	if err != nil {
		return ProtocolCollection[ProtocolTelegramTurn]{}, err
	}
	return protocolCopy(pending)
}

func protocolWriteSummary(s *Service, e Entry) string {
	parts := []string{}
	ops := s.journal.Ops()
	sort.Slice(ops, func(i, j int) bool {
		if !ops[i].CreatedAt.Equal(ops[j].CreatedAt) {
			return ops[i].CreatedAt.Before(ops[j].CreatedAt)
		}
		return ops[i].ID < ops[j].ID
	})
	for _, op := range ops {
		if op.State != OpDone || (op.EntryID != e.ID && !protocolContains(e.FixOps, op.ID)) {
			continue
		}
		action := op.Reason
		if action == "" {
			action = op.Kind
		}
		name, _ := op.Data["item"].(string)
		if it, ok := s.journal.Item(op.ItemID); ok {
			name = it.Name
		}
		parts = append(parts, strings.TrimSpace(action+" "+name))
	}
	return strings.Join(parts, "; ")
}
func (r *ProtocolServiceReader) ProtocolTelegram(ctx context.Context, at time.Time) (ProtocolCollection[ProtocolTelegramTurn], error) {
	if err := ctx.Err(); err != nil {
		return ProtocolCollection[ProtocolTelegramTurn]{}, err
	}
	pending, err := r.protocolPendingTelegram(ctx)
	if err != nil {
		return ProtocolCollection[ProtocolTelegramTurn]{}, err
	}
	s := r.Service
	s.feed.mu.Lock()
	feed := append([]FeedItem{}, s.feed.items...)
	s.feed.mu.Unlock()
	byEntry := map[string]FeedItem{}
	for _, f := range feed {
		if f.Via == ViaTelegram && f.Role == "user" && f.EntryID != nil {
			byEntry[*f.EntryID] = f
		}
	}
	out := []ProtocolTelegramTurn{}
	for _, e := range s.journal.Entries() {
		f, found := byEntry[e.ID]
		if !found && e.Via != ViaTelegram && !strings.HasPrefix(e.ClientID, "tg-") {
			continue
		}
		when := e.EatenAt
		if when.IsZero() {
			when = e.CreatedAt
		}
		delta := when.Sub(at)
		if delta < -3*time.Hour || delta > 3*time.Hour {
			continue
		}
		t := ProtocolTelegramTurn{EntryID: e.ID, Date: e.Date, MessageTime: e.CreatedAt, EffectiveAt: when, Text: e.UserText, Outcome: protocolEntryOutcome(s, e), State: s.entryStatus(e), Items: []ProtocolDuplicateItem{}}
		if found && f.Text != nil {
			t.Text = *f.Text
		}
		// Clinical turns carry identity and outcome only.
		if e.Clinical || clinicalWords(t.Text) {
			t.Text = ""
			out = append(out, t)
			continue
		}
		day, err := r.ProtocolDay(ctx, e.Date)
		if err != nil {
			return ProtocolCollection[ProtocolTelegramTurn]{}, err
		}
		for _, it := range day.Items {
			if it.EntryID == e.ID {
				t.Items = append(t.Items, ProtocolDuplicateItem{ItemID: it.ItemID, EntryID: e.ID, Date: it.RecordDate, Name: it.Name, Effective: it.Effective, Source: "telegram", MessageTime: e.CreatedAt, Outcome: t.Outcome})
			}
		}
		out = append(out, t)
	}
	for _, t := range pending.Items {
		if t.EffectiveAt.IsZero() {
			t.EffectiveAt = t.MessageTime
		}
		delta := t.EffectiveAt.Sub(at)
		if delta < -3*time.Hour || delta > 3*time.Hour {
			continue
		}
		if t.State == "" {
			t.State = t.Outcome
		}
		if t.State == "" {
			t.State = "accepted"
		}
		t.Outcome = "pending"
		// Pending jobs have no authoritative food set yet.
		t.Items = []ProtocolDuplicateItem{}
		if clinicalWords(t.Text) {
			t.Text = ""
		}
		out = append(out, t)
	}
	pending.Items = out
	return pending, nil
}
