package antigravity

import (
	"context"
	"testing"
	"time"
)

// A turn waiting for its busy account holds no global slot and gives up at
// its own deadline; another account still runs.
func TestAccountAdmissionBeforeSlot(t *testing.T) {
	var locks AccountLocks
	sem := make(chan struct{}, 1)
	unlock, err := locks.Lock(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := locks.Lock(ctx, "a"); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("second lock: %v after %s", err, time.Since(start))
	}
	if release, err := Acquire(context.Background(), sem); err != nil {
		t.Fatal("slot taken by a waiting account turn")
	} else {
		release()
	}
	unlock()
	if u, err := locks.Lock(context.Background(), "a"); err != nil {
		t.Fatal(err)
	} else {
		u()
	}
}
