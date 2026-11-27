package fuel

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
)

// accountLocation gives an explicit goals zone precedence over legacy targets.
func accountLocation(doc *goals.Doc, fallback *time.Location) (*time.Location, error) {
	if doc != nil && doc.TZ != "" {
		return time.LoadLocation(doc.TZ)
	}
	if fallback == nil {
		fallback = time.UTC
	}
	return fallback, nil
}

func accountDate(at time.Time, loc *time.Location) string {
	return at.In(loc).Format("2006-01-02")
}

// accountCalendarTargets returns a fresh targets value for this calendar.
func (s *Service) accountCalendarTargets(ctx context.Context, localTime string) (*Targets, error) {
	t := accountTargets()
	loc, err := s.protocolRequestLocation(ctx, localTime)
	if err != nil {
		return nil, err
	}
	t.loc, t.TZ = loc, loc.String()
	return t, nil
}

// requestTargets resolves a calendar without admitting or persisting the request.
func (s *Service) requestTargets(ctx context.Context, localTime string) (*Targets, error) {
	if !s.o.Consumer || s.o.AccountID == "" {
		t, err := s.loadTargets()
		if err != nil {
			return nil, errf(503, "targets_invalid", false, "targets invalid")
		}
		return t, nil
	}
	return s.accountCalendarTargets(ctx, localTime)
}

// accountLocation is shared by ingress, default dates and date validation.
func (s *Service) accountLocation(ctx context.Context) (*time.Location, error) {
	if s.o.Consumer && s.o.AccountID != "" {
		if loc, ok := ctx.Value(protocolLocationKey{}).(*time.Location); ok {
			if s.calendar != nil && s.calendar.cached() == nil {
				return s.calendar.location(ctx, nil, "", loc)
			}
			return loc, nil
		}
		return s.protocolRequestLocation(ctx, "")
	}
	t, err := s.loadTargets()
	if err != nil {
		return nil, err
	}
	var fallback *time.Location
	if t != nil {
		fallback = t.loc
	}
	var doc *goals.Doc
	if s.o.Consumer && s.local != nil {
		_, doc, err = consumerGoalsDocument(ctx, s.local.db)
		if err != nil {
			return nil, err
		}
	}
	return accountLocation(doc, fallback)
}

func (s *Service) accountToday(ctx context.Context) (string, error) {
	loc, err := s.accountLocation(ctx)
	if err != nil {
		return "", err
	}
	return accountDate(s.o.Now(), loc), nil
}

// protocolLoadLocation accepts IANA zones and request offsets without DST rules.
func protocolLoadLocation(name string) (*time.Location, error) {
	if len(name) == 9 && strings.HasPrefix(name, "UTC") {
		t, err := time.Parse("-07:00", name[3:])
		if err != nil {
			return nil, err
		}
		_, offset := t.Zone()
		return time.FixedZone(name, offset), nil
	}
	return time.LoadLocation(name)
}
func protocolOffsetZone(offset int) *time.Location {
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	name := fmt.Sprintf("UTC%s%02d:%02d", sign, offset/3600, offset%3600/60)
	seconds := offset
	if sign == "-" {
		seconds = -seconds
	}
	return time.FixedZone(name, seconds)
}
func (s *Service) protocolRequestLocation(ctx context.Context, localTime string) (*time.Location, error) {
	var admitted *time.Location
	if s.o.Consumer && s.o.AccountID != "" {
		_, telegram := TelegramPrincipalFromContext(ctx)
		if localTime == "" || telegram {
			admitted, _ = ctx.Value(protocolLocationKey{}).(*time.Location)
		}
	}
	if s.o.AccountID == "" {
		return s.accountLocation(ctx)
	}
	if !s.o.Consumer {
		fallback, err := protocolCalendarFallback(ctx, s.local.db)
		if err != nil {
			return nil, err
		}
		if localTime != "" {
			fallback, err = consumerCalendarLocation(ctx, s.local.db, nil, localTime)
			if err != nil {
				return nil, err
			}
		}
		doc, _, err := s.consumerGoals(ctx)
		if err != nil {
			return nil, err
		}
		return accountLocation(doc, fallback)
	}
	if admitted != nil && s.calendar == nil {
		return admitted, nil
	}
	if s.local == nil {
		if s.calendar != nil && s.calendar.cached() != nil {
			return s.calendar.location(ctx, nil, localTime, admitted)
		}
		return nil, fmt.Errorf("consumer store unavailable")
	}
	// Calendar reads must also work while a transaction holds the writer.
	var db consumerMetaReader = s.local.db
	if s.local.calendar != nil {
		db = s.local.calendar
	}
	if s.calendar != nil {
		return s.calendar.location(ctx, db, localTime, admitted)
	}
	if admitted != nil {
		return admitted, nil
	}
	return resolveAccountCalendar(ctx, db, localTime)
}

// resolveAccountCalendar reads only the metadata needed by the winning source.
func resolveAccountCalendar(ctx context.Context, db consumerMetaReader, localTime string) (*time.Location, error) {
	if localTime != "" {
		return consumerCalendarLocation(ctx, db, nil, localTime)
	}
	loc, err := protocolRememberedLocation(ctx, db)
	if err != nil || loc != nil {
		return loc, err
	}
	_, doc, err := consumerGoalsDocument(ctx, db)
	if err != nil {
		return nil, err
	}
	return accountLocation(doc, time.UTC)
}

// consumerCalendarLocation shares the phone calendar across account readers.
func consumerCalendarLocation(ctx context.Context, db consumerMetaReader, doc *goals.Doc, localTime string) (*time.Location, error) {
	if localTime != "" {
		at, err := time.Parse(time.RFC3339, localTime)
		if err != nil {
			return nil, err
		}
		_, offset := at.Zone()
		if offset < -12*3600 || offset > 14*3600 {
			return nil, errf(400, "bad_input", false, "offset must be between -12:00 and +14:00")
		}
		return protocolOffsetZone(offset), nil
	}
	loc, err := protocolRememberedLocation(ctx, db)
	if err != nil || loc != nil {
		return loc, err
	}
	return accountLocation(doc, time.UTC)
}

// protocolCalendarFallback supplies one account calendar fallback for every reader.
func protocolCalendarFallback(ctx context.Context, db consumerMetaReader) (*time.Location, error) {
	loc, err := protocolRememberedLocation(ctx, db)
	if loc == nil && err == nil {
		loc = time.UTC
	}
	return loc, err
}

func protocolRememberedLocation(ctx context.Context, db consumerMetaReader) (*time.Location, error) {
	saved, err := db.LocalMeta(ctx, "protocol.utc_offset")
	if err != nil {
		return nil, err
	}
	if saved == "" {
		return nil, nil
	}
	offset, err := strconv.Atoi(saved)
	if err != nil || offset < -12*3600 || offset > 14*3600 {
		return nil, fmt.Errorf("invalid stored account offset")
	}
	return protocolOffsetZone(offset), nil
}

// Call after admission under the account write guard.
func (s *Service) protocolRememberOffset(ctx context.Context, offset *int) error {
	if s.o.AccountID == "" || offset == nil {
		return nil
	}
	if *offset < -12*3600 || *offset > 14*3600 {
		return errf(400, "bad_input", false, "offset must be between -12:00 and +14:00")
	}
	return s.local.db.SetLocalMeta(ctx, "protocol.utc_offset", strconv.Itoa(*offset))
}

// protocolGoalsDate keeps legacy proposal calendars and shares the account calendar.
func (s *Service) protocolGoalsDate(ctx context.Context, db consumerMetaReader, doc goals.Doc, at time.Time) (string, error) {
	if !s.o.Consumer || s.o.AccountID == "" {
		return protocolGoalDecisionDate(ctx, db, doc, at)
	}
	if loc, ok := ctx.Value(protocolLocationKey{}).(*time.Location); ok {
		return accountDate(at, loc), nil
	}
	_, stored, err := consumerGoalsDocument(ctx, db)
	if err != nil {
		return "", err
	}
	loc, err := consumerCalendarLocation(ctx, db, stored, "")
	if err != nil {
		return "", err
	}
	return accountDate(at, loc), nil
}

// protocolSnapshot uses the admitted calendar during publication and recovery.
func (s *Service) protocolSnapshot(ctx context.Context, date string, turn ProtocolTurn) (Snapshot, error) {
	loc, err := protocolLoadLocation(turn.TZ)
	if err != nil {
		return Snapshot{}, err
	}
	if s.o.Consumer && s.o.AccountID != "" {
		s = s.calendarView(loc)
	}
	return s.snapshotForContext(context.WithValue(ctx, protocolLocationKey{}, loc), date)
}
