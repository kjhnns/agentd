// Package accounts stores Fuel account identities and credentials.
// Callers opt in by opening the store; this package registers no routes.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrUnauthorized = errors.New("accounts: unauthorized")
	ErrNotFound     = errors.New("accounts: not found")
	ErrConflict     = errors.New("accounts: identity already bound")
	ErrInactive     = errors.New("accounts: account is not active")
	ErrInvalid      = errors.New("accounts: invalid input")
	ErrCode         = errors.New("accounts: invalid link code")
	ErrQuota        = errors.New("accounts: quota exhausted")
)

const (
	StatusActive    = "active"
	StatusDisabled  = "disabled"
	StatusDeleted   = "deleted"
	KindApp         = "app"
	KindAPI         = "api"
	KindWeb         = "web"
	ScopeFull       = "full"
	ScopeRead       = "read"
	PurposeWeb      = "web"
	PurposeTelegram = "telegram"
)

var accountIDPattern = regexp.MustCompile(`^ac_[0-9a-f]{20}$`)

type Account struct {
	ID        string
	CreatedAt time.Time
	Status    string
	AppleSub  string
	Email     string `json:"-"`
}

// Store serializes local writes. SQLite also serializes independent processes.
type Store struct {
	path        string
	db          *sql.DB
	read        *sql.DB
	now         func() time.Time
	lifecycleMu sync.Mutex
	lifecycle   atomic.Pointer[Lifecycle]
}

// Open opens the accounts.sqlite path supplied by the caller and migrates it.
// New directories use mode 0700 and a new database uses mode 0600.
func Open(path string) (*Store, error) {
	if path == "" || path == ":memory:" {
		return nil, ErrInvalid
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	q := url.Values{}
	for _, p := range []string{"busy_timeout(5000)", "foreign_keys(ON)", "synchronous(FULL)", "journal_mode(WAL)", "secure_delete(ON)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{path: path, db: db, now: time.Now}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mode string
	var foreignKeys int
	if err = db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err == nil && mode != "wal" {
		err = fmt.Errorf("accounts: WAL unavailable: %s", mode)
	}
	if err == nil {
		err = db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys)
		if err == nil && foreignKeys != 1 {
			err = errors.New("accounts: foreign keys unavailable")
		}
	}
	if err == nil {
		err = s.migrate(ctx)
	}
	if err == nil {
		readQuery := url.Values{"mode": {"ro"}}
		for _, p := range []string{"foreign_keys(ON)", "query_only(ON)", "busy_timeout(5000)"} {
			readQuery.Add("_pragma", p)
		}
		u.RawQuery = readQuery.Encode()
		s.read, err = sql.Open("sqlite", u.String())
		if err == nil {
			err = s.read.PingContext(ctx)
		}
	}
	if err != nil {
		if s.read != nil {
			s.read.Close()
		}
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return errors.Join(s.read.Close(), s.db.Close()) }

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func randomHex(prefix string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

func secretHash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

func AccountDir(root, id string) (string, error) {
	if !accountIDPattern.MatchString(id) {
		return "", ErrInvalid
	}
	return filepath.Join(root, "accounts", id), nil
}

type scanner interface{ Scan(...any) error }

const accountColumns = `id, created_at, status, coalesce(apple_sub, ''), ''`

func scanAccount(row scanner) (Account, error) {
	var a Account
	var created string
	err := row.Scan(&a.ID, &created, &a.Status, &a.AppleSub, &a.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err == nil && created != "" {
		a.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	}
	return a, err
}

func (s *Store) GetAccount(ctx context.Context, id string) (Account, error) {
	return scanAccount(s.read.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = ? AND created_at <> ''", id))
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE created_at <> '' ORDER BY created_at, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func newAccount(now time.Time, sub, email string) (Account, error) {
	id, err := randomHex("ac_", 10)
	return Account{ID: id, CreatedAt: now.UTC(), Status: StatusActive, AppleSub: sub}, err
}

func insertAccount(ctx context.Context, tx *sql.Tx, a Account) error {
	var sub any
	if a.AppleSub != "" {
		sub = a.AppleSub
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO accounts(id, created_at, status, apple_sub, email) VALUES (?, ?, ?, ?, ?)",
		a.ID, stamp(a.CreatedAt), a.Status, sub, "")
	return err
}

func (s *Store) CreateAccount(ctx context.Context, email string) (Account, error) {
	a, err := newAccount(s.now(), "", email)
	if err != nil {
		return Account{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	if err = insertAccount(ctx, tx, a); err != nil {
		return Account{}, err
	}
	if err = tx.Commit(); err != nil {
		return Account{}, err
	}
	return a, nil
}

// SignInApple accepts a verified subject and ignores email.
// Completed deletions release the subject for a new signup.
func (s *Store) SignInApple(ctx context.Context, sub, email string) (Account, error) {
	if sub == "" {
		return Account{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	a, err := scanAccount(tx.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE apple_sub = ?", sub))
	if errors.Is(err, ErrNotFound) {
		a, err = newAccount(s.now(), sub, email)
		if err == nil {
			err = insertAccount(ctx, tx, a)
		}
	}
	if err != nil {
		return Account{}, err
	}
	if a.Status != StatusActive {
		return Account{}, ErrInactive
	}
	if err = tx.Commit(); err != nil {
		return Account{}, err
	}
	return a, nil
}

// BindAppleSub refuses direct status writes. Use Lifecycle.BindAppleSub.
func (s *Store) BindAppleSub(ctx context.Context, accountID, sub string) error {
	return ErrCoordinator
}

func (s *Store) bindAppleSub(ctx context.Context, accountID, sub string) error {
	if sub == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = bindAppleSubTx(ctx, tx, accountID, sub); err != nil {
		return err
	}
	return tx.Commit()
}

func bindAppleSubTx(ctx context.Context, tx *sql.Tx, accountID, sub string) error {
	if sub == "" {
		return ErrInvalid
	}
	a, err := scanAccount(tx.QueryRowContext(ctx, "SELECT "+accountColumns+" FROM accounts WHERE id = ?", accountID))
	if err != nil {
		return err
	}
	if a.AppleSub != "" {
		return ErrConflict
	}
	if a.Status == StatusDeleted {
		return ErrInactive
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM accounts WHERE apple_sub = ?", sub).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "UPDATE accounts SET apple_sub = ? WHERE id = ?", sub, accountID); err != nil {
		return err
	}
	return advanceGeneration(ctx, tx, accountID, false)
}

// Disable refuses direct status writes. Use Lifecycle.Disable.
func (s *Store) Disable(ctx context.Context, id string) error {
	return ErrCoordinator
}

// Enable refuses direct status writes. Use Lifecycle.Enable.
func (s *Store) Enable(ctx context.Context, id string) error {
	return ErrCoordinator
}

func (s *Store) setStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE accounts SET status = ? WHERE id = ? AND status <> 'deleted'", status, id)
	return affected(res, err, ErrInactive)
}

func affected(res sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return missing
	}
	return nil
}
