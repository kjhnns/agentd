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
	if !accountIDPattern.MatchString(accountID) || clientID == "" || requestHash == "" || !validDay(day) || limits.Turns < 0 || limits.PhotoTurns < 0 {
		return "", ErrInvalid
	}
	if l := s.lifecycle.Load(); l != nil {
		var result AdmissionResult
		err := l.withAccount(ctx, accountID, func() (err error) {
			result, err = s.admitWithQuota(ctx, accountID, clientID, requestHash, photo, limits, day)
			return err
		})
		return result, err
	}
	return s.admitWithQuota(ctx, accountID, clientID, requestHash, photo, limits, day)
}

func (s *Store) admitWithQuota(ctx context.Context, accountID, clientID, requestHash string, photo bool, limits Limits, day string) (AdmissionResult, error) {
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
	if !photo {
		limits.PhotoTurns = 0
	}
	if err = checkQuota(u, limits); err != nil {
		if errors.Is(err, ErrQuota) {
			return OverQuota, nil
		}
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO admissions(account_id, client_id, request_hash, day, created_at)
		VALUES (?, ?, ?, ?, ?)`, accountID, clientID, requestHash, day, stamp(s.now())); err != nil {
		return "", err
	}
	if err = addUsage(ctx, tx, accountID, day, photo); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return New, nil
}
