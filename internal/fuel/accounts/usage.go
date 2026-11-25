package accounts

import (
	"context"
	"database/sql"
	"time"
)

// Limits use zero for unlimited. Negative limits are invalid.
type Limits struct {
	Turns      int
	PhotoTurns int
}

type Usage struct {
	Turns      int
	PhotoTurns int
}

func validDay(day string) bool {
	t, err := time.Parse("2006-01-02", day)
	return err == nil && t.Format("2006-01-02") == day
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getUsage(ctx context.Context, db queryRower, accountID, day string) (Usage, error) {
	if !validDay(day) {
		return Usage{}, ErrInvalid
	}
	var u Usage
	err := db.QueryRowContext(ctx, `SELECT coalesce(u.turns, 0), coalesce(u.photo_turns, 0)
        FROM accounts a LEFT JOIN usage u ON u.account_id = a.id AND u.day = ?
        WHERE a.id = ? AND a.status = 'active'`, day, accountID).Scan(&u.Turns, &u.PhotoTurns)
	if err == sql.ErrNoRows {
		return Usage{}, ErrInactive
	}
	return u, err
}

func (s *Store) GetUsage(ctx context.Context, accountID, day string) (Usage, error) {
	return getUsage(ctx, s.read, accountID, day)
}

func checkQuota(u Usage, limits Limits) error {
	if limits.Turns < 0 || limits.PhotoTurns < 0 {
		return ErrInvalid
	}
	if (limits.Turns > 0 && u.Turns >= limits.Turns) || (limits.PhotoTurns > 0 && u.PhotoTurns >= limits.PhotoTurns) {
		return ErrQuota
	}
	return nil
}

// CheckQuota checks both enabled limits before the next turn.
// Pass PhotoTurns zero for a text turn. This read does not reserve capacity.
func (s *Store) CheckQuota(ctx context.Context, accountID, day string, limits Limits) error {
	u, err := s.GetUsage(ctx, accountID, day)
	if err != nil {
		return err
	}
	return checkQuota(u, limits)
}

func addUsage(ctx context.Context, tx *sql.Tx, accountID, day string, photo bool) error {
	if !validDay(day) {
		return ErrInvalid
	}
	photoTurns := 0
	if photo {
		photoTurns = 1
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO usage(account_id, day, turns, photo_turns)
        SELECT id, ?, 1, ? FROM accounts WHERE id = ? AND status = 'active'
        ON CONFLICT(account_id, day) DO UPDATE SET turns = turns + 1, photo_turns = photo_turns + excluded.photo_turns`, day, photoTurns, accountID)
	return affected(res, err, ErrInactive)
}

func (s *Store) AddUsage(ctx context.Context, accountID, day string, photo bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = addUsage(ctx, tx, accountID, day, photo); err != nil {
		return err
	}
	return tx.Commit()
}

// AddUsageWithinQuota checks capacity and increments it in one transaction.
// Only photo turns check the photo limit; every turn checks the total limit.
func (s *Store) AddUsageWithinQuota(ctx context.Context, accountID, day string, photo bool, limits Limits) error {
	if limits.Turns < 0 || limits.PhotoTurns < 0 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, err := getUsage(ctx, tx, accountID, day)
	if err != nil {
		return err
	}
	if !photo {
		limits.PhotoTurns = 0
	}
	if err = checkQuota(u, limits); err != nil {
		return err
	}
	if err = addUsage(ctx, tx, accountID, day, photo); err != nil {
		return err
	}
	return tx.Commit()
}
