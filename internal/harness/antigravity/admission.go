package antigravity

import (
	"context"
	"sync"
)

// AccountLocks gives one turn at a time per account. Lock waits with the
// turn's context, so a queued turn ends at its deadline. Callers take the
// account lock BEFORE a global slot: a turn waiting for its account never
// holds a slot that another account could use.
type AccountLocks struct{ m sync.Map } // account -> chan struct{} (cap 1)

// Lock blocks until the account is free or ctx ends.
func (l *AccountLocks) Lock(ctx context.Context, account string) (func(), error) {
	v, _ := l.m.LoadOrStore(account, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Acquire takes one slot of sem or fails when ctx ends.
func Acquire(ctx context.Context, sem chan struct{}) (func(), error) {
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
