package fuel

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// requestCalendar freezes one location on its first calendar read.
// It holds no request body or context.
type requestCalendar struct {
	mu        sync.Mutex
	loc       *time.Location
	conflicts uint64
}

func (s *Service) calendarView(loc *time.Location) *Service {
	return &Service{serviceState: s.serviceState, calendar: &requestCalendar{loc: loc}}
}

func (c *requestCalendar) cached() *time.Location {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loc
}

func (c *requestCalendar) location(ctx context.Context, db consumerMetaReader, localTime string, admitted *time.Location) (*time.Location, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if localTime != "" && admitted == nil {
		var err error
		admitted, err = consumerCalendarLocation(ctx, db, nil, localTime)
		if err != nil {
			return nil, err
		}
	}
	if c.loc != nil {
		if admitted != nil && admitted.String() != c.loc.String() {
			if c.conflicts == 0 {
				log.Printf("fuel: keeping frozen request calendar %s after conflicting calendar %s", c.loc, admitted)
			}
			c.conflicts++
		}
		return c.loc, nil
	}
	if admitted != nil {
		c.loc = admitted
		return c.loc, nil
	}
	loc, err := resolveAccountCalendar(ctx, db, "")
	if err == nil {
		c.loc = loc
	}
	return loc, err
}

// replayRequestCalendar restores an admitted offset after its request hash matches.
// A retry does not repeat age admission or remember the offset again.
func (s *Service) replayRequestCalendar(ctx context.Context, localTime string) error {
	localTime = strings.TrimSpace(localTime)
	if !s.o.Consumer || s.o.AccountID == "" || localTime == "" {
		return nil
	}
	_, err := s.protocolRequestLocation(ctx, localTime)
	return err
}

// Account dispatch creates a view without inspecting the request body.
func (s *Service) serveAccount(w http.ResponseWriter, r *http.Request) {
	if !s.o.Consumer || s.o.AccountID == "" {
		s.Handler().ServeHTTP(w, r)
		return
	}
	view := s.calendarView(nil)
	// The pinned old model handler cannot pass its context to loadTargets.
	// Its supported fallback is the remembered calendar, without local_time.
	if r.Method == http.MethodPost && r.URL.Path == "/fuel/log" && !s.o.TurnProtocolEnabled {
		view.gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := view.accountLocation(r.Context()); err != nil {
				consumerError(w, err)
				return
			}
			view.handleLog(w, r)
		})).ServeHTTP(w, r)
		return
	}
	view.Handler().ServeHTTP(w, r)
}

// rememberRequestOffset runs after route admission inside the accepted write phase.
func (s *Service) rememberRequestOffset(ctx context.Context, localTime string) error {
	if !s.o.Consumer || s.o.AccountID == "" || localTime == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339, localTime)
	if err != nil {
		return err
	}
	_, offset := at.Zone()
	return s.protocolRememberOffset(ctx, &offset)
}
