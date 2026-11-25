package fuel

import (
	"context"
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
	if s.o.Consumer {
		doc, _, err = s.consumerGoals(ctx)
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
