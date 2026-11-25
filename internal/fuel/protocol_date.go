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

// accountLocation is shared by ingress, default dates and date validation.
func (s *Service) accountLocation(ctx context.Context) (*time.Location, error) {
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
	if s.o.Consumer && s.o.AccountID != "" && s.local != nil {
		fallback, err = protocolCalendarFallback(ctx, s.local.db)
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
	if s.o.AccountID == "" {
		return s.accountLocation(ctx)
	}
	fallback, err := protocolCalendarFallback(ctx, s.local.db)
	if err != nil {
		return nil, err
	}
	if localTime != "" {
		at, err := time.Parse(time.RFC3339, localTime)
		if err != nil {
			return nil, err
		}
		_, offset := at.Zone()
		fallback = protocolOffsetZone(offset)
		if offset < -12*3600 || offset > 14*3600 {
			return nil, errf(400, "bad_input", false, "offset must be between -12:00 and +14:00")
		}
	}
	doc, _, err := s.consumerGoals(ctx)
	if err != nil {
		return nil, err
	}
	return accountLocation(doc, fallback)
}

// protocolCalendarFallback supplies one account calendar fallback for every reader.
func protocolCalendarFallback(ctx context.Context, db consumerMetaReader) (*time.Location, error) {
	saved, err := db.LocalMeta(ctx, "protocol.utc_offset")
	if err != nil {
		return nil, err
	}
	if saved == "" {
		return time.UTC, nil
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
