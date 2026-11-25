package accounts

import (
	"context"
	"sync"
)

// Cleanup records the caller's ordered teardown steps. Never copy a Cleanup.
// Each callback must tolerate a retry after a crash or another cleanup handle.
type Cleanup struct {
	AccountID         string
	AppleRevocationID int64
	lifecycle         *Lifecycle
	mu                sync.Mutex
	step              int
}

// Drain cancels and waits for all registered file users before teardown.
func (c *Cleanup) Drain(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	release, err := c.lifecycle.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if err = c.lifecycle.owns(ctx); err != nil {
		return err
	}
	if err = c.lifecycle.drain(ctx, c.lifecycle.barrier(c.AccountID).snapshot()); err != nil {
		return err
	}
	if c.step < 1 {
		c.step = 1
	}
	return nil
}

// Close runs the caller's service close after a successful Drain.
func (c *Cleanup) Close(ctx context.Context, fn func(context.Context) error) error {
	return c.perform(ctx, 1, fn)
}

// Remove runs the caller's directory removal after a successful Close.
func (c *Cleanup) Remove(ctx context.Context, fn func(context.Context) error) error {
	return c.perform(ctx, 2, fn)
}

func (c *Cleanup) perform(ctx context.Context, step int, fn func(context.Context) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fn == nil || c.step < step || ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	if c.step > step {
		return nil
	}
	err := c.lifecycle.withAccount(ctx, c.AccountID, func() error {
		state, err := c.lifecycle.State(ctx, c.AccountID)
		if err != nil {
			return err
		}
		if state.Status != StatusDeleted {
			return ErrInactive
		}
		return fn(ctx)
	})
	if err == nil {
		c.step++
	}
	return err
}

// Done clears the obligation only after Drain, Close and Remove succeeded.
// Apple revocation remains independent. Repeated Done calls are harmless.
func (c *Cleanup) Done(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.step < 3 || ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	return c.lifecycle.withAccount(ctx, c.AccountID, func() error {
		_, err := c.lifecycle.store.db.ExecContext(ctx, `UPDATE account_lifecycle SET cleanup_pending = 0
   WHERE account_id = ? AND EXISTS (SELECT 1 FROM accounts WHERE id = ? AND status = 'deleted')`, c.AccountID, c.AccountID)
		return err
	})
}

// PendingCleanups lists durable obligations without opening account directories.
func (l *Lifecycle) PendingCleanups(ctx context.Context) ([]*Cleanup, error) {
	release, err := l.owner.retain()
	if err != nil {
		return nil, err
	}
	defer release()
	if err = l.owns(ctx); err != nil {
		return nil, err
	}
	rows, err := l.store.read.QueryContext(ctx, `SELECT c.account_id,
  coalesce((SELECT max(r.id) FROM apple_revocations r WHERE r.account_id = c.account_id), 0)
  FROM account_lifecycle c JOIN accounts a ON a.id = c.account_id
  WHERE c.cleanup_pending = 1 AND a.status = 'deleted' ORDER BY c.account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Cleanup{}
	for rows.Next() {
		c := &Cleanup{lifecycle: l}
		if err = rows.Scan(&c.AccountID, &c.AppleRevocationID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Delete commits deletion with this lease's original token and generation.
// It finishes this lease before draining other users of the account files.
func (lease *Lease) Delete() (*Cleanup, error) {
	l := lease.lifecycle
	release, err := l.owner.retain()
	if err != nil {
		lease.Done()
		return nil, err
	}
	defer release()
	var id int64
	var leases []*Lease
	err = lease.Commit(func(ctx context.Context) (err error) {
		id, err = l.store.deleteAccountTransaction(ctx, lease.accountID, true)
		if err == nil {
			leases = lease.barrier.snapshot()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	c := &Cleanup{lifecycle: l, AccountID: lease.accountID, AppleRevocationID: id}
	return c, l.drain(context.WithoutCancel(lease.ctx), leases)
}
