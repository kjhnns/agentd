package accounts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math/big"
	"time"
)

var ErrInvite = errors.New("accounts: invalid invite code")

// CreateInvites returns plaintext codes once. All n hashes commit together.
func (s *Store) CreateInvites(ctx context.Context, n int) ([]string, error) {
	if n <= 0 {
		return nil, ErrInvalid
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	codes := make([]string, 0, n)
	for i := 0; i < n; i++ {
		code := make([]byte, 12)
		for j := range code {
			v, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
			if err != nil {
				return nil, err
			}
			code[j] = codeAlphabet[v.Int64()]
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO invites(code_hash, created_at) VALUES (?, ?)", secretHash(string(code)), stamp(s.now())); err != nil {
			return nil, err
		}
		codes = append(codes, string(code))
	}
	if err = commitInvite(tx, conn); err != nil {
		return nil, err
	}
	return codes, nil
}

// SignInAppleWithInvite accepts a verified subject, never an unverified JWT.
// Known active subjects need no invite. Email never selects an account.
func (s *Store) SignInAppleWithInvite(ctx context.Context, sub, email, code string) (Account, error) {
	if sub == "" {
		return Account{}, ErrInvalid
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return Account{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	a, err := scanAccount(tx.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE apple_sub = ?", sub))
	if err == nil {
		if a.Status != StatusActive {
			return Account{}, ErrInactive
		}
		return a, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Account{}, err
	}
	var used sql.NullString
	if err = tx.QueryRowContext(ctx, "SELECT used_by_sub FROM invites WHERE code_hash = ?", secretHash(code)).Scan(&used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Account{}, ErrInvite
		}
		return Account{}, err
	}
	if used.Valid {
		return Account{}, ErrInvite
	}
	if _, err = tx.ExecContext(ctx, "UPDATE invites SET used_by_sub = ?, used_at = ? WHERE code_hash = ?", sub, stamp(s.now()), secretHash(code)); err != nil {
		return Account{}, err
	}
	a, err = newAccount(s.now(), sub, email)
	if err != nil {
		return Account{}, err
	}
	if err = insertAccount(ctx, tx, a); err != nil {
		return Account{}, err
	}
	if err = commitInvite(tx, conn); err != nil {
		return Account{}, err
	}
	return a, nil
}

// SQLite may leave a transaction open after a failed deferred constraint check.
// database/sql has already finished its Tx, so roll back on the pinned connection.
func commitInvite(tx *sql.Tx, conn *sql.Conn) error {
	err := tx.Commit()
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, rollbackErr := conn.ExecContext(ctx, "ROLLBACK"); rollbackErr != nil {
			// Never return a connection with uncertain transaction state to the writer.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
	return err
}
