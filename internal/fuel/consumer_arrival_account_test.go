package fuel

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A goals PUT in account mode is decided on the instant it reached the
// account entry. A wait at the account barrier across local midnight does
// not move the decision to the next day.
func TestAccountGoalsPutIsDecidedOnItsArrivalBeforeTheBarrier(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Date(2026, 11, 24, 23, 59, 0, 0, loc)
	var mu sync.Mutex
	now := before
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := newAccountFixture(t, func(o *Options) { o.Consumer = true; o.Now = clock })
	f.h.now = clock
	svc, release := f.service(t, f.a.ID)
	defer release()

	// 80 kg stated on November 23; 100 kg measured on November 25.
	raw, _ := json.Marshal(protocolGoalSafety{Facts: round21Facts("moderate"), StatedDates: map[string]string{"weight_kg": "2026-11-23"}})
	f.ownerWrite(t, svc, func() error {
		return svc.local.db.SetLocalMeta(context.Background(), goalSafetyKey, string(raw))
	})
	requireCode(t, f.do("PUT", "/fuel/goals", f.at, map[string]any{
		"goals": map[string]any{"schema": "fuel.goals/1", "tz": "America/New_York"}, "base_revision": nil}), 200)
	requireCode(t, f.do("POST", "/fuel/weights", f.at, map[string]any{
		"client_id": "arrival-weight-0001", "date": "2026-11-25", "kg": 100}), 200)
	proposal := func() map[string]any {
		_, revision, err := svc.consumerGoals(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"goals": map[string]any{"schema": "fuel.goals/1", "targets": []any{
			map[string]any{"metric": "kcal", "kind": "cap", "value": map[string]any{"abs": 2020}}}}, "base_revision": revision}
	}

	// Another request of the account holds the barrier.
	lease, err := f.h.lifecycle.Begin(context.Background(), f.a.ID, f.aid)
	if err != nil {
		t.Fatal(err)
	}
	held, hold := make(chan struct{}), make(chan struct{})
	// A failing check must still open the barrier, or the cleanup waits forever.
	var open sync.Once
	defer open.Do(func() { close(hold) })
	committed := make(chan error, 1)
	go func() {
		committed <- lease.Commit(func(context.Context) error { close(held); <-hold; return nil })
	}()
	<-held

	arrived := make(chan struct{})
	var once sync.Once
	f.h.now = func() time.Time {
		at := clock()
		once.Do(func() { close(arrived) })
		return at
	}
	body := proposal()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.do("PUT", "/fuel/goals", f.at, body) }()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("the PUT did not arrive")
	}
	select {
	case w := <-done:
		t.Fatalf("the PUT did not wait at the barrier: %d %s", w.Code, w.Body)
	case <-time.After(150 * time.Millisecond):
	}
	// Local midnight passes while the PUT waits.
	mu.Lock()
	now = before.Add(2 * time.Minute)
	mu.Unlock()
	open.Do(func() { close(hold) })
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-done:
		requireCode(t, w, 200)
	case <-time.After(5 * time.Second):
		t.Fatal("the PUT did not finish")
	}

	// Control: the same proposal that ARRIVES after midnight is refused.
	f.h.now = clock
	if w := f.do("PUT", "/fuel/goals", f.at, proposal()); w.Code == 200 {
		t.Fatalf("a PUT that arrives on November 25 must use the 100 kg weight: %s", w.Body)
	}
}
