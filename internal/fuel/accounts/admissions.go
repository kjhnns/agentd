package accounts

import (
	"context"
	"database/sql"
	"errors"
)

// AdmissionResult describes a durable admission or a refusal without a charge.
type AdmissionResult string

const (
	New       AdmissionResult = "new"
	Replay    AdmissionResult = "replay"
	Conflict  AdmissionResult = "conflict"
	OverQuota AdmissionResult = "over_quota"
)

// AdmitWithQuota stores the identity and charges usage on the single writer.
// Validate the request first. Use the commit context for authenticated admission.
func (s *Store) AdmitWithQuota(ctx context.Context, accountID, clientID, requestHash string, photo bool, limits Limits, day string) (AdmissionResult, error) {
	return s.admitReservation(ctx, accountID, clientID, requestHash, photo, limits, day, nil)
}

// AdmitConfirmation checks a live question after replay and claims its reservation once.
// The caller holds the domain admission guard while validate reads the pending action.
func (s *Store) AdmitConfirmation(ctx context.Context, accountID, clientID, requestHash string, photo bool, limits Limits, day string, validate func(context.Context) (string, error)) (AdmissionResult, error) {
	return s.admitReservation(ctx, accountID, clientID, requestHash, photo, limits, day, validate)
}

func (s *Store) admitReservation(ctx context.Context, accountID, clientID, requestHash string, photo bool, limits Limits, day string, validate func(context.Context) (string, error)) (AdmissionResult, error) {
	if !accountIDPattern.MatchString(accountID) || clientID == "" || requestHash == "" || !validDay(day) || limits.Turns < 0 || limits.PhotoTurns < 0 {
		return "", ErrInvalid
	}
	if l := s.lifecycle.Load(); l != nil {
		var result AdmissionResult
		err := l.withAccount(ctx, accountID, func() (err error) {
			result, err = s.admitWithQuota(ctx, accountID, clientID, requestHash, photo, limits, day, validate)
			return err
		})
		return result, err
	}
	return s.admitWithQuota(ctx, accountID, clientID, requestHash, photo, limits, day, validate)
}

func (s *Store) admitWithQuota(ctx context.Context, accountID, clientID, requestHash string, photo bool, limits Limits, day string, validate func(context.Context) (string, error)) (AdmissionResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	u, err := getUsage(ctx, tx, accountID, day)
	if err != nil {
		return "", err
	}
	var previous string
	err = tx.QueryRowContext(ctx, "SELECT request_hash FROM admissions WHERE account_id = ? AND client_id = ?", accountID, clientID).Scan(&previous)
	if err == nil {
		if previous == requestHash {
			return Replay, nil
		}
		return Conflict, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	parent := ""
	if validate != nil {
		parent, err = validate(ctx)
		if err != nil {
			return "", err
		}
	}
	if parent != "" {
		var reserved string
		err = tx.QueryRowContext(ctx, `SELECT day FROM admissions
 WHERE account_id = ? AND client_id = ? AND NOT EXISTS
 (SELECT 1 FROM confirmation_admissions WHERE account_id = ? AND parent_client_id = ?)`, accountID, parent, accountID, parent).Scan(&reserved)
		if errors.Is(err, sql.ErrNoRows) {
			parent = ""
		} else if err != nil {
			return "", err
		} else {
			day = reserved
		}
	}
	if !photo {
		limits.PhotoTurns = 0
	}
	if parent == "" {
		if err = checkQuota(u, limits); err != nil {
			if errors.Is(err, ErrQuota) {
				return OverQuota, nil
			}
			return "", err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO admissions(account_id, client_id, request_hash, day, created_at)
		VALUES (?, ?, ?, ?, ?)`, accountID, clientID, requestHash, day, stamp(s.now())); err != nil {
		return "", err
	}
	if parent == "" {
		if err = addUsage(ctx, tx, accountID, day, photo); err != nil {
			return "", err
		}
	}
	if parent != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO confirmation_admissions(account_id, parent_client_id, client_id) VALUES (?, ?, ?)`, accountID, parent, clientID); err != nil {
			return "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return New, nil
}
