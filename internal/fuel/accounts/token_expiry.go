package accounts

import (
	"context"
	"database/sql"
	"time"
)

const (
	DefaultWebTokenLifetime = 30 * 24 * time.Hour
	MaxWebTokenLifetime     = 90 * 24 * time.Hour
)

func tokenLifetime(kind string, values []time.Duration) (time.Duration, error) {
	if len(values) > 1 || (len(values) == 1 && (values[0] < 0 || kind != KindWeb)) {
		return 0, ErrInvalid
	}
	if len(values) == 1 && values[0] > 0 {
		return values[0], nil
	}
	return DefaultWebTokenLifetime, nil
}

func webExpiry(created, now time.Time, lifetime time.Duration) time.Time {
	expiry := now.Add(lifetime)
	if cap := created.Add(MaxWebTokenLifetime); expiry.After(cap) {
		expiry = cap
	}
	return expiry.UTC()
}

func tokenUnexpired(kind, created string, expires sql.NullString, now time.Time) bool {
	if expires.Valid {
		expiry, err := time.Parse(time.RFC3339Nano, expires.String)
		if err != nil || !now.Before(expiry) {
			return false
		}
	}
	if kind == KindWeb {
		start, err := time.Parse(time.RFC3339Nano, created)
		if err != nil || !now.Before(start.Add(MaxWebTokenLifetime)) {
			return false
		}
		// Old web rows receive the default lifetime without a migration rewrite.
		if !expires.Valid && !now.Before(start.Add(DefaultWebTokenLifetime)) {
			return false
		}
	}
	return true
}

func webRenewalDue(kind, created string, renewed sql.NullString, now time.Time) bool {
	if kind != KindWeb {
		return false
	}
	if renewed.Valid {
		created = renewed.String
	}
	last, err := time.Parse(time.RFC3339Nano, created)
	return err == nil && now.Sub(last) >= 24*time.Hour
}

func renewWebToken(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	var kind, created string
	var expires, renewed sql.NullString
	var lifetime sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT kind, created_at, expires_at, renewed_at, lifetime_ns FROM tokens
		WHERE id = ? AND revoked_at IS NULL AND account_id IN (SELECT id FROM accounts WHERE status = 'active')`, id).
		Scan(&kind, &created, &expires, &renewed, &lifetime)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil || kind != KindWeb || !tokenUnexpired(kind, created, expires, now) {
		return err
	}
	start, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return err
	}
	last := start
	if renewed.Valid {
		last, err = time.Parse(time.RFC3339Nano, renewed.String)
		if err != nil {
			return err
		}
	}
	if now.Sub(last) < 24*time.Hour {
		return nil
	}
	duration := DefaultWebTokenLifetime
	if lifetime.Valid && lifetime.Int64 > 0 {
		duration = time.Duration(lifetime.Int64)
	}
	_, err = tx.ExecContext(ctx, "UPDATE tokens SET expires_at = ?, renewed_at = ?, lifetime_ns = ? WHERE id = ?",
		stamp(webExpiry(start, now, duration)), stamp(now), int64(duration), id)
	return err
}
