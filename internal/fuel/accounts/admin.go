package accounts

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	AdminDisable   = "disable"
	AdminEnable    = "enable"
	AdminDelete    = "delete"
	AdminBindApple = "bind_apple"
)

// AdminRequest contains a durable result. Error is empty on success.
// DoneAt means the transition committed; deletion cleanup may still be pending.
type AdminRequest struct {
	ID        int64
	Kind      string
	AccountID string
	Argument  string
	CreatedAt time.Time
	DoneAt    *time.Time
	Error     string
}

func validAdmin(kind, account, argument string) bool {
	if !accountIDPattern.MatchString(account) {
		return false
	}
	switch kind {
	case AdminDisable, AdminEnable, AdminDelete:
		return argument == ""
	case AdminBindApple:
		return argument != ""
	}
	return false
}

// Submit queues an admin transition for the owner. It never takes owner.lock.
func (s *Store) Submit(ctx context.Context, kind, account, argument string) (int64, error) {
	if !validAdmin(kind, account, argument) {
		return 0, ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO admin_requests(kind, account_id, argument, created_at)
 SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM accounts WHERE id = ? AND status = 'deleted')`, kind, account, argument, stamp(s.now()), account)
	if err != nil {
		return 0, err
	}
	if err = affected(res, nil, ErrInactive); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Wait reads until completion or timeout. A timeout does not cancel the request.
// Inspect the returned request's Error for a completed operation's failure.
func (s *Store) Wait(ctx context.Context, id int64, timeout time.Duration) (AdminRequest, error) {
	if id <= 0 || timeout <= 0 {
		return AdminRequest{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		r, err := readAdmin(ctx, s.read, id)
		if err != nil {
			return AdminRequest{}, err
		}
		if r.DoneAt != nil {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return AdminRequest{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func readAdmin(ctx context.Context, db queryRower, id int64) (AdminRequest, error) {
	var r AdminRequest
	var created string
	var done sql.NullString
	err := db.QueryRowContext(ctx, `SELECT id, kind, account_id, argument, created_at, done_at, error FROM admin_requests WHERE id = ?`, id).
		Scan(&r.ID, &r.Kind, &r.AccountID, &r.Argument, &created, &done, &r.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if r.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return r, err
	}
	r.DoneAt, err = optionalTime(done)
	return r, err
}

// RunPending processes the current queue in ID order. Call it every second.
// Concurrent calls serialize; normal traffic shares only each account's barrier.
// Results and transitions commit together, so a crash cannot repeat a binding.
func (l *Lifecycle) RunPending(ctx context.Context) error {
	if ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	release, err := l.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if err = l.pending.lock(ctx); err != nil {
		return err
	}
	defer l.pending.unlock()
	if err = l.owns(ctx); err != nil {
		return err
	}
	rows, err := l.store.read.QueryContext(ctx, "SELECT id FROM admin_requests WHERE done_at IS NULL ORDER BY id")
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var drainErr error
	for _, id := range ids {
		if err = l.runPending(ctx, id); err != nil {
			if !errors.Is(err, ErrDrainTimeout) {
				return err
			}
			drainErr = errors.Join(drainErr, err)
		}
	}
	return drainErr
}

func (l *Lifecycle) runPending(ctx context.Context, id int64) error {
	r, err := readAdmin(ctx, l.store.read, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || r.DoneAt != nil {
		return err
	}
	b := l.barrier(r.AccountID)
	if err = b.lock(ctx); err != nil {
		return err
	}
	leases, err := l.commitAdmin(ctx, r, b)
	b.unlock()
	if err != nil {
		return err
	}
	return l.drain(ctx, leases)
}

func (l *Lifecycle) commitAdmin(ctx context.Context, r AdminRequest, b *accountBarrier) ([]*Lease, error) {
	if err := l.owns(ctx); err != nil {
		return nil, err
	}
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err = readAdmin(ctx, tx, r.ID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil || r.DoneAt != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "SAVEPOINT transition"); err != nil {
		return nil, err
	}
	switch r.Kind {
	case AdminDisable:
		err = setStatusTx(ctx, tx, r.AccountID, StatusDisabled)
	case AdminEnable:
		err = setStatusTx(ctx, tx, r.AccountID, StatusActive)
	case AdminDelete:
		_, err = l.store.deleteAccountTx(ctx, tx, r.AccountID, true)
	case AdminBindApple:
		err = bindAppleSubTx(ctx, tx, r.AccountID, r.Argument)
	default:
		err = ErrInvalid
	}
	result := ""
	if err != nil {
		// Keep database diagnostics and supplied arguments out of durable errors.
		result = adminError(err)
		if _, err = tx.ExecContext(ctx, "ROLLBACK TO transition"); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(ctx, "RELEASE transition"); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE admin_requests SET done_at = ?, error = ? WHERE id = ?", stamp(l.store.now()), result, r.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if result == "" && (r.Kind == AdminDisable || r.Kind == AdminDelete) {
		return b.snapshot(), nil
	}
	return nil, nil
}

func adminError(err error) string {
	for _, known := range []error{ErrNotFound, ErrConflict, ErrInactive, ErrInvalid, ErrUnauthorized} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "accounts: admin transition failed"
}
