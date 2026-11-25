package accounts

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"
)

// LinkVersion returns the exact stored identity of an active Telegram binding.
func (s *Store) LinkVersion(ctx context.Context, userID int64) (accountID, linkedAt string, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT l.account_id, l.linked_at FROM telegram_links l
		JOIN accounts a ON a.id = l.account_id WHERE l.telegram_user_id = ? AND a.status = 'active'`, userID).Scan(&accountID, &linkedAt)
	if err != nil || linkedAt == "" {
		return "", "", ErrUnauthorized
	}
	return accountID, linkedAt, nil
}

// CheckTelegramLink rechecks a binding while sharing the lifecycle commit lock.
// Use the callback context to keep the check and the domain commit serialized.
func (s *Store) CheckTelegramLink(ctx context.Context, userID int64, accountID, linkedAt string) error {
	check := func() error { return s.checkTelegramLink(ctx, userID, accountID, linkedAt) }
	if l := s.lifecycle.Load(); l != nil {
		return l.withAccount(ctx, accountID, check)
	}
	return check()
}

func (s *Store) checkTelegramLink(ctx context.Context, userID int64, accountID, linkedAt string) error {
	id, version, err := s.LinkVersion(ctx, userID)
	if err != nil || id != accountID || version != linkedAt || userID <= 0 {
		return ErrUnauthorized
	}
	return nil
}

func (l *Lifecycle) LinkVersion(ctx context.Context, userID int64) (accountID, linkedAt string, err error) {
	return l.store.LinkVersion(ctx, userID)
}

func (l *Lifecycle) CheckTelegramLink(ctx context.Context, userID int64, accountID, linkedAt string) error {
	return l.store.CheckTelegramLink(ctx, userID, accountID, linkedAt)
}

type telegramIdentity struct {
	userID   int64
	linkedAt string
}

// BeginTelegram binds durable work to its original link and account generation.
// Commit rechecks both under the account lock before running its callback.
func (l *Lifecycle) BeginTelegram(ctx context.Context, userID int64, accountID, linkedAt string, generation int64) (*Lease, error) {
	if userID <= 0 || linkedAt == "" || generation <= 0 {
		return nil, ErrUnauthorized
	}
	return l.begin(ctx, accountID, "principal:telegram", generation, telegramIdentity{userID, linkedAt})
}

// setTelegramLink preserves timestamp versions across unlink and clock rollback.
func setTelegramLink(ctx context.Context, tx *sql.Tx, userID int64, accountID string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO telegram_account_users(account_id, telegram_user_id) VALUES (?, ?)
		ON CONFLICT DO NOTHING`, accountID, userID); err != nil {
		return err
	}
	var previous sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT max(linked_at) FROM (
		SELECT linked_at FROM telegram_links WHERE telegram_user_id = ?
		UNION ALL SELECT linked_at FROM telegram_link_versions WHERE telegram_user_id = ?
	)`, userID, userID).Scan(&previous)
	if err != nil {
		return err
	}
	if previous.Valid {
		last, err := time.Parse(time.RFC3339Nano, previous.String)
		if err != nil {
			return err
		}
		if !now.After(last) {
			now = last.Add(time.Nanosecond)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO telegram_link_versions(telegram_user_id, linked_at) VALUES (?, ?)
		ON CONFLICT(telegram_user_id) DO UPDATE SET linked_at = excluded.linked_at`, userID, stamp(now))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO telegram_links(telegram_user_id, account_id, linked_at) VALUES (?, ?, ?)
		ON CONFLICT(telegram_user_id) DO UPDATE SET account_id = excluded.account_id, linked_at = excluded.linked_at`, userID, accountID, stamp(now))
	return err
}

func commandReceipt(ctx context.Context, db queryRower, updateID, userID int64) (string, error) {
	var storedUser int64
	var result string
	err := db.QueryRowContext(ctx, "SELECT telegram_user_id, result FROM telegram_commands WHERE update_id = ?", updateID).Scan(&storedUser, &result)
	if err == nil && storedUser != userID {
		return "", ErrConflict
	}
	return result, err
}

// ExecuteTelegramCommand commits a link transition and its replay result together.
// Receipts remain durable after unlink or code expiration until account cleanup.
func (l *Lifecycle) ExecuteTelegramCommand(ctx context.Context, updateID, userID int64, name, code, accountID, version string) (string, error) {
	release, err := l.owner.retain()
	if err != nil {
		return "", err
	}
	defer release()
	if userID <= 0 || updateID < 0 {
		return "", ErrInvalid
	}
	unlock, err := l.lockTelegram(ctx, userID)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err = l.owns(ctx); err != nil {
		return "", err
	}
	if result, err := commandReceipt(ctx, l.store.read, updateID, userID); !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var oldID, targetID string
	err = l.store.read.QueryRowContext(ctx, "SELECT account_id FROM telegram_links WHERE telegram_user_id = ?", userID).Scan(&oldID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if name == "start" || name == "/start" {
		err = l.store.read.QueryRowContext(ctx, "SELECT account_id FROM link_codes WHERE code_hash = ? AND purpose = ?", secretHash(code), PurposeTelegram).Scan(&targetID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	ids := []string{oldID, targetID}
	sort.Strings(ids)
	for i, id := range ids {
		if id == "" || (i > 0 && id == ids[i-1]) {
			continue
		}
		unlock, err := l.lockAccount(ctx, id)
		if err != nil {
			return "", err
		}
		defer unlock()
	}
	if err = l.owns(ctx); err != nil {
		return "", err
	}
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if result, err := commandReceipt(ctx, tx, updateID, userID); !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	now := l.store.now()
	result := "invalid"
	switch name {
	case "start", "/start":
		var id string
		err = tx.QueryRowContext(ctx, `UPDATE link_codes SET used_at = ?
			WHERE code_hash = ? AND purpose = 'telegram' AND account_id = ?
			AND used_at IS NULL AND expires_at > ?
			AND account_id IN (SELECT id FROM accounts WHERE status = 'active') RETURNING account_id`,
			stamp(now), secretHash(code), targetID, stamp(now)).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if err == nil {
			if err = setTelegramLink(ctx, tx, userID, id, now); err != nil {
				return "", err
			}
			result = "linked"
		}
	case "unlink", "/unlink":
		res, err := tx.ExecContext(ctx, `DELETE FROM telegram_links WHERE telegram_user_id = ? AND account_id = ? AND linked_at = ?`, userID, accountID, version)
		if err != nil {
			return "", err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", err
		}
		result = "stale"
		if n == 1 {
			result = "unlinked"
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO telegram_commands(update_id, telegram_user_id, name, result, created_at)
		VALUES (?, ?, ?, ?, ?)`, updateID, userID, name, result, stamp(now)); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return result, nil
}
