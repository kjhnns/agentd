package accounts

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type AppleRevocation struct {
	ID        int64
	AccountID string
	CreatedAt time.Time
	DoneAt    *time.Time
	Attempts  int
	LastError string
}

type AppleRevoker interface {
	Revoke(context.Context, string) error
}

// SubjectAppleRevoker checks the verified subject before revoking any token.
// Deletion refuses clients that only implement the older AppleRevoker interface.
type SubjectAppleRevoker interface {
	AppleRevoker
	RevokeForSubject(context.Context, string, string) error
}

// Delete refuses direct status writes. Use Lifecycle.Delete or Lease.Delete.
func (s *Store) Delete(ctx context.Context, accountID string) error {
	return ErrCoordinator
}

func (s *Store) deleteAccount(ctx context.Context, accountID string) (int64, error) {
	if l := s.lifecycle.Load(); l != nil {
		return l.deleteAccount(ctx, accountID)
	}
	return 0, ErrCoordinator
}

func (s *Store) deleteAccountTransaction(ctx context.Context, accountID string, lifecycle bool) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := s.deleteAccountTx(ctx, tx, accountID, lifecycle)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) deleteAccountTx(ctx context.Context, tx *sql.Tx, accountID string, lifecycle bool) (int64, error) {
	a, err := scanAccount(tx.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = ?", accountID))
	if err != nil {
		return 0, err
	}
	var revocationID int64
	if a.AppleSub != "" {
		err = tx.QueryRowContext(ctx, "SELECT id FROM apple_revocations WHERE account_id = ? ORDER BY id DESC LIMIT 1", accountID).Scan(&revocationID)
		if errors.Is(err, sql.ErrNoRows) {
			res, insertErr := tx.ExecContext(ctx, "INSERT INTO apple_revocations(account_id, created_at) VALUES (?, ?)", accountID, stamp(s.now()))
			if insertErr != nil {
				return 0, insertErr
			}
			revocationID, err = res.LastInsertId()
		}
		if err != nil {
			return 0, err
		}
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"UPDATE accounts SET status = 'deleted' WHERE id = ?", []any{accountID}},
		{"UPDATE tokens SET revoked_at = coalesce(revoked_at, ?) WHERE account_id = ?", []any{stamp(s.now()), accountID}},
		{"DELETE FROM telegram_links WHERE account_id = ?", []any{accountID}},
		{"DELETE FROM link_codes WHERE account_id = ? AND used_at IS NULL", []any{accountID}},
	} {
		if _, err = tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return 0, err
		}
	}
	if lifecycle && a.Status != StatusDeleted {
		if err = advanceGeneration(ctx, tx, accountID, true); err != nil {
			return 0, err
		}
	}
	return revocationID, nil
}

// DeleteWithApple requires an initialized owner coordinator.
// It commits deletion before contacting Apple. Resume files through PendingCleanups.
// Remote failures stay queued and do not become deletion errors.
// A retry needs a fresh code because the queue stores no Apple credentials.
func (s *Store) DeleteWithApple(ctx context.Context, accountID, code string, client AppleRevoker) error {
	id, err := s.deleteAccount(ctx, accountID)
	if err != nil || id == 0 {
		return err
	}
	_, err = s.tryAppleRevocation(ctx, id, code, client)
	return err
}

// RetryAppleRevocation reports remote errors after retaining the obligation.
func (s *Store) RetryAppleRevocation(ctx context.Context, id int64, freshCode string, client AppleRevoker) error {
	remoteErr, err := s.tryAppleRevocation(ctx, id, freshCode, client)
	if err != nil {
		return err
	}
	return remoteErr
}

func (s *Store) tryAppleRevocation(ctx context.Context, id int64, code string, client AppleRevoker) (error, error) {
	var done sql.NullString
	var sub string
	if err := s.read.QueryRowContext(ctx, `SELECT r.done_at, coalesce(a.apple_sub, '')
        FROM apple_revocations r JOIN accounts a ON a.id = r.account_id WHERE r.id = ?`, id).Scan(&done, &sub); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
		return nil, err
	}
	if done.Valid {
		return nil, nil
	}
	var remoteErr error
	verifiedClient, ok := client.(SubjectAppleRevoker)
	if !ok || code == "" || sub == "" {
		remoteErr = ErrInvalid
	} else {
		remoteErr = verifiedClient.RevokeForSubject(ctx, code, sub)
	}
	var completed any
	lastError := ""
	if remoteErr == nil {
		completed = stamp(s.now())
	} else {
		// Errors from a transport can include secrets. Store a fixed diagnostic.
		lastError = "apple revocation failed; retry with a fresh authorization code"
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(recordCtx, `UPDATE apple_revocations
        SET attempts = attempts + 1, done_at = ?, last_error = ? WHERE id = ? AND done_at IS NULL`, completed, lastError, id)
	return remoteErr, err
}

func (s *Store) PendingAppleRevocations(ctx context.Context) ([]AppleRevocation, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, account_id, created_at, attempts, last_error
        FROM apple_revocations WHERE done_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AppleRevocation{}
	for rows.Next() {
		var r AppleRevocation
		var created string
		if err = rows.Scan(&r.ID, &r.AccountID, &created, &r.Attempts, &r.LastError); err != nil {
			return nil, err
		}
		if r.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
