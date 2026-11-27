package fuel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

const ProtocolContextSchema = "fuel.turn.context/1"

type protocolLocationKey struct{}

// ProtocolCollection distinguishes an empty read from unavailable or omitted data.
type ProtocolCollection[T any] struct {
	Items        []T  `json:"items"`
	Complete     bool `json:"complete"`
	OmittedCount int  `json:"omitted_count"`
	Unavailable  bool `json:"unavailable,omitempty"`
}

func protocolCollection[T any](items []T) ProtocolCollection[T] {
	if items == nil {
		items = []T{}
	}
	return ProtocolCollection[T]{Items: items, Complete: true}
}
func (c *ProtocolCollection[T]) omit(i int) {
	c.Items = append(c.Items[:i:i], c.Items[i+1:]...)
	c.OmittedCount++
	c.Complete = false
}

// Readers return full account-scoped collections, before protocol truncation.
// Readers without Snapshot must already refer to one immutable account copy.
type ProtocolDayReader interface {
	ProtocolDay(context.Context, string) (ProtocolDay, error)
}
type ProtocolRecentReader interface {
	ProtocolRecent(context.Context) (ProtocolCollection[ProtocolRecent], error)
}
type ProtocolStapleReader interface {
	ProtocolStaples(context.Context) (ProtocolCollection[ProtocolStaple], error)
}
type ProtocolHistoryReader interface {
	ProtocolHistory(context.Context, time.Time) (ProtocolCollection[ProtocolHistoryLine], error)
}
type ProtocolPlanReader interface {
	ProtocolPlans(context.Context) (ProtocolCollection[ProtocolPlan], error)
}
type ProtocolGoalsReader interface {
	ProtocolGoals(context.Context, string) (ProtocolGoalsData, error)
}
type ProtocolTelegramReader interface {
	ProtocolTelegram(context.Context, time.Time) (ProtocolCollection[ProtocolTelegramTurn], error)
}

// ProtocolPendingTelegramReader reads accepted food jobs before journal creation.
// Return an account-scoped immutable copy, including running and retrying jobs.
// EntryID is a stable job identity until a journal entry exists.
// Supply message time, effective time, account-local date and caption or transcript.
// State preserves the job state; the context exposes its outcome as pending.
// Exclude work_done, terminal and non-food jobs. Do not filter by retry_at.
type ProtocolPendingTelegramReader interface {
	ProtocolPendingTelegram(context.Context, string) (ProtocolCollection[ProtocolTelegramTurn], error)
}

type ProtocolPhotoReader interface {
	ProtocolPhotoSet(context.Context, string) ([]string, error)
	ProtocolPhoto(context.Context, string) ([]byte, error)
}

type ProtocolReaders struct {
	Snapshot func(context.Context, ProtocolReaders) (ProtocolReaders, func(), error)
	Days     ProtocolDayReader
	Recent   ProtocolRecentReader
	Staples  ProtocolStapleReader
	History  ProtocolHistoryReader
	Plans    ProtocolPlanReader
	Goals    ProtocolGoalsReader
	Telegram ProtocolTelegramReader
	Photos   ProtocolPhotoReader
}

type ProtocolTurn struct {
	TurnID        string    `json:"turn_id"`
	ContextID     string    `json:"context_id"`
	StateRevision string    `json:"state_revision"`
	GoalsRevision string    `json:"goals_revision"`
	ReceivedAt    time.Time `json:"received_at"`
	EffectiveAt   time.Time `json:"effective_at"`
	TZ            string    `json:"tz"`
	Date          string    `json:"date"`
	Mode          string    `json:"mode"`
	Via           string    `json:"via"`
	Provider      string    `json:"provider"`
	Model         string    `json:"model"`
	Profile       string    `json:"profile"`
}
type ProtocolMessage struct {
	Text       string `json:"text"`
	Transcript string `json:"transcript"`
	Spoken     bool   `json:"spoken"`
}
type ProtocolAmount struct {
	PortionG  *float64 `json:"portion_g"`
	VolumeML  *float64 `json:"volume_ml"`
	UnitCount *float64 `json:"unit_count"`
}
type ProtocolItem struct {
	compactName, compactEntry *int
	SpreadItem
	ItemID        string                     `json:"item_id"`
	EntryID       string                     `json:"entry_id"`
	Version       string                     `json:"version"`
	RecordDate    string                     `json:"record_date"`
	EatenAt       time.Time                  `json:"eaten_at"`
	CreatedAt     time.Time                  `json:"created_at"`
	Name          string                     `json:"name"`
	Kind          string                     `json:"kind"`
	Effective     ProtocolAmount             `json:"effective"`
	Base          ProtocolAmount             `json:"base"`
	Nutrients     map[string]*float64        `json:"nutrients"`
	BaseNutrients map[string]*float64        `json:"base_nutrients"`
	Custom        map[string]*float64        `json:"custom"`
	BaseCustom    map[string]*float64        `json:"base_custom"`
	Levers        Levers                     `json:"levers"`
	Source        string                     `json:"source"`
	PhotoEntryID  string                     `json:"photo_entry_id"`
	PhotoIDs      []string                   `json:"photo_ids"`
	Changes       ProtocolCollection[string] `json:"changes"`
	Aliases       []string                   `json:"aliases"`
	// RowKey stays outside model JSON and is resolved only by code.
	RowKey string `json:"-"`
}
type ProtocolDay struct {
	Date string `json:"date"`
	ProtocolCollection[ProtocolItem]
	Totals  map[string]float64 `json:"totals"`
	Unknown map[string]int     `json:"unknown"`
}
type ProtocolRecent struct {
	Key          string       `json:"key"`
	Version      string       `json:"version"`
	SourceItemID string       `json:"source_item_id"`
	Item         ProtocolItem `json:"item"`
	LastUse      time.Time    `json:"last_use"`
}
type ProtocolStaple struct {
	Staple
	Custom map[string]*float64 `json:"custom"`
}
type ProtocolHistoryLine struct {
	EntryID   string    `json:"entry_id"`
	Role      string    `json:"role"`
	At        time.Time `json:"at"`
	Via       string    `json:"via"`
	Text      string    `json:"text"`
	Writes    string    `json:"writes"`
	Truncated bool      `json:"truncated"`
	Clinical  bool      `json:"-"`
}
type ProtocolPlan struct {
	ID              string           `json:"id"`
	Version         string           `json:"version"`
	CreatedAt       time.Time        `json:"created_at"`
	Label           string           `json:"label"`
	Items           []turnproto.Food `json:"items"`
	SourceMessage   string           `json:"source_message"`
	Consumable      bool             `json:"consumable"`
	Consumed        bool             `json:"consumed"`
	InactiveMetrics []goals.Metric   `json:"inactive_metrics"`
}
type ProtocolPlans struct {
	ProtocolCollection[ProtocolPlan]
	DefaultPlanID string `json:"default_plan_id,omitempty"`
}
type ProtocolGoalInput struct {
	Date           string             `json:"date"`
	WeightKg       *float64           `json:"weight_kg"`
	WorkoutKcal    float64            `json:"workout_kcal"`
	WorkoutMinutes float64            `json:"workout_minutes"`
	Intake         map[string]float64 `json:"intake"`
	WeekIntake     map[string]float64 `json:"week_intake"`
	Unknown        map[string]int     `json:"unknown"`
}

func (in ProtocolGoalInput) evaluate(doc goals.Doc) goals.Result {
	return goals.Evaluate(doc, goals.Input{Date: in.Date, WeightKg: in.WeightKg, WorkoutKcal: in.WorkoutKcal, WorkoutMinutes: in.WorkoutMinutes, Intake: in.Intake, WeekIntake: in.WeekIntake, Unknown: in.Unknown})
}

type ProtocolLegacyGoals struct {
	Date    string       `json:"date"`
	Macros  []MacroState `json:"macros"`
	Intake  []MacroState `json:"intake"`
	Budgets []Budget     `json:"budgets"`
	Levers  []LeverState `json:"levers"`
}
type ProtocolMetric struct {
	goals.Metric
	Active bool `json:"active"`
}

type ProtocolLeverSettings struct {
	Estimator     *EstimatorCfg `json:"estimator,omitempty"`
	CoffeeDefault *string       `json:"coffee_default_brew_method,omitempty"`
}

type ProtocolGoalsData struct {
	PhoneCalendar bool
	LeverSettings *ProtocolLeverSettings
	Ineligible    bool
	SafetyFacts   *goals.Facts
	Metrics       []ProtocolMetric
	Raw           []byte
	Revision      string
	Inputs        ProtocolCollection[ProtocolGoalInput]
	Legacy        *ProtocolLegacyGoals
}
type ProtocolGoals struct {
	LeverSettings *ProtocolLeverSettings                `json:"lever_settings,omitempty"`
	Metrics       []ProtocolMetric                      `json:"metrics"`
	Revision      string                                `json:"revision"`
	Document      *goals.Doc                            `json:"document"`
	Result        *goals.Result                         `json:"result"`
	Inputs        ProtocolCollection[ProtocolGoalInput] `json:"inputs"`
	Legacy        bool                                  `json:"legacy"`
	LegacyTargets *ProtocolLegacyGoals                  `json:"legacy_targets,omitempty"`
	RequiresSetup bool                                  `json:"requires_setup"`
}
type ProtocolSources struct {
	ProtocolCollection[string]
	Reason string `json:"reason"`
}
type ProtocolContext struct {
	PendingQuestion *ProtocolPendingQuestion                `json:"pending_question,omitempty"`
	Schema          string                                  `json:"schema"`
	Turn            ProtocolTurn                            `json:"turn"`
	Message         ProtocolMessage                         `json:"message"`
	Goals           ProtocolGoals                           `json:"goals"`
	Days            ProtocolCollection[ProtocolDay]         `json:"days"`
	Selectors       ProtocolCollection[ProtocolSelector]    `json:"selectors"`
	Recent          ProtocolCollection[ProtocolRecent]      `json:"recent"`
	Staples         ProtocolCollection[ProtocolStaple]      `json:"staples"`
	History         ProtocolCollection[ProtocolHistoryLine] `json:"history"`
	Plans           ProtocolPlans                           `json:"plans"`
	Duplicates      ProtocolDuplicates                      `json:"duplicates"`
	Sources         ProtocolSources                         `json:"sources"`
	Photos          ProtocolPhotos                          `json:"photos"`
	selectedRecent  map[string]bool
}
type ProtocolContextRequest struct {
	PendingQuestion     *ProtocolPendingQuestion
	Turn                ProtocolTurn
	Message             ProtocolMessage
	TrustedInstructions string
	// Ingress supplies the measured upload sizes and decoded audio duration.
	UploadBytes        int64
	AudioBytes         int64
	AudioDuration      time.Duration
	Dates              []string
	SelectedItemIDs    []string
	SelectedRecentKeys []string
	Selectors          []ProtocolSelectorQuery
	CurrentPhotos      []ProtocolCurrentPhoto
	SelectedPlanID     string
	PlanReference      bool
}
type ProtocolContextResult struct {
	Context ProtocolContext
	JSON    []byte
	Images  [][]byte
	// ItemKeys maps opaque context references back to legacy row keys.
	ItemKeys map[string]string
}

func protocolSize(v any, max int, block string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("protocol %s: %w", block, err)
	}
	if len(b) > max {
		return fmt.Errorf("protocol %s exceeds %d JSON bytes", block, max)
	}
	return nil
}
func protocolBound[T any](c *ProtocolCollection[T], count, bytes int, block string) error {
	for len(c.Items) > count {
		c.omit(0)
	}
	for protocolSize(*c, bytes, block) != nil && len(c.Items) > 0 {
		c.omit(0)
	}
	return protocolSize(*c, bytes, block)
}
func protocolHash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// BuildProtocolContext captures data and selects context deterministically.
// Service readers need the lifecycle guard before the caller takes stateMu.
func BuildProtocolContext(ctx context.Context, r ProtocolReaders, req ProtocolContextRequest) (ProtocolContextResult, error) {
	var out ProtocolContextResult
	if err := ctx.Err(); err != nil {
		return out, err
	}
	loc, err := protocolLoadLocation(req.Turn.TZ)
	if err != nil {
		return out, err
	}
	if req.Turn.ReceivedAt.IsZero() || req.Turn.EffectiveAt.IsZero() || req.Turn.TurnID == "" || req.Turn.ContextID == "" || req.Turn.StateRevision == "" || req.Turn.Provider == "" || req.Turn.Model == "" {
		return out, errors.New("protocol: missing turn identity or time")
	}
	if !protocolOneOf(req.Turn.Mode, "auto", "log", "question", "later") || !protocolOneOf(req.Turn.Via, "app", "web", "telegram") {
		return out, errors.New("protocol: invalid mode or via")
	}
	if req.Turn.Profile != "" && req.Turn.Profile != "minimum" {
		return out, errors.New("protocol: unsupported profile")
	}
	req.Turn.Profile = "minimum"
	date := accountDate(req.Turn.EffectiveAt, loc)
	if req.Turn.Date != "" && req.Turn.Date != date {
		return out, errors.New("protocol: date differs from effective timestamp")
	}
	req.Turn.Date = date
	if req.UploadBytes < 0 || req.UploadBytes > 24*1024*1024 || req.AudioBytes < 0 || req.AudioBytes > 10*1024*1024 || req.AudioDuration < 0 || req.AudioDuration > 120*time.Second {
		return out, errors.New("protocol: upload or audio limit exceeded")
	}
	uploadBytes := req.AudioBytes
	for _, p := range req.CurrentPhotos {
		uploadBytes += int64(len(p.Bytes))
	}
	if uploadBytes > 24*1024*1024 {
		return out, errors.New("protocol: combined uploads exceed 24 MiB")
	}
	if len(req.TrustedInstructions) > 12*1024 {
		return out, errors.New("protocol: trusted instructions exceed 12 KiB")
	}
	if !utf8.ValidString(req.Message.Text) || !utf8.ValidString(req.Message.Transcript) || utf8.RuneCountInString(req.Message.Text) > 2000 {
		return out, errors.New("protocol: message exceeds 2000 characters or is invalid UTF-8")
	}
	if utf8.RuneCountInString(req.Message.Transcript) > 12000 {
		return out, errors.New("protocol: shorten the transcript to 12000 characters")
	}
	if err = protocolSize(req.Turn, 2*1024, "turn"); err != nil {
		return out, err
	}
	if err = protocolSize(req.Message, 64*1024, "message"); err != nil {
		return out, err
	}
	if r.Days == nil || r.Goals == nil {
		return out, errors.New("protocol: days and goals readers are required")
	}
	ctx = context.WithValue(ctx, protocolLocationKey{}, loc)
	if r.Snapshot != nil {
		frozen, closeSnapshot, e := r.Snapshot(ctx, r)
		if e != nil {
			return out, e
		}
		defer closeSnapshot()
		r = frozen
	}
	c := ProtocolContext{PendingQuestion: req.PendingQuestion, Schema: ProtocolContextSchema, Turn: req.Turn, Message: req.Message, selectedRecent: map[string]bool{}}
	for _, key := range req.SelectedRecentKeys {
		c.selectedRecent[key] = true
	}
	gd, err := r.Goals.ProtocolGoals(ctx, date)
	if err != nil {
		return out, fmt.Errorf("protocol goals: %w", err)
	}
	c.Goals = ProtocolGoals{LeverSettings: gd.LeverSettings, Revision: gd.Revision, Inputs: gd.Inputs, Metrics: gd.Metrics}
	if len(gd.Raw) == 0 {
		c.Goals.RequiresSetup = true
		if gd.Legacy != nil {
			c.Goals.Legacy, c.Goals.LegacyTargets = true, gd.Legacy
		}
	} else {
		doc, e := goals.Decode(gd.Raw)
		if e != nil {
			return out, e
		}
		if issues, _ := goals.Validate(doc); len(issues) != 0 {
			return out, fmt.Errorf("protocol: invalid goals: %s", issues[0].Message)
		}
		if !gd.PhoneCalendar && doc.TZ != "" && doc.TZ != req.Turn.TZ {
			return out, errors.New("protocol: goals timezone differs from accepted turn")
		}
		doc.SafetyFacts = gd.SafetyFacts
		doc.Ineligible = gd.Ineligible
		c.Goals.Document = &doc
		expected := mondayOf(date)
		for _, in := range gd.Inputs.Items {
			if in.Date != expected {
				return out, errors.New("protocol: goals inputs must cover Monday through the request date in order")
			}
			expected = dateAdd(expected, 1)
		}
		if expected != dateAdd(date, 1) {
			return out, errors.New("protocol: missing weekly goals inputs")
		}
		found := false
		for _, in := range gd.Inputs.Items {
			if in.Date == date {
				result := in.evaluate(doc)
				c.Goals.Result = &result
				found = true
			}
		}
		if !found || !gd.Inputs.Complete || gd.Inputs.Unavailable || len(gd.Inputs.Items) > 7 {
			return out, errors.New("protocol: complete goals inputs required")
		}
	}
	if c.Goals.Revision == "" && (len(gd.Raw) > 0 || gd.Legacy != nil) {
		return out, errors.New("protocol: goals revision required")
	}
	if c.Turn.GoalsRevision != "" && c.Turn.GoalsRevision != gd.Revision {
		return out, errors.New("protocol: goals revision changed")
	}
	c.Turn.GoalsRevision = gd.Revision
	text := strings.TrimSpace(req.Message.Text + " " + req.Message.Transcript)
	requested := []string{}
	today := accountDate(req.Turn.ReceivedAt, loc)
	for i := 0; i < 7; i++ {
		requested = append(requested, dateAdd(today, -i))
	}
	c.Days = protocolCollection([]ProtocolDay{})
	allItems := []ProtocolItem{}
	allComplete := true
	out.ItemKeys = map[string]string{}
	for _, d := range requested {
		day := ProtocolDay{Date: d, ProtocolCollection: protocolCollection([]ProtocolItem{})}
		if _, e := time.Parse("2006-01-02", d); e != nil || d > today || d < dateAdd(today, -34) {
			day.Complete, day.Unavailable = false, true
		} else {
			day, err = r.Days.ProtocolDay(ctx, d)
			if err != nil {
				day = ProtocolDay{Date: d, ProtocolCollection: ProtocolCollection[ProtocolItem]{Items: []ProtocolItem{}, Unavailable: true}}
			}
		}
		day.Items = append([]ProtocolItem{}, day.Items...)
		if !day.Complete || day.Unavailable {
			allComplete = false
		}
		for j := range day.Items {
			it := &day.Items[j]
			if it.ItemID == "" || it.Version == "" || it.RecordDate != d {
				return out, errors.New("protocol: invalid item identity/version/date")
			}
			if strings.HasPrefix(it.ItemID, "v:") {
				it.RowKey = it.ItemID
				it.ItemID = "ref_" + protocolHash(it.RowKey)[:24]
			}
			if _, exists := out.ItemKeys[it.ItemID]; exists {
				return out, errors.New("protocol: duplicate item identity")
			}
			key := it.RowKey
			if key == "" {
				key = it.ItemID
			}
			out.ItemKeys[it.ItemID] = key
			for len(it.Changes.Items) > 4 {
				it.Changes.omit(0)
			}
		}
		allItems = append(allItems, day.Items...)
		sort.Slice(day.Items, func(i, j int) bool { return protocolItemLess(day.Items[i], day.Items[j]) })
		c.Days.Items = append(c.Days.Items, day)
	}
	queries := append([]ProtocolSelectorQuery{}, req.Selectors...)
	for _, id := range req.SelectedItemIDs {
		queries = append(queries, ProtocolSelectorQuery{ItemID: id})
	}
	c.Selectors, err = BuildProtocolSelectors(allItems, queries, allComplete, loc)
	if err != nil {
		return out, err
	}
	protected := map[string]bool{}
	for _, s := range c.Selectors.Items {
		for _, id := range s.CandidateItemIDs {
			protected[id] = true
		}
	}
	for i := range c.Days.Items {
		d := &c.Days.Items[i]
		for len(d.Items) > 60 {
			if !protocolDropDayItem(d, protected) {
				return out, errors.New("protocol: selected targets exceed day limit")
			}
		}
	}
	for protocolSize(c.Days, 96*1024, "days") != nil {
		dropped := false
		// Drop the oldest unselected item across all loaded dates.
		di := -1
		var oldest ProtocolItem
		for i, d := range c.Days.Items {
			for _, it := range d.Items {
				if !protected[it.ItemID] && (di < 0 || protocolItemLess(it, oldest)) {
					di = i
					oldest = it
				}
			}
		}
		if di >= 0 {
			dropped = protocolDropDayItem(&c.Days.Items[di], protected)
		}
		if !dropped {
			return out, errors.New("protocol: required days exceed 96 KiB")
		}
	}
	c.Recent = ProtocolCollection[ProtocolRecent]{Items: []ProtocolRecent{}, Unavailable: true}
	if r.Recent != nil {
		c.Recent, err = r.Recent.ProtocolRecent(ctx)
		if err != nil {
			return out, err
		}
	}
	c.Recent.Items = append([]ProtocolRecent{}, c.Recent.Items...)

	for i := range c.Recent.Items {
		recent := &c.Recent.Items[i]
		if strings.HasPrefix(recent.Item.ItemID, "v:") {
			recent.Item.RowKey = recent.Item.ItemID
			recent.Item.ItemID = "ref_" + protocolHash(recent.Item.RowKey)[:24]
		}
		if strings.HasPrefix(recent.SourceItemID, "v:") {
			key := recent.SourceItemID
			recent.SourceItemID = "ref_" + protocolHash(key)[:24]
			out.ItemKeys[recent.SourceItemID] = key
		}
		if recent.Item.RowKey != "" {
			out.ItemKeys[recent.Item.ItemID] = recent.Item.RowKey
		}
		if recent.Key == "" || recent.Version == "" || recent.SourceItemID == "" {
			return out, errors.New("protocol: unpinned recent source")
		}
	}
	for len(c.Recent.Items) > 20 || protocolSize(c.Recent, 24*1024, "recent") != nil {
		if !protocolDropRecent(&c) {
			return out, errors.New("protocol: selected recent sources exceed limits")
		}
	}
	c.Staples = ProtocolCollection[ProtocolStaple]{Items: []ProtocolStaple{}, Unavailable: true}
	if r.Staples != nil {
		c.Staples, err = r.Staples.ProtocolStaples(ctx)
		if err != nil {
			return out, err
		}
	}
	c.Staples.Items = append([]ProtocolStaple{}, c.Staples.Items...)
	sort.SliceStable(c.Staples.Items, func(i, j int) bool {
		a, b := c.Staples.Items[i], c.Staples.Items[j]
		return a.Key > b.Key
	})
	if err = protocolBound(&c.Staples, 40, 16*1024, "staples"); err != nil {
		return out, err
	}
	// Highest priority staples appear first after dropping the lowest priority.
	for i, j := 0, len(c.Staples.Items)-1; i < j; i, j = i+1, j-1 {
		c.Staples.Items[i], c.Staples.Items[j] = c.Staples.Items[j], c.Staples.Items[i]
	}
	c.History = ProtocolCollection[ProtocolHistoryLine]{Items: []ProtocolHistoryLine{}, Unavailable: true}
	if r.History != nil {
		c.History, err = r.History.ProtocolHistory(ctx, req.Turn.EffectiveAt)
		if err != nil {
			return out, err
		}
	}
	clinical := map[string]bool{}
	for _, l := range c.History.Items {
		if l.Clinical {
			clinical[l.EntryID] = true
		}
	}
	lines := []ProtocolHistoryLine{}
	for _, l := range c.History.Items {
		if l.EntryID == req.Turn.TurnID || l.Clinical || clinical[l.EntryID] {
			continue
		}
		writes := []rune(l.Writes)
		if len(writes) > 400 {
			l.Writes = string(writes[:400])
			l.Truncated = true
			writes = writes[:400]
		}
		rs := []rune(l.Text)
		remaining := 400
		if len(rs) > remaining {
			l.Text = string(rs[:remaining])
			l.Truncated = true
		}
		lines = append(lines, l)
	}
	c.History.Items = lines
	sort.SliceStable(c.History.Items, func(i, j int) bool {
		a, b := c.History.Items[i], c.History.Items[j]
		if !a.At.Equal(b.At) {
			return a.At.Before(b.At)
		}
		if a.EntryID != b.EntryID {
			return a.EntryID < b.EntryID
		}
		return a.Role > b.Role
	})
	entries := map[string]bool{}
	for i := len(c.History.Items) - 1; i >= 0; i-- {
		line := c.History.Items[i]
		if !entries[line.EntryID] && len(entries) >= 3 {
			c.History.omit(i)
		} else {
			entries[line.EntryID] = true
		}
	}
	if err = protocolBound(&c.History, 6, 16*1024, "history"); err != nil {
		return out, err
	}
	c.Plans, err = protocolBuildPlans(ctx, r.Plans, req.SelectedPlanID, req.PlanReference)
	if err != nil {
		return out, err
	}
	telegram := ProtocolCollection[ProtocolTelegramTurn]{Items: []ProtocolTelegramTurn{}, Unavailable: true}
	if r.Telegram != nil {
		telegram, err = r.Telegram.ProtocolTelegram(ctx, req.Turn.EffectiveAt)
		if err != nil {
			return out, err
		}
	}
	duplicateText := text
	if len(req.CurrentPhotos) > 0 {
		duplicateText = ""
	}
	c.Duplicates, err = BuildProtocolDuplicates(allItems, telegram, duplicateText, c.Turn, allComplete)
	if err != nil {
		return out, err
	}
	c.Sources = ProtocolSources{ProtocolCollection: ProtocolCollection[string]{Items: []string{}, Unavailable: true}, Reason: "No configured source loaded"}
	c.Photos, out.Images, err = BuildProtocolPhotos(ctx, r.Photos, req.CurrentPhotos, allItems, c.Selectors, text)
	if err != nil {
		return out, err
	}
	if err = protocolFitContext(&c); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	out.Context = c
	c.Goals.Document = protocolGoalContextDoc(c.Goals.Document)
	out.JSON, err = json.Marshal(c)
	return out, err
}

func protocolOneOf(s string, choices ...string) bool { return protocolContains(choices, s) }
func protocolContains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func protocolItemLess(a, b ProtocolItem) bool {
	if !a.EatenAt.Equal(b.EatenAt) {
		return a.EatenAt.Before(b.EatenAt)
	}
	return a.ItemID < b.ItemID
}
func protocolDropDayItem(d *ProtocolDay, protected map[string]bool) bool {
	for i, it := range d.Items {
		if !protected[it.ItemID] {
			d.omit(i)
			return true
		}
	}
	return false
}

func protocolDropRecent(c *ProtocolContext) bool {
	for i, item := range c.Recent.Items {
		if !c.selectedRecent[item.Key] {
			c.Recent.omit(i)
			return true
		}
	}
	return false
}

func protocolFitContext(c *ProtocolContext) error {
	for _, b := range []struct {
		name string
		v    any
		max  int
	}{{"turn", c.Turn, 2 * 1024}, {"message", c.Message, 64 * 1024}, {"goals", c.Goals, 80 * 1024}, {"days", c.Days, 96 * 1024}, {"selectors", c.Selectors, 16 * 1024}, {"recent", c.Recent, 24 * 1024}, {"staples", c.Staples, 16 * 1024}, {"history", c.History, 16 * 1024}, {"plans", c.Plans, 24 * 1024}, {"duplicates", c.Duplicates, 24 * 1024}, {"sources", c.Sources, 16 * 1024}, {"photos", c.Photos, 4 * 1024}} {
		if err := protocolSize(b.v, b.max, b.name); err != nil {
			return err
		}
	}
	for protocolSize(c, 256*1024, "context") != nil {
		if len(c.History.Items) > 0 {
			c.History.omit(0)
			continue
		}
		if protocolDropRecent(c) {
			continue
		}
		// The minimum profile has no optional evidence excerpts.
		return errors.New("protocol: required context exceeds 256 KiB")
	}
	return nil
}

func protocolBuildPlans(ctx context.Context, r ProtocolPlanReader, selected string, reference bool) (ProtocolPlans, error) {
	out := ProtocolPlans{ProtocolCollection: ProtocolCollection[ProtocolPlan]{Items: []ProtocolPlan{}, Unavailable: true}}
	if r == nil {
		return out, nil
	}
	all, err := r.ProtocolPlans(ctx)
	if err != nil {
		return out, err
	}
	out.ProtocolCollection = all
	out.Items = []ProtocolPlan{}
	eligible := []string{}
	for _, p := range all.Items {
		if p.Consumed {
			continue
		}
		if p.ID == "" || p.Version == "" {
			return out, errors.New("protocol: unpinned plan")
		}
		out.Items = append(out.Items, p)
		if p.Consumable {
			eligible = append(eligible, p.ID)
		}
	}
	if all.Complete && !all.Unavailable && reference {
		if selected != "" && protocolContains(eligible, selected) {
			out.DefaultPlanID = selected
		} else if selected == "" && len(eligible) == 1 {
			out.DefaultPlanID = eligible[0]
		}
	}
	sort.Slice(out.Items, func(i, j int) bool {
		a, b := out.Items[i], out.Items[j]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	for len(out.Items) > 3 || protocolSize(out, 24*1024, "plans") != nil {
		drop := -1
		for i, p := range out.Items {
			if p.ID != selected && p.ID != out.DefaultPlanID {
				drop = i
				break
			}
		}
		if drop < 0 {
			return out, errors.New("protocol: selected plan exceeds limit")
		}
		out.omit(drop)
	}
	return out, nil
}

// ProtocolServiceReader reads account data without refreshing caches or persisting projections.
// Readers captures a private database copy before building any context block.
type ProtocolServiceReader struct {
	Service         *Service
	Plans           ProtocolPlanReader
	PendingTelegram ProtocolPendingTelegramReader
	frozen          bool
	pendingTelegram *ProtocolCollection[ProtocolTelegramTurn]
}

func (r *ProtocolServiceReader) Readers() ProtocolReaders {
	out := ProtocolReaders{Days: r, Recent: r, Staples: r, History: r, Plans: r, Goals: r, Telegram: r, Photos: r}
	if !r.frozen {
		out.Snapshot = r.protocolSnapshot
	}
	return out
}

// ProtocolPlans delegates store-owned frozen values and retained definitions.
func (r *ProtocolServiceReader) ProtocolPlans(ctx context.Context) (ProtocolCollection[ProtocolPlan], error) {
	if r.Plans != nil {
		return r.Plans.ProtocolPlans(ctx)
	}
	return ProtocolCollection[ProtocolPlan]{Items: []ProtocolPlan{}, Unavailable: true}, nil
}

func (r *ProtocolServiceReader) protocolRows(ctx context.Context, date string) ([]Value, error) {
	s := r.Service
	var rows []Value
	var err error
	if s.local != nil {
		rows, err = s.local.ByDate(ctx, date)
	} else {
		s.mu.Lock()
		id := s.ids.Food
		s.mu.Unlock()
		var vals []Value
		vals, err = s.o.Vars.ByDate(ctx, date)
		for _, v := range vals {
			if v.VariableID == id {
				rows = append(rows, v)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if s.local != nil {
		filtered := []Value{}
		for _, v := range rows {
			if v.VariableID == s.local.food {
				filtered = append(filtered, v)
			}
		}
		rows = filtered
	}
	return rows, nil
}

func (r *ProtocolServiceReader) ProtocolDay(ctx context.Context, date string) (ProtocolDay, error) {
	s := r.Service
	rows, err := r.protocolRows(ctx, date)
	if err != nil {
		return ProtocolDay{}, err
	}
	// Reuse the legacy reducer on a private cache so reads cannot publish state.
	cache := newCache(nil, VarIDs{}, s.journal, s.o.Now)
	cache.days[date] = &dayCache{rows: rows, ok: true}
	for _, row := range rows {
		source, _ := row.Data["moved_from_date"].(string)
		if source == "" || source == date || cache.days[source] != nil {
			continue
		}
		sourceRows, e := r.protocolRows(ctx, source)
		if e != nil {
			return ProtocolDay{}, e
		}
		cache.days[source] = &dayCache{rows: sourceRows, ok: true}
	}
	rows, _, _ = cache.Rows(date)
	view := &Service{serviceState: &serviceState{cache: cache, journal: s.journal, photos: s.photos, recal: s.recal, o: s.o}}
	loc := time.UTC
	if s.o.Consumer && s.o.AccountID != "" {
		var err error
		loc, err = s.accountLocation(ctx)
		if err != nil {
			return ProtocolDay{}, err
		}
	}
	day := ProtocolDay{Date: date, ProtocolCollection: protocolCollection([]ProtocolItem{}), Totals: map[string]float64{}, Unknown: map[string]int{}}
	for _, d := range view.dayItems(date) {
		g := itemGroup(rows, d.RowKey)
		if g == nil {
			continue
		}
		bm, bp, bv := groupBase(g)
		it := ProtocolItem{SpreadItem: d.SpreadItem, ItemID: d.RowKey, RowKey: d.RowKey, RecordDate: date, EatenAt: d.EatenAt, CreatedAt: g.orig.CreatedAt, Name: d.Item, Kind: d.Kind, Effective: ProtocolAmount{PortionG: d.PortionG, VolumeML: d.VolumeML, UnitCount: d.UnitCount}, Base: ProtocolAmount{PortionG: bp, VolumeML: bv, UnitCount: spreadItemFromGroup(g).UnitCount}, Nutrients: protocolNutrients(d.Macros), BaseNutrients: protocolNutrients(bm), Custom: map[string]*float64{}, BaseCustom: map[string]*float64{}, Levers: d.Levers, Source: d.Source, PhotoIDs: []string{}, Aliases: []string{}}
		metrics, baseMetrics := itemMetricsForGroup(g), protocolBaseItemMetrics(g)
		it.Nutrients["sugar_g"], it.BaseNutrients["sugar_g"] = metrics.SugarG, baseMetrics.SugarG
		for id, value := range metrics.Custom {
			it.Custom[id] = value
		}
		for id, value := range baseMetrics.Custom {
			it.BaseCustom[id] = value
		}
		if d.EntryID != nil {
			it.EntryID = *d.EntryID
		}
		if e, ok := s.journal.Entry(it.EntryID); ok {
			it.CreatedAt = e.CreatedAt
		}
		if refs, ok := g.orig.Data["photo_ref"].(string); ok && refs != "" {
			it.PhotoIDs = strings.Split(refs, ",")
			it.PhotoEntryID = r.protocolPhotoOwner(it.PhotoIDs)
		}
		if strings.HasPrefix(it.ItemID, "v:") {
			it.ItemID = "ref_" + protocolHash(it.RowKey)[:24]
		}
		// Feed the existing formatter one change at a time to avoid its old cap.
		changes := []string{}
		for _, row := range g.rows {
			part := *g
			part.rows = []Value{row}
			changes = append(changes, itemChanges(&part, loc)...)
		}
		it.Changes = protocolCollection(changes)
		if d.Unit != nil {
			if bp != nil && d.Unit.G != nil && *d.Unit.G > 0 {
				n := *bp / *d.Unit.G
				it.Base.UnitCount = &n
			} else if bv != nil && d.Unit.ML != nil && *d.Unit.ML > 0 {
				n := *bv / *d.Unit.ML
				it.Base.UnitCount = &n
			}
		}
		ji, _ := s.journal.Item(d.RowKey)
		s.mu.Lock()
		for _, st := range s.staples {
			if ji.StapleKey == st.Key || normName(d.Item) == normName(st.Key) || protocolAlias(st.Aliases, d.Item) {
				it.Aliases = append(it.Aliases, st.Aliases...)
			}
		}
		s.mu.Unlock()
		hash, _ := hex.DecodeString(protocolHash(g.rows))
		it.Version = "v" + base64.RawURLEncoding.EncodeToString(hash[:12])
		day.Items = append(day.Items, it)
	}
	totals := totalsFromRows(rows)
	for _, k := range AllKeys {
		key := k
		if key == "volume_ml" {
			key = "water_ml"
		}
		day.Totals[key] = float64(totals.Sum[k]) / 10
	}
	metricIDs := itemMetricIDs(rows)
	if s.o.Consumer && s.local != nil {
		definitions, err := s.local.db.ListMetricDefinitions(ctx)
		if err != nil {
			return ProtocolDay{}, err
		}
		for _, definition := range definitions {
			if !protocolContains(metricIDs, definition.ID) {
				metricIDs = append(metricIDs, definition.ID)
			}
		}
	}
	metrics := itemMetricTotals(rows, metricIDs...)
	for id, total := range metrics {
		day.Totals[id] = total.Consumed
	}
	day.Unknown = accountUnknown(totals, metrics)
	return day, nil
}

// protocolBaseItemMetrics excludes proportional corrections from the revision base.
func protocolBaseItemMetrics(g *group) ItemMetrics {
	base := *g
	base.rows = nil
	for _, row := range g.rows {
		reason, _ := row.Data["reason"].(string)
		if !isCorrection(row) || reason == "revise" || reason == "recalibrate" || reason == revertKind {
			base.rows = append(base.rows, row)
		}
	}
	return itemMetricsForGroup(&base)
}

func protocolAlias(aliases []string, name string) bool {
	for _, a := range aliases {
		if normName(a) == normName(name) {
			return true
		}
	}
	return false
}
func protocolNutrients(m Macros) map[string]*float64 {
	out := map[string]*float64{}
	for _, k := range AllKeys {
		out[k] = m.Get(k).ptr()
	}
	out["sugar_g"] = nil
	return out
}
func (r *ProtocolServiceReader) ProtocolRecent(ctx context.Context) (ProtocolCollection[ProtocolRecent], error) {
	byKey := map[string]ProtocolRecent{}
	uses := []ButtonUse{}
	loc := time.UTC
	if accepted, ok := ctx.Value(protocolLocationKey{}).(*time.Location); ok {
		loc = accepted
	}
	if r.Service.o.Consumer && r.Service.o.AccountID != "" {
		if _, ok := ctx.Value(protocolLocationKey{}).(*time.Location); !ok {
			var err error
			loc, err = r.Service.accountLocation(ctx)
			if err != nil {
				return ProtocolCollection[ProtocolRecent]{}, err
			}
		}
	} else if r.Service.o.Consumer {
		_, doc, err := consumerGoals(ctx, r.Service.local.db)
		if err != nil {
			return ProtocolCollection[ProtocolRecent]{}, err
		}
		if doc != nil && doc.TZ != "" {
			loc, err = protocolLoadLocation(doc.TZ)
			if err != nil {
				return ProtocolCollection[ProtocolRecent]{}, err
			}
		}
	} else {
		targets, err := r.protocolTargets()
		if err != nil {
			return ProtocolCollection[ProtocolRecent]{}, err
		}
		loc = targets.loc
	}
	today := accountDate(r.Service.o.Now(), loc)
	prefs := []ButtonPreference{}
	dates := []string{}
	if r.Service.o.Consumer {
		stored, err := r.Service.local.db.LoggedUses(ctx, dateAdd(today, -400))
		if err != nil {
			return ProtocolCollection[ProtocolRecent]{}, err
		}
		for _, it := range stored {
			uses = append(uses, ButtonUse{Key: it.Key, Item: it.Name, Kind: it.Kind, PortionG: it.PortionG, VolumeML: it.VolumeML, At: it.EatenAt})
		}
		storedPrefs, err := r.Service.local.db.ListButtons(ctx)
		if err != nil {
			return ProtocolCollection[ProtocolRecent]{}, err
		}
		for _, p := range storedPrefs {
			prefs = append(prefs, ButtonPreference{Key: p.Key, PinRank: p.PinRank, Hidden: p.Hidden, Label: p.Label, Scale: p.Scale})
		}
		wanted := map[string]bool{}
		for _, b := range RankButtons(uses, prefs, r.Service.o.Now(), 20) {
			wanted[b.Key] = true
		}
		seen := map[string]bool{}
		for _, it := range stored {
			if wanted[it.Key] && !seen[it.Key] {
				dates = append(dates, it.RecordDate)
				seen[it.Key] = true
			}
		}
	} else {
		for i := 0; i < recentDays; i++ {
			dates = append(dates, dateAdd(today, -i))
		}
	}
	readDates := map[string]bool{}
	for _, date := range dates {
		if readDates[date] {
			continue
		}
		readDates[date] = true
		d, err := r.ProtocolDay(ctx, date)
		if err != nil {
			return ProtocolCollection[ProtocolRecent]{}, err
		}
		for _, it := range d.Items {
			key := recentKey(it.Kind, it.Name, it.Effective.PortionG, it.Effective.VolumeML)
			if !r.Service.o.Consumer {
				uses = append(uses, ButtonUse{Key: key, Item: it.Name, Kind: it.Kind, PortionG: it.Effective.PortionG, VolumeML: it.Effective.VolumeML, At: it.EatenAt})
			}
			old, ok := byKey[key]
			if !ok || protocolItemLess(old.Item, it) {
				byKey[key] = ProtocolRecent{Key: it.ItemID, Version: it.Version, SourceItemID: it.ItemID, Item: it, LastUse: it.EatenAt}
			}
		}
	}
	out := []ProtocolRecent{}
	for _, ranked := range RankButtons(uses, prefs, r.Service.o.Now(), 20) {
		if v, ok := byKey[ranked.Key]; ok {
			out = append(out, v)
		}
	}
	return protocolCollection(out), nil
}
func (r *ProtocolServiceReader) ProtocolStaples(context.Context) (ProtocolCollection[ProtocolStaple], error) {
	r.Service.mu.Lock()
	defer r.Service.mu.Unlock()
	out := []ProtocolStaple{}
	for _, s := range r.Service.staples {
		out = append(out, ProtocolStaple{Staple: s, Custom: map[string]*float64{}})
	}
	return protocolCollection(out), nil
}

// protocolTargets avoids loadTargets, whose reload schedules background work.
func (r *ProtocolServiceReader) protocolTargets() (*Targets, error) {
	if r.frozen && r.Service.targets != nil {
		return r.Service.targets, nil
	}
	path := r.Service.o.TargetsFile
	if path == "" {
		path = filepath.Join(r.Service.o.StateDir, "no-targets-file")
	}
	targets, _, err := LoadTargets(expandHome(path))
	if err == nil && targets.V2 != nil && r.Service.calib != nil {
		err = r.Service.calib.checkAdoption(targets.V2.Energy.Maintenance)
	}
	return targets, err
}

func (r *ProtocolServiceReader) protocolLegacySnapshot(date string) (Snapshot, error) {
	s := r.Service
	targets, err := r.protocolTargets()
	if err != nil {
		return Snapshot{}, err
	}
	// Freeze targets on a private view so snapshot evaluation cannot reload them.
	frozen := *targets
	frozen.isDefaults = true
	options := s.o
	options.TargetsFile = ""
	s.varMu.Lock()
	vars := append([]VarInfo{}, s.varList...)
	s.varMu.Unlock()
	view := &Service{serviceState: &serviceState{o: options, targets: &frozen, targetsSeen: true, cache: s.cache,
		journal: s.journal, strava: newStravaIndex(s.o.StravaDir), steps: s.steps, calib: s.calib, records: s.records, varList: vars}}
	return view.snapshotFor(date)
}

func (r *ProtocolServiceReader) ProtocolGoals(ctx context.Context, date string) (ProtocolGoalsData, error) {
	s := r.Service
	out := ProtocolGoalsData{PhoneCalendar: s.o.Consumer && s.o.AccountID != "", Inputs: protocolCollection([]ProtocolGoalInput{})}
	if targets, err := r.protocolTargets(); err == nil && targets != nil && targets.V2 != nil {
		cfg := targets.V2.Levers
		if cfg.Estimator != nil || cfg.CoffeeDefaultBrew != nil {
			out.LeverSettings = &ProtocolLeverSettings{Estimator: cfg.Estimator, CoffeeDefault: cfg.CoffeeDefaultBrew}
		}
	}
	if !s.o.Consumer {
		s.stateMu.RLock()
		snap, err := r.protocolLegacySnapshot(date)
		s.stateMu.RUnlock()
		if err != nil {
			return out, err
		}
		out.Legacy = &ProtocolLegacyGoals{Date: date, Macros: snap.Macros, Intake: snap.Intake, Budgets: snap.Budgets, Levers: snap.Levers}
		out.Revision = "legacy_" + protocolHash(out.Legacy)
		return out, nil
	}
	if s.local == nil {
		return out, errors.New("protocol: consumer goals require the account store")
	}
	raw, doc, err := consumerGoals(ctx, s.local.db)
	if err != nil {
		return out, err
	}
	out.Raw = []byte(raw)
	if doc != nil {
		out.SafetyFacts = doc.SafetyFacts
		out.Ineligible = doc.Ineligible
	}
	if rev := consumerRevision(raw); rev != nil {
		out.Revision = *rev
	}
	definitions, err := s.local.db.ListMetricDefinitions(ctx)
	if err != nil {
		return out, err
	}
	active := map[string]goals.Metric{}
	if doc != nil {
		for _, m := range doc.Metrics {
			active[m.ID] = m
		}
	}
	out.Metrics = []ProtocolMetric{}
	for _, m := range definitions {
		metric := ProtocolMetric{Metric: goals.Metric{ID: m.ID, Label: protocolMetricWords(m.ID), Unit: m.Unit, Describe: m.Describe}}
		if a, ok := active[m.ID]; ok {
			if a.Unit != m.Unit || a.Describe != m.Describe {
				return out, errors.New("protocol: goals differ from retained metric meaning")
			}
			metric.Label, metric.Active = a.Label, true
			delete(active, m.ID)
		}
		out.Metrics = append(out.Metrics, metric)
	}
	if len(active) != 0 {
		return out, errors.New("protocol: goals metric missing from registry")
	}
	if doc == nil {
		return out, nil
	}
	sums := map[string]float64{}
	for d := mondayOf(date); d <= date; d = dateAdd(d, 1) {
		var weight *float64
		w, err := s.local.db.NewestWeight(ctx, d)
		if err == nil {
			weight = &w.Kg
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		day, e := r.ProtocolDay(ctx, d)
		if e != nil {
			return out, e
		}
		for _, metric := range doc.Metrics {
			if _, present := day.Unknown[metric.ID]; !present {
				day.Unknown[metric.ID] = len(day.Items)
			}
		}
		for k, v := range day.Totals {
			sums[k] += v
		}
		week := map[string]float64{}
		for k, v := range sums {
			week[k] = v
		}
		workouts, e := s.local.db.WorkoutsOfDate(ctx, d)
		if e != nil {
			return out, e
		}
		out.Inputs.Items = append(out.Inputs.Items, ProtocolGoalInput{Date: d, WeightKg: weight, WorkoutKcal: workouts.Kcal, WorkoutMinutes: float64(workouts.Minutes), Intake: day.Totals, WeekIntake: week, Unknown: day.Unknown})
	}
	return out, nil
}

func (r *ProtocolServiceReader) ProtocolHistory(ctx context.Context, at time.Time) (ProtocolCollection[ProtocolHistoryLine], error) {
	if err := ctx.Err(); err != nil {
		return ProtocolCollection[ProtocolHistoryLine]{}, err
	}
	s := r.Service
	s.feed.mu.Lock()
	feed := append([]FeedItem{}, s.feed.items...)
	s.feed.mu.Unlock()
	out := []ProtocolHistoryLine{}
	for _, f := range feed {
		if f.At.After(at) {
			continue
		}
		line := ProtocolHistoryLine{Role: f.Role, At: f.At, Via: f.Via}
		if line.Via == "" {
			line.Via = "app"
		}
		if f.EntryID != nil {
			line.EntryID = *f.EntryID
			if e, ok := s.journal.Entry(line.EntryID); ok {
				line.Clinical = e.Clinical
				if e.Via != "" {
					line.Via = e.Via
				}
				if f.Role != "user" {
					line.Writes = protocolWriteSummary(s, e)
				}
			}
		}
		if f.Text != nil {
			line.Text = *f.Text
		} else {
			for _, b := range f.Blocks {
				if b.Type == "text" {
					if line.Text != "" {
						line.Text += " "
					}
					line.Text += b.Text
				}
			}
		}
		out = append(out, line)
	}
	return protocolCollection(out), nil
}

// protocolSnapshot replays all SQL projections from one online database copy.
func (r *ProtocolServiceReader) protocolSnapshot(ctx context.Context, requested ProtocolReaders) (ProtocolReaders, func(), error) {
	s := r.Service
	if err := s.accountWriterGuard(); err != nil {
		return ProtocolReaders{}, nil, err
	}
	// Read jobs before copying entries so a completing job cannot fall between reads.
	pending, err := r.protocolPendingTelegram(ctx)
	if err != nil {
		return ProtocolReaders{}, nil, err
	}
	if s.local == nil {
		return ProtocolReaders{}, nil, errors.New("protocol: a consistent context requires the local account store")
	}
	dir, err := os.MkdirTemp(s.o.StateDir, "protocol-snapshot-")
	if err != nil {
		return ProtocolReaders{}, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	// Keep configuration and photo ownership stable while SQL is copied.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.varMu.Lock()
	defer s.varMu.Unlock()
	s.photos.mu.Lock()
	defer s.photos.mu.Unlock()
	// The read-only source avoids recording a backup on the live account.
	source, err := sqlstore.OpenReadOnly(s.o.StorePath)
	if err != nil {
		cleanup()
		return ProtocolReaders{}, nil, err
	}
	err = source.Backup(ctx, filepath.Join(dir, "store.sqlite"))
	err = errors.Join(err, source.Close())
	if err != nil {
		cleanup()
		return ProtocolReaders{}, nil, err
	}
	options := []sqlstore.OpenOption{}
	if s.o.Consumer || r.Plans != nil {
		options = append(options, sqlstore.WithConsumerSchema())
	}
	db, err := sqlstore.Open(filepath.Join(dir, "store.sqlite"), options...)
	if err != nil {
		cleanup()
		return ProtocolReaders{}, nil, err
	}
	closeSnapshot := func() { _ = db.Close(); cleanup() }
	fail := func(err error) (ProtocolReaders, func(), error) { closeSnapshot(); return ProtocolReaders{}, nil, err }
	view := &Service{serviceState: &serviceState{o: s.o, journal: newJournalState(), feed: &Feed{}, recal: s.recal,
		photos: s.photos, steps: s.steps, calib: s.calib, records: s.records, strava: s.strava}}
	now := s.o.Now()
	view.o.Now = func() time.Time { return now }
	view.local = &localStore{db: db, food: s.local.food}
	view.photos = &photoStore{dir: filepath.Join(dir, "photos"), meta: map[string]photoMeta{}, now: view.o.Now}
	if err = os.Mkdir(view.photos.dir, 0700); err != nil {
		return fail(err)
	}
	for id, meta := range s.photos.meta {
		if now.Sub(meta.At) > 30*24*time.Hour {
			continue
		}
		file := filepath.Base(meta.File)
		// Stored photo files are immutable. A link survives retention cleanup.
		err = os.Link(filepath.Join(s.photos.dir, file), filepath.Join(view.photos.dir, file))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fail(err)
		}
		view.photos.meta[id] = meta
	}
	view.cache = newCache(view.local, s.ids, view.journal, view.o.Now)
	for _, stream := range []string{"journal", "feed"} {
		events, e := db.LocalEvents(ctx, stream)
		if e != nil {
			return fail(e)
		}
		for _, raw := range events {
			if stream == "journal" {
				var record journalRec
				if e = json.Unmarshal(raw, &record); e != nil {
					return fail(e)
				}
				view.journal.apply(record)
			} else {
				var item FeedItem
				if e = json.Unmarshal(raw, &item); e != nil {
					return fail(e)
				}
				view.feed.items = append(view.feed.items, item)
			}
		}
	}
	view.staples, err = protocolCopy(s.staples)
	if err != nil {
		return fail(err)
	}
	view.varList, err = protocolCopy(s.varList)
	if err != nil {
		return fail(err)
	}
	if !s.o.Consumer {
		view.targets, err = r.protocolTargets()
		if err != nil {
			return fail(err)
		}
		if err = view.cache.refreshLocalLocked(ctx, accountDate(now, view.targets.loc)); err != nil {
			return fail(err)
		}
	}
	frozen := &ProtocolServiceReader{Service: view, frozen: true, pendingTelegram: &pending}
	if r.Plans != nil {
		switch r.Plans.(type) {
		case ProtocolPlanStore, *ProtocolPlanStore:
			frozen.Plans = ProtocolPlanStore{Store: db}
		default:
			return fail(errors.New("protocol: plan reader cannot join the account snapshot"))
		}
	}
	readers := frozen.Readers()
	// Explicit reader overrides must already be immutable, like standalone readers.
	if requested.Days != r {
		readers.Days = requested.Days
	}
	if requested.Recent != r {
		readers.Recent = requested.Recent
	}
	if requested.Staples != r {
		readers.Staples = requested.Staples
	}
	if requested.History != r {
		readers.History = requested.History
	}
	if requested.Plans != r {
		readers.Plans = requested.Plans
	}
	if requested.Telegram != r {
		readers.Telegram = requested.Telegram
	}
	if requested.Photos != r {
		readers.Photos = requested.Photos
	}
	switch requested.Goals.(type) {
	case *ProtocolServiceReader, protocolLockedGoals:
	default:
		readers.Goals = requested.Goals
	}
	return readers, closeSnapshot, nil
}

func protocolCopy[T any](value T) (T, error) {
	var out T
	raw, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}
