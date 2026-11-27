package accounts

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"time"
)

// ErrDrainTimeout leaves the account inaccessible and deletion cleanup pending.
var ErrDrainTimeout = errors.New("accounts: lifecycle drain incomplete")

// Lifecycle serializes account commits and authorization changes.
// One server owns the database. All domain writers must use a Lease.
// Initialize it before sharing the Store with handlers or workers.
type Lifecycle struct {
	owner        *Owner
	pending      accountBarrier
	store        *Store
	epoch        int64
	drainTimeout time.Duration
	accounts     sync.Map
	telegram     sync.Map
}

type accountBarrier struct {
	gate   chan struct{}
	mu     sync.Mutex
	leases map[*Lease]struct{}
}

type commitContextKey struct{}

// A synchronous callback can reuse its lock for account-control writes.
func (l *Lifecycle) lockAccount(ctx context.Context, accountID string) (func(), error) {
	release, err := l.owner.retain()
	if err != nil {
		return nil, err
	}
	unlock, err := l.lockAccountInner(ctx, accountID)
	if err != nil {
		release()
		return nil, err
	}
	return func() { unlock(); release() }, nil
}

func (l *Lifecycle) lockAccountInner(ctx context.Context, accountID string) (func(), error) {
	if lease, ok := ctx.Value(commitContextKey{}).(*Lease); ok {
		if lease.lifecycle != l || lease.accountID != accountID {
			return nil, ErrInvalid
		}
		lease.mu.Lock()
		active := lease.committing && !lease.finished
		lease.mu.Unlock()
		if !active {
			return nil, ErrInvalid
		}
		return func() {}, nil
	}
	b := l.barrier(accountID)
	if err := b.lock(ctx); err != nil {
		return nil, err
	}
	return b.unlock, nil
}

func (l *Lifecycle) withAccount(ctx context.Context, accountID string, fn func() error) error {
	unlock, err := l.lockAccount(ctx, accountID)
	if err != nil {
		return err
	}
	defer unlock()
	if err = l.owns(ctx); err != nil {
		return err
	}
	return fn()
}

// LifecycleState survives removal of the account's data directory.
// Generation identifies accepted work. CleanupPending requires caller teardown.
type LifecycleState struct {
	Status         string
	Generation     int64
	CleanupPending bool
}

// NewLifecycle enables coordination on s. A repeat call returns its coordinator.
// The owner must hold the lock for the directory containing accounts.sqlite.
// The positive timeout bounds draining after the status transaction commits.
func NewLifecycle(ctx context.Context, s *Store, owner *Owner, drainTimeout time.Duration) (*Lifecycle, error) {
	if s == nil || owner == nil || drainTimeout <= 0 {
		return nil, ErrInvalid
	}
	release, err := owner.retain()
	if err != nil {
		return nil, err
	}
	defer release()
	root, err := filepath.EvalSymlinks(filepath.Dir(s.path))
	if err != nil {
		return nil, err
	}
	if root != owner.root || filepath.Base(s.path) != "accounts.sqlite" {
		return nil, ErrInvalid
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.lifecycle != nil && owner.lifecycle.store != s {
		return nil, ErrCoordinator
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if l := s.lifecycle.Load(); l != nil {
		if l.owner != owner {
			return nil, ErrCoordinator
		}
		return l, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, lifecycleSchema); err != nil {
		return nil, err
	}
	if err = migrateConfirmationAdmissions(ctx, tx); err != nil {
		return nil, err
	}
	l := &Lifecycle{store: s, owner: owner, drainTimeout: drainTimeout, pending: accountBarrier{gate: make(chan struct{}, 1)}}
	if err = tx.QueryRowContext(ctx, "SELECT epoch FROM lifecycle_owner WHERE id = 1").Scan(&l.epoch); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// Retry the scrub on every startup, including after an interrupted cleanup.
	if err = truncateWAL(ctx, s.db); err != nil {
		return nil, err
	}
	owner.lifecycle = l
	s.lifecycle.Store(l)
	return l, nil
}

func (l *Lifecycle) barrier(id string) *accountBarrier {
	if b, ok := l.accounts.Load(id); ok {
		return b.(*accountBarrier)
	}
	b := &accountBarrier{gate: make(chan struct{}, 1), leases: make(map[*Lease]struct{})}
	actual, _ := l.accounts.LoadOrStore(id, b)
	return actual.(*accountBarrier)
}

func (b *accountBarrier) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case b.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			b.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *accountBarrier) unlock() { <-b.gate }

func (l *Lifecycle) owns(ctx context.Context) error {
	var epoch int64
	if err := l.store.read.QueryRowContext(ctx, "SELECT epoch FROM lifecycle_owner WHERE id = 1").Scan(&epoch); err != nil || epoch != l.epoch {
		return ErrUnauthorized
	}
	return nil
}

// State reads control metadata without taking the writer connection.
// Read it before opening files or reconciling durable work after restart.
func (l *Lifecycle) State(ctx context.Context, accountID string) (LifecycleState, error) {
	var state LifecycleState
	err := l.store.read.QueryRowContext(ctx, `SELECT a.status, coalesce(c.generation, 1), coalesce(c.cleanup_pending, 0)
		FROM accounts a LEFT JOIN account_lifecycle c ON c.account_id = a.id WHERE a.id = ?`, accountID).
		Scan(&state.Status, &state.Generation, &state.CleanupPending)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return state, err
}

func (l *Lifecycle) authorize(ctx context.Context, accountID, tokenID string) (int64, error) {
	var generation int64
	if tokenID == "principal:telegram" || tokenID == "principal:owner" {
		err := l.store.read.QueryRowContext(ctx, `SELECT coalesce(c.generation, 1)
			FROM accounts a LEFT JOIN account_lifecycle c ON c.account_id = a.id
			JOIN lifecycle_owner o ON o.id = 1
			WHERE a.id = ? AND a.status = 'active' AND coalesce(c.cleanup_pending, 0) = 0 AND o.epoch = ?`, accountID, l.epoch).Scan(&generation)
		if err != nil {
			return 0, ErrUnauthorized
		}
		return generation, nil
	}
	var kind, created string
	var expires sql.NullString
	err := l.store.read.QueryRowContext(ctx, `SELECT coalesce(c.generation, 1), t.kind, t.created_at, t.expires_at
		FROM accounts a JOIN tokens t ON t.account_id = a.id
		LEFT JOIN account_lifecycle c ON c.account_id = a.id
		JOIN lifecycle_owner o ON o.id = 1
		WHERE a.id = ? AND a.status = 'active' AND t.id = ? AND t.revoked_at IS NULL AND o.epoch = ?`,
		accountID, tokenID, l.epoch).Scan(&generation, &kind, &created, &expires)
	if err != nil || !tokenUnexpired(kind, created, expires, l.store.now()) {
		return 0, ErrUnauthorized
	}
	return generation, nil
}

// Lease registers cancellable work. Only Commit authorizes domain writes.
// Call Done when work stops using account files, even if Commit is never called.
type Lease struct {
	lifecycle            *Lifecycle
	barrier              *accountBarrier
	accountID, tokenID   string
	generation           int64
	ctx                  context.Context
	cancel               context.CancelFunc
	mu                   sync.Mutex
	committing, finished bool
	done                 chan struct{}
	telegramLink         *telegramIdentity
}

// Begin rechecks the original token under the account lock.
// The lease retains no lock during model work. Commit takes the lock again.
func (l *Lifecycle) Begin(ctx context.Context, accountID, tokenID string) (*Lease, error) {
	if tokenID == "principal:owner" || tokenID == "principal:telegram" {
		return nil, ErrUnauthorized
	}
	return l.begin(ctx, accountID, tokenID, 0)
}

// BeginPrincipal admits trusted owner or Telegram work without a token.
// Telegram recovery must pass the generation stored when the job was accepted.
func (l *Lifecycle) BeginPrincipal(ctx context.Context, accountID, kind string, generation int64) (*Lease, error) {
	if (kind != "owner" && kind != "telegram") || generation < 0 || (kind == "telegram" && generation == 0) {
		return nil, ErrUnauthorized
	}
	return l.begin(ctx, accountID, "principal:"+kind, generation)
}

// BeginGeneration rejects durable work accepted in a different generation.
// Use the stored generation on recovery; never substitute the current value.
func (l *Lifecycle) BeginGeneration(ctx context.Context, accountID, tokenID string, generation int64) (*Lease, error) {
	if generation <= 0 || tokenID == "principal:owner" || tokenID == "principal:telegram" {
		return nil, ErrUnauthorized
	}
	return l.begin(ctx, accountID, tokenID, generation)
}

func (l *Lifecycle) begin(ctx context.Context, accountID, tokenID string, expected int64, link ...telegramIdentity) (*Lease, error) {
	release, err := l.owner.retain()
	if err != nil {
		return nil, err
	}
	defer release()
	if !accountIDPattern.MatchString(accountID) || tokenID == "" {
		return nil, ErrUnauthorized
	}
	b := l.barrier(accountID)
	if err := b.lock(ctx); err != nil {
		return nil, ErrUnauthorized
	}
	defer b.unlock()
	generation, err := l.authorize(ctx, accountID, tokenID)
	if err != nil || (expected != 0 && generation != expected) {
		return nil, ErrUnauthorized
	}
	if len(link) != 0 {
		if err := l.store.checkTelegramLink(ctx, link[0].userID, accountID, link[0].linkedAt); err != nil {
			return nil, err
		}
	}
	leaseCtx, cancel := context.WithCancel(ctx)
	lease := &Lease{lifecycle: l, barrier: b, accountID: accountID, tokenID: tokenID, generation: generation, ctx: leaseCtx, cancel: cancel, done: make(chan struct{})}
	if len(link) != 0 {
		lease.telegramLink = &link[0]
	}
	b.mu.Lock()
	b.leases[lease] = struct{}{}
	b.mu.Unlock()
	return lease, nil
}

func (lease *Lease) Context() context.Context { return lease.ctx }
func (lease *Lease) Generation() int64        { return lease.generation }

// Commit holds the account lock through fn and finishes the lease on return.
// Pass its context to the domain transaction and keep the callback synchronous.
// Do not call Disable, Enable, Delete or Telegram transitions from fn.
func (lease *Lease) Commit(fn func(context.Context) error) error {
	release, err := lease.lifecycle.owner.retain()
	if err != nil {
		lease.Done()
		return err
	}
	defer release()
	if fn == nil {
		return ErrInvalid
	}
	if err := lease.barrier.lock(lease.ctx); err != nil {
		lease.Done()
		return ErrUnauthorized
	}
	defer lease.barrier.unlock()
	lease.mu.Lock()
	if lease.finished || lease.committing {
		lease.mu.Unlock()
		return ErrUnauthorized
	}
	lease.committing = true
	lease.mu.Unlock()
	defer func() {
		lease.mu.Lock()
		lease.committing = false
		lease.mu.Unlock()
		lease.Done()
	}()
	generation, err := lease.lifecycle.authorize(lease.ctx, lease.accountID, lease.tokenID)
	if err != nil || generation != lease.generation {
		return ErrUnauthorized
	}
	if link := lease.telegramLink; link != nil {
		if err := lease.lifecycle.store.checkTelegramLink(lease.ctx, link.userID, lease.accountID, link.linkedAt); err != nil {
			return err
		}
	}
	return fn(context.WithValue(lease.ctx, commitContextKey{}, lease))
}

// Done is idempotent. A running Commit remains registered until fn returns.
func (lease *Lease) Done() {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	lease.cancel()
	if lease.finished || lease.committing {
		return
	}
	lease.finished = true
	b := lease.barrier
	b.mu.Lock()
	delete(b.leases, lease)
	close(lease.done)
	b.mu.Unlock()
}

func advanceGeneration(ctx context.Context, tx *sql.Tx, id string, cleanup bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO account_lifecycle(account_id, generation, cleanup_pending) VALUES (?, 2, ?)
		ON CONFLICT(account_id) DO UPDATE SET generation = generation + 1,
		cleanup_pending = max(cleanup_pending, excluded.cleanup_pending)`, id, cleanup)
	return err
}

func (b *accountBarrier) snapshot() []*Lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	leases := make([]*Lease, 0, len(b.leases))
	for lease := range b.leases {
		leases = append(leases, lease)
	}
	return leases
}

func (l *Lifecycle) drain(ctx context.Context, leases []*Lease) error {
	// Signal uncommitted work immediately, as required by the turn protocol.
	for _, lease := range leases {
		lease.cancel()
	}
	drainCtx, cancel := context.WithTimeout(ctx, l.drainTimeout)
	defer cancel()
	for _, lease := range leases {
		select {
		case <-lease.done:
			continue
		default:
		}
		select {
		case <-lease.done:
		case <-drainCtx.Done():
			return errors.Join(ErrDrainTimeout, drainCtx.Err())
		}
	}
	return nil
}

// Disable marks and advances the generation before cancelling and draining work.
// A drain error does not roll back the status change.
func (l *Lifecycle) Disable(ctx context.Context, accountID string) error {
	release, err := l.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	b := l.barrier(accountID)
	if err := b.lock(ctx); err != nil {
		return err
	}
	err = l.owns(ctx)
	if err == nil {
		err = l.disable(ctx, accountID)
	}
	leases := b.snapshot()
	b.unlock()
	if err != nil {
		return err
	}
	return l.drain(ctx, leases)
}

func (l *Lifecycle) disable(ctx context.Context, accountID string) error {
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = setStatusTx(ctx, tx, accountID, StatusDisabled); err != nil {
		return err
	}
	return tx.Commit()
}

// Enable advances the generation. Old work cannot resume.
func (l *Lifecycle) Enable(ctx context.Context, accountID string) error {
	release, err := l.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	b := l.barrier(accountID)
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	if err := l.owns(ctx); err != nil {
		return err
	}
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = setStatusTx(ctx, tx, accountID, StatusActive); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeToken shares the commit lock and cancels work using that token.
func (l *Lifecycle) RevokeToken(ctx context.Context, accountID, tokenID string) error {
	b := l.barrier(accountID)
	unlock, err := l.lockAccount(ctx, accountID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := l.owns(ctx); err != nil {
		return err
	}
	if err := l.store.revokeToken(ctx, accountID, tokenID); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for lease := range b.leases {
		if lease.tokenID == tokenID {
			lease.cancel()
		}
	}
	return nil
}

// Delete marks credentials and cleanup atomically, then drains account work.
// A drain timeout returns both the handle and ErrDrainTimeout.
// A failure before marking returns no handle. Finish teardown through the handle.
func (l *Lifecycle) Delete(ctx context.Context, accountID string) (*Cleanup, error) {
	id, err := l.deleteAccount(ctx, accountID)
	if err != nil && !errors.Is(err, ErrDrainTimeout) {
		return nil, err
	}
	return &Cleanup{lifecycle: l, AccountID: accountID, AppleRevocationID: id}, err
}

func (l *Lifecycle) deleteAccount(ctx context.Context, accountID string) (int64, error) {
	release, err := l.owner.retain()
	if err != nil {
		return 0, err
	}
	defer release()
	if ctx.Value(commitContextKey{}) != nil {
		return 0, ErrInvalid
	}
	b := l.barrier(accountID)
	if err := b.lock(ctx); err != nil {
		return 0, err
	}
	var id int64
	err = l.owns(ctx)
	if err == nil {
		id, err = l.store.deleteAccountTransaction(ctx, accountID, true)
	}
	leases := b.snapshot()
	b.unlock()
	if err != nil {
		return 0, err
	}
	return id, l.drain(ctx, leases)
}

// Cleanup drains again, confirms deletion under the lock, then calls fn.
// fn closes services and removes files. It must tolerate retries after a crash.
// A timeout or callback error leaves cleanup pending and never permits teardown.
func (l *Lifecycle) Cleanup(ctx context.Context, accountID string, fn func(context.Context) error) error {
	release, err := l.owner.retain()
	if err != nil {
		return err
	}
	defer release()
	if fn == nil || ctx.Value(commitContextKey{}) != nil {
		return ErrInvalid
	}
	b := l.barrier(accountID)
	state, err := l.State(ctx, accountID)
	if err != nil {
		return err
	}
	if state.Status != StatusDeleted {
		return ErrInactive
	}
	if err = l.drain(ctx, b.snapshot()); err != nil {
		return err
	}
	if err = b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	if err = l.owns(ctx); err != nil {
		return err
	}
	state, err = l.State(ctx, accountID)
	if err != nil {
		return err
	}
	if state.Status != StatusDeleted {
		return ErrInactive
	}
	if !state.CleanupPending {
		return nil
	}
	if err = fn(ctx); err != nil {
		return err
	}
	return l.store.completeCleanup(ctx, accountID)
}

func (l *Lifecycle) codeAccount(ctx context.Context, code, purpose string) (string, error) {
	var id string
	err := l.store.read.QueryRowContext(ctx, `SELECT account_id FROM link_codes
		WHERE code_hash = ? AND purpose = ? AND used_at IS NULL AND expires_at > ?`,
		secretHash(code), purpose, stamp(l.store.now())).Scan(&id)
	if err != nil {
		return "", ErrCode
	}
	return id, nil
}

func (l *Lifecycle) withCode(ctx context.Context, code, purpose string, fn func() error) error {
	id, err := l.codeAccount(ctx, code, purpose)
	if err != nil {
		return err
	}
	return l.withAccount(ctx, id, fn)
}

// Link changes take the user lock before ordered account locks.
func (l *Lifecycle) lockTelegram(ctx context.Context, userID int64) (func(), error) {
	if ctx.Value(commitContextKey{}) != nil {
		return nil, ErrInvalid
	}
	value, _ := l.telegram.LoadOrStore(userID, &accountBarrier{gate: make(chan struct{}, 1)})
	b := value.(*accountBarrier)
	if err := b.lock(ctx); err != nil {
		return nil, err
	}
	return b.unlock, nil
}

func (l *Lifecycle) redeemTelegramCode(ctx context.Context, code string, userID int64) (Account, error) {
	if userID <= 0 {
		return Account{}, ErrInvalid
	}
	unlock, err := l.lockTelegram(ctx, userID)
	if err != nil {
		return Account{}, err
	}
	defer unlock()
	id, err := l.codeAccount(ctx, code, PurposeTelegram)
	if err != nil {
		return Account{}, err
	}
	var oldID string
	err = l.store.read.QueryRowContext(ctx, "SELECT account_id FROM telegram_links WHERE telegram_user_id = ?", userID).Scan(&oldID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Account{}, err
	}
	ids := []string{id}
	if oldID != "" && oldID != id {
		if oldID < id {
			ids = []string{oldID, id}
		} else {
			ids = []string{id, oldID}
		}
	}
	for _, accountID := range ids {
		unlock, err := l.lockAccount(ctx, accountID)
		if err != nil {
			return Account{}, err
		}
		defer unlock()
	}
	if err = l.owns(ctx); err != nil {
		return Account{}, err
	}
	return l.store.redeemTelegramCode(ctx, code, userID)
}

func setStatusTx(ctx context.Context, tx *sql.Tx, accountID, status string) error {
	res, err := tx.ExecContext(ctx, "UPDATE accounts SET status = ? WHERE id = ? AND status <> 'deleted'", status, accountID)
	if err = affected(res, err, ErrInactive); err != nil {
		return err
	}
	return advanceGeneration(ctx, tx, accountID, false)
}

// BindAppleSub binds an unbound identity and advances its generation atomically.
func (l *Lifecycle) BindAppleSub(ctx context.Context, accountID, sub string) error {
	return l.withAccount(ctx, accountID, func() error { return l.store.bindAppleSub(ctx, accountID, sub) })
}
