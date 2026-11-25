package accounts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"math/big"
	"time"
)

// Token contains metadata only. Credentials are returned separately on creation.
type Token struct {
	ID         string
	AccountID  string
	Name       string
	Kind       string
	Scope      string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	ExpiresAt  *time.Time
}

func validTokenOptions(kind, scope string) bool {
	return (kind == KindApp || kind == KindAPI || kind == KindWeb) && (scope == ScopeFull || scope == ScopeRead)
}

func createToken(ctx context.Context, tx *sql.Tx, accountID, name, kind, scope string, now time.Time, lifetime ...time.Duration) (Token, string, error) {
	duration, err := tokenLifetime(kind, lifetime)
	if err != nil || !validTokenOptions(kind, scope) {
		return Token{}, "", ErrInvalid
	}
	id, err := randomHex("tk_", 10)
	if err != nil {
		return Token{}, "", err
	}
	plain, err := randomHex("fuel_", 20)
	if err != nil {
		return Token{}, "", err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO tokens(id, account_id, name, kind, scope, hash, created_at)
        SELECT ?, id, ?, ?, ?, ?, ? FROM accounts WHERE id = ? AND status = 'active'`,
		id, name, kind, scope, secretHash(plain), stamp(now), accountID)
	if err = affected(res, err, ErrInactive); err != nil {
		return Token{}, "", err
	}
	token := Token{ID: id, AccountID: accountID, Name: name, Kind: kind, Scope: scope, CreatedAt: now.UTC()}
	if kind == KindWeb {
		expiry := webExpiry(now, now, duration)
		if _, err = tx.ExecContext(ctx, "UPDATE tokens SET expires_at = ?, lifetime_ns = ?, renewed_at = ? WHERE id = ?", stamp(expiry), int64(duration), stamp(now), id); err != nil {
			return Token{}, "", err
		}
		token.ExpiresAt = &expiry
	}
	return token, plain, nil
}

func (s *Store) CreateToken(ctx context.Context, accountID, name, kind, scope string, lifetime ...time.Duration) (Token, string, error) {
	if l := s.lifecycle.Load(); l != nil {
		var token Token
		var plain string
		err := l.withAccount(ctx, accountID, func() (err error) {
			token, plain, err = s.createToken(ctx, accountID, name, kind, scope, lifetime...)
			return err
		})
		return token, plain, err
	}
	return s.createToken(ctx, accountID, name, kind, scope, lifetime...)
}

func (s *Store) createToken(ctx context.Context, accountID, name, kind, scope string, lifetime ...time.Duration) (Token, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Token{}, "", err
	}
	defer tx.Rollback()
	token, plain, err := createToken(ctx, tx, accountID, name, kind, scope, s.now(), lifetime...)
	if err != nil {
		return Token{}, "", err
	}
	if err = tx.Commit(); err != nil {
		return Token{}, "", err
	}
	return token, plain, nil
}

// Resolve returns the same sentinel for credential and read failures.
// The timestamp update uses a database condition shared by every store instance.
func (s *Store) Resolve(ctx context.Context, plain string) (Account, string, string, error) {
	var a Account
	var scope, id, created string
	var lastUsed, expires, renewed sql.NullString
	var kind, tokenCreated string
	err := s.read.QueryRowContext(ctx, `SELECT a.id, a.created_at, a.status, coalesce(a.apple_sub, ''), coalesce(a.email, ''), t.scope, t.id, t.last_used_at, t.kind, t.created_at, t.expires_at, t.renewed_at
        FROM tokens t JOIN accounts a ON a.id = t.account_id
        WHERE t.hash = ? AND t.revoked_at IS NULL AND a.status = 'active'`, secretHash(plain)).
		Scan(&a.ID, &created, &a.Status, &a.AppleSub, &a.Email, &scope, &id, &lastUsed, &kind, &tokenCreated, &expires, &renewed)
	if err != nil {
		return Account{}, "", "", ErrUnauthorized
	}
	a.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return Account{}, "", "", ErrUnauthorized
	}
	now := s.now()
	if !tokenUnexpired(kind, tokenCreated, expires, now) {
		return Account{}, "", "", ErrUnauthorized
	}
	if !lastUsed.Valid || lastUsed.String < stamp(now.Add(-time.Minute)) || webRenewalDue(kind, tokenCreated, renewed, now) {
		s.touchToken(ctx, id, now)
	}
	return a, scope, id, nil
}

func (s *Store) touchToken(ctx context.Context, id string, now time.Time) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err = renewWebToken(ctx, tx, id, now); err != nil {
		return
	}
	_, err = tx.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ?
        AND revoked_at IS NULL AND account_id IN (SELECT id FROM accounts WHERE status = 'active')
        AND (last_used_at IS NULL OR last_used_at < ?)`, stamp(now), id, stamp(now.Add(-time.Minute)))
	if err == nil {
		_ = tx.Commit()
	}
}

// RevokeToken scopes the mutation to its account and preserves the first time.
func (s *Store) RevokeToken(ctx context.Context, accountID, tokenID string) error {
	if l := s.lifecycle.Load(); l != nil {
		return l.RevokeToken(ctx, accountID, tokenID)
	}
	return s.revokeToken(ctx, accountID, tokenID)
}

func (s *Store) revokeToken(ctx context.Context, accountID, tokenID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = coalesce(revoked_at, ?)
        WHERE id = ? AND account_id = ?`, stamp(s.now()), tokenID, accountID)
	return affected(res, err, ErrNotFound)
}

func (s *Store) ListTokens(ctx context.Context, accountID string) ([]Token, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, account_id, name, kind, scope, created_at, last_used_at, revoked_at, expires_at
        FROM tokens WHERE account_id = ? ORDER BY created_at, id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Token{}
	for rows.Next() {
		var t Token
		var created string
		var used, revoked, expires sql.NullString
		if err = rows.Scan(&t.ID, &t.AccountID, &t.Name, &t.Kind, &t.Scope, &created, &used, &revoked, &expires); err != nil {
			return nil, err
		}
		if t.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, err
		}
		if t.LastUsedAt, err = optionalTime(used); err != nil {
			return nil, err
		}
		if t.RevokedAt, err = optionalTime(revoked); err != nil {
			return nil, err
		}
		if t.ExpiresAt, err = optionalTime(expires); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func optionalTime(v sql.NullString) (*time.Time, error) {
	if !v.Valid {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	return &t, err
}

const codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func validPurpose(purpose string) bool { return purpose == PurposeWeb || purpose == PurposeTelegram }

func (s *Store) CreateLinkCode(ctx context.Context, accountID, purpose string) (string, error) {
	if l := s.lifecycle.Load(); l != nil {
		var code string
		err := l.withAccount(ctx, accountID, func() (err error) {
			code, err = s.createLinkCode(ctx, accountID, purpose)
			return err
		})
		return code, err
	}
	return s.createLinkCode(ctx, accountID, purpose)
}

func (s *Store) createLinkCode(ctx context.Context, accountID, purpose string) (string, error) {
	if !validPurpose(purpose) {
		return "", ErrInvalid
	}
	var code [8]byte
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			return "", err
		}
		code[i] = codeAlphabet[n.Int64()]
	}
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO link_codes(code_hash, account_id, purpose, created_at, expires_at)
        SELECT ?, id, ?, ?, ? FROM accounts WHERE id = ? AND status = 'active'`,
		secretHash(string(code[:])), purpose, stamp(now), stamp(now.Add(10*time.Minute)), accountID)
	if err = affected(res, err, ErrInactive); err != nil {
		return "", err
	}
	return string(code[:]), nil
}

func consumeCode(ctx context.Context, tx *sql.Tx, code, purpose string, now time.Time) (Account, error) {
	if !validPurpose(purpose) {
		return Account{}, ErrCode
	}
	var accountID string
	err := tx.QueryRowContext(ctx, `UPDATE link_codes SET used_at = ?
        WHERE code_hash = ? AND purpose = ? AND used_at IS NULL AND expires_at > ?
        AND account_id IN (SELECT id FROM accounts WHERE status = 'active') RETURNING account_id`,
		stamp(now), secretHash(code), purpose, stamp(now)).Scan(&accountID)
	if err != nil {
		return Account{}, ErrCode
	}
	return scanAccount(tx.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = ?", accountID))
}

// RedeemLinkCode consumes a code. Use the specialized methods for linked writes.
func (s *Store) RedeemLinkCode(ctx context.Context, code, purpose string) (Account, error) {
	if l := s.lifecycle.Load(); l != nil {
		var account Account
		err := l.withCode(ctx, code, purpose, func() (err error) {
			account, err = s.redeemLinkCode(ctx, code, purpose)
			return err
		})
		return account, err
	}
	return s.redeemLinkCode(ctx, code, purpose)
}

func (s *Store) redeemLinkCode(ctx context.Context, code, purpose string) (Account, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	a, err := consumeCode(ctx, tx, code, purpose, s.now())
	if err != nil {
		return Account{}, err
	}
	if err = tx.Commit(); err != nil {
		return Account{}, err
	}
	return a, nil
}

// RedeemWebCode consumes the code and creates its web token in one transaction.
// The caller chooses the web session scope through its server policy.
func (s *Store) RedeemWebCode(ctx context.Context, code, name, scope string, lifetime ...time.Duration) (Token, string, error) {
	if l := s.lifecycle.Load(); l != nil {
		var token Token
		var plain string
		err := l.withCode(ctx, code, PurposeWeb, func() (err error) {
			token, plain, err = s.redeemWebCode(ctx, code, name, scope, lifetime...)
			return err
		})
		return token, plain, err
	}
	return s.redeemWebCode(ctx, code, name, scope, lifetime...)
}

func (s *Store) redeemWebCode(ctx context.Context, code, name, scope string, lifetime ...time.Duration) (Token, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Token{}, "", err
	}
	defer tx.Rollback()
	now := s.now()
	a, err := consumeCode(ctx, tx, code, PurposeWeb, now)
	if err != nil {
		return Token{}, "", err
	}
	token, plain, err := createToken(ctx, tx, a.ID, name, KindWeb, scope, now, lifetime...)
	if err != nil {
		return Token{}, "", err
	}
	if err = tx.Commit(); err != nil {
		return Token{}, "", err
	}
	return token, plain, nil
}

// RedeemTelegramCode replaces the user's link and consumes the code atomically.
func (s *Store) RedeemTelegramCode(ctx context.Context, code string, userID int64) (Account, error) {
	if l := s.lifecycle.Load(); l != nil {
		return l.redeemTelegramCode(ctx, code, userID)
	}
	return s.redeemTelegramCode(ctx, code, userID)
}

func (s *Store) redeemTelegramCode(ctx context.Context, code string, userID int64) (Account, error) {
	if userID <= 0 {
		return Account{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	now := s.now()
	a, err := consumeCode(ctx, tx, code, PurposeTelegram, now)
	if err != nil {
		return Account{}, err
	}
	err = setTelegramLink(ctx, tx, userID, a.ID, now)
	if err != nil {
		return Account{}, err
	}
	if err = tx.Commit(); err != nil {
		return Account{}, err
	}
	return a, nil
}

func (s *Store) ResolveTelegram(ctx context.Context, userID int64) (Account, error) {
	a, err := scanAccount(s.read.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM accounts
        WHERE id = (SELECT account_id FROM telegram_links WHERE telegram_user_id = ?) AND status = 'active'`, userID))
	if err != nil {
		return Account{}, ErrUnauthorized
	}
	return a, nil
}

func (s *Store) UnlinkTelegram(ctx context.Context, accountID string, userID int64) error {
	if l := s.lifecycle.Load(); l != nil {
		unlock, err := l.lockTelegram(ctx, userID)
		if err != nil {
			return err
		}
		defer unlock()
		return l.withAccount(ctx, accountID, func() error { return s.unlinkTelegram(ctx, accountID, userID) })
	}
	return s.unlinkTelegram(ctx, accountID, userID)
}

func (s *Store) unlinkTelegram(ctx context.Context, accountID string, userID int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM telegram_links WHERE account_id = ? AND telegram_user_id = ?", accountID, userID)
	return err
}

// CreateToken commits token creation using this lease's original credential.
// It finishes the lease even when authorization or creation fails.
func (lease *Lease) CreateToken(name, kind, scope string, lifetime ...time.Duration) (Token, string, error) {
	var token Token
	var plain string
	err := lease.Commit(func(ctx context.Context) (err error) {
		token, plain, err = lease.lifecycle.store.createToken(ctx, lease.accountID, name, kind, scope, lifetime...)
		return err
	})
	if err != nil {
		return Token{}, "", err
	}
	return token, plain, nil
}

// CreateToken admits and commits a request from creatingTokenID.
// Use Lease.CreateToken when admission preceded body parsing or other work.
func (l *Lifecycle) CreateToken(ctx context.Context, accountID, creatingTokenID, name, kind, scope string, lifetime ...time.Duration) (Token, string, error) {
	lease, err := l.Begin(ctx, accountID, creatingTokenID)
	if err != nil {
		return Token{}, "", err
	}
	defer lease.Done()
	return lease.CreateToken(name, kind, scope, lifetime...)
}
