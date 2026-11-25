// Package accounts stores Fuel identities and credentials in accounts.sqlite.
// It registers no routes and reads no daemon configuration. Call Open only when
// accounts_enabled is true. All account-data writers must use leases before
// enabling account mode. Existing HTTP handlers still need that integration.
//
// Open(path string) (*Store, error) opens the accounts.sqlite filename. It adds
// tables without rewriting existing rows or changing the existing schema version.
// It uses WAL, foreign keys, one writer connection and a separate read-only pool.
// Store.Close closes both pools. AccountDir(root, id string) (string, error)
// validates the account ID and returns root/accounts/<id>. It creates no files.
//
// AcquireOwner(root string) (*Owner, error) creates root/owner.lock and takes a
// nonblocking exclusive flock. ErrOwnerHeld means another handle or process owns
// the root. Never unlink or replace owner.lock. NewLifecycle(ctx, store, owner,
// drainTimeout) (*Lifecycle, error) requires that live Owner and root/accounts.sqlite.
// drainTimeout must be positive. Repeating with the same Store and Owner returns
// the same coordinator. Sharing an Owner across distinct Stores is refused.
// Only one owner process may serve requests or mutate account credentials.
// Non-owner processes use Submit and Wait for status changes.
//
// Initialize the coordinator before sharing the Store. Finish PendingCleanups
// before serving accounts. Read Lifecycle.State(ctx, accountID) (LifecycleState,
// error) before opening any account directory. LifecycleState contains Status,
// Generation and CleanupPending. Startup increments the owner epoch but preserves
// account generations. BeginGeneration requires the generation saved with durable
// work, so recovery can reconcile matching work without calling a model again.
// Stop traffic, finish file users and close services before Owner.Close. Close
// waits for executing coordinator operations before releasing flock. Old leases
// and old coordinators cannot authorize work after Close. Never call Owner.Close
// inside a coordinator operation. Store.Close does not release the Owner.
//
// Store.CreateAccount(ctx, email) (Account, error) creates an unbound identity.
// GetAccount(ctx, id) and ListAccounts(ctx) return Account metadata. Account has
// ID, CreatedAt, Status and AppleSub. Email stays empty and is omitted from JSON. StatusActive, StatusDisabled and
// StatusDeleted define status values. An account ID is ac_ plus 20 hex characters.
// SignInApple(ctx, sub, email) (Account, error) finds by verified subject or creates
// an account. Email arguments are ignored. Completed deletions permit a new signup.
// Callers enforce signup=open/closed; SignInApple itself allows unknown subjects.
//
// Store.CreateInvites(ctx, n) ([]string, error) requires n > 0 and returns all
// plaintext codes once after their hashes commit together. Each code has twelve
// characters from ABCDEFGHJKMNPQRSTUVWXYZ23456789. SignInAppleWithInvite(ctx, sub,
// email, code) (Account, error) redeems a code and inserts its account in one
// transaction. Known active subjects need no code and do not consume another one.
// A retry after a lost response finds the same account. Another subject cannot
// reuse the code. ErrInvite covers missing or spent codes; ErrInactive covers
// disabled/deleted subjects. Both sign-in methods require a verified subject.
//
// VerifyAppleIdentityToken(ctx, jwt, audience, keys, now, nonce...) (sub, email
// string, err error) verifies RS256, Apple issuer, audience, expiry, issuance and
// an optional nonce. Pass the request's expected nonce. KeySource exposes
// Key(context.Context, string) (*rsa.PublicKey, error). NewHTTPKeySource(transport)
// returns *HTTPKeySource with a 24-hour cache, one shared bounded fetch and a
// 60-second fetch cooldown. A nil transport uses the default transport.
// ErrAppleIdentity is the identity verification sentinel.
//
// Store.CreateToken(ctx, accountID, name, kind, scope, lifetime...) (Token, string, error)
// returns metadata and the plaintext credential once. It is a bootstrap primitive
// for verified sign-in or offline provisioning, not an authenticated token route.
// Token has ID, AccountID, Name, Kind, Scope, CreatedAt, LastUsedAt, RevokedAt and ExpiresAt.
// KindApp, KindAPI, KindWeb, ScopeFull and ScopeRead define accepted values.
// Resolve(ctx, plaintext) (Account, scope, tokenID, error) returns ErrUnauthorized
// for every credential/read failure. It may return a snapshot preceding a
// revocation; mutations must use a lease. Timestamp updates are best effort.
// ListTokens(ctx, accountID) ([]Token, error) returns metadata only.
// The optional lifetime is a time.Duration for KindWeb only. Omitted or zero
// means DefaultWebTokenLifetime (30 days). Negative or multiple values fail.
// App and API tokens retain no expiry. Web expiry slides on use at most once per
// 24 hours and never exceeds MaxWebTokenLifetime (90 days) from creation.
// Resolve and lease authorization reject expiry at the exact boundary, for every
// transport. Failed renewal writes do not fail an otherwise valid resolution.
// Older web rows without expires_at use 30 days from creation until renewed.
// Migration adds nullable metadata without rewriting those rows.
// Lease.CreateToken, Lifecycle.CreateToken and RedeemWebCode accept the same
// optional lifetime. These APIs use the existing account-mode configuration gate.
//
// Web token flow, after authenticating the browser-link confirmation:
//
//	token, plain, err := lease.CreateToken("browser", accounts.KindWeb, accounts.ScopeFull, 7*24*time.Hour)
//	if err != nil { return err }
//	return sendSessionCookie(plain, *token.ExpiresAt)
//
// Store.RevokeToken and Lifecycle.RevokeToken(ctx, accountID, tokenID) error
// scope revocation to the account. Use the owner's Store inside Lease.Commit for
// authenticated revocation. The HTTP layer enforces scope and no self-revocation.
//
// Lifecycle.Begin(ctx, accountID, tokenID) (*Lease, error) checks active status and
// the original token under the account lock. BeginGeneration adds a positive
// expected generation argument. Both return ErrUnauthorized on admission failure.
// Lease.Context() context.Context carries cancellation; Lease.Generation() int64
// identifies durable accepted work. Always defer Lease.Done(). Done is idempotent.
// It cannot release an executing Commit callback. Keep every account file user
// registered until it stops, including workers that never commit.
//
// Lease.Commit(func(context.Context) error) error rechecks the original token,
// account status, generation and owner epoch while holding the account lock.
// It holds the lock through the synchronous callback and then finishes the lease.
// It returns the callback's error without changing a known successful outcome.
// Use the callback context for all account-control writes. Do not retain that
// context or start asynchronous writes. Lock order is lifecycle, domain locks,
// domain transactions. Callers enforce route scopes, token kinds and linked-user
// identity checks. Commit provides authorization serialization, not a transaction
// across multiple databases; the domain callback must commit atomically itself.
//
// Lease.CreateToken(name, kind, scope) (Token, string, error) is the authenticated
// creation variant. It uses the lease's original token and finishes the lease.
// Lifecycle.CreateToken(ctx, accountID, creatingTokenID, name, kind, scope) is a
// convenience that begins and immediately commits that operation. A replacement
// token cannot rescue a request authenticated by a revoked token.
//
// Request flow, with caller-provided token and atomic domain callback:
//
//	account, scope, tokenID, err := store.Resolve(ctx, bearer)
//	if err != nil { return err }
//	if scope != accounts.ScopeFull { return forbidden }
//	lease, err := lifecycle.Begin(ctx, account.ID, tokenID)
//	if err != nil { return err }
//	defer lease.Done()
//	// Use lease.Context() for body/model work before committing.
//	return lease.Commit(func(commitCtx context.Context) error {
//	    return commitAccountData(commitCtx)
//	})
//
// Invite sign-in flow, after the caller selects signup=invite:
//
//	sub, email, err := accounts.VerifyAppleIdentityToken(ctx, jwt, audience, keys, time.Now(), nonce)
//	if err != nil { return err }
//	account, err := store.SignInAppleWithInvite(ctx, sub, email, inviteCode)
//	if err != nil { return err }
//	_, plain, err := store.CreateToken(ctx, account.ID, deviceName, accounts.KindApp, accounts.ScopeFull)
//	if err != nil { return err }
//	return sendSignIn(account.ID, plain)
//
// Lifecycle.Disable(ctx, accountID) error marks disabled and advances generation
// atomically, then cancels and drains old leases. Enable(ctx, accountID) error
// advances generation even if already active. BindAppleSub(ctx, accountID, sub)
// error binds only an unbound account to an unbound subject and advances generation
// atomically. Repeating a binding returns ErrConflict. Deleted accounts cannot
// enable or bind. Store.Disable, Enable, Delete and BindAppleSub always return
// ErrCoordinator; the names remain for source compatibility. No direct Store
// status write is allowed. Disable, Enable, Delete and Telegram transitions are
// forbidden inside Commit. Existing binding and credential callbacks reuse its
// lock when given its context.
//
// Lifecycle.Delete(ctx, accountID) (*Cleanup, error) is the admin deletion path.
// Lease.Delete() (*Cleanup, error) is the authenticated HTTP deletion path. It
// rechecks that request's original token and generation and finishes its own
// lease before draining others. Callers must first check full scope and app kind.
// Both atomically mark deleted, revoke tokens, remove links/open codes, advance
// generation and record cleanup pending. Apple identities keep a separate durable
// revocation obligation. Repeating deletion is idempotent and does not recreate
// a completed cleanup. Deleted identities stay bound.
//
// A deletion failure before marking returns no handle. ErrDrainTimeout after
// marking returns a handle and leaves cleanup pending. Never remove files after
// a failed drain. Lease.Delete uses the coordinator's timeout after marking since
// finishing the lease cancels its context. Cleanup has AccountID and
// AppleRevocationID fields for the caller to read; do not modify them.
// Cleanup.Drain(ctx) error cancels and waits for registered users. Cleanup.Close
// and Cleanup.Remove(ctx, func(context.Context) error) error enforce the order
// drain, close service, remove directory. Failed callbacks do not advance the
// step. Cleanup.Done(ctx) erases personal rows and clears the obligation atomically.
// Callbacks must tolerate retries. Steps before Done are intentionally not durable.
// A crash repeats them. Multiple handles can repeat callbacks, so callbacks must
// tolerate an already closed service or absent directory. Do not open a Service
// to clean it up. Lifecycle.PendingCleanups(ctx) ([]*Cleanup, error) lists open
// obligations for startup and periodic retries. Cleanup preserves pending Apple work.
// The older Lifecycle.Cleanup(ctx, accountID, fn) error remains available: it
// drains, runs a combined close/remove callback and clears only on success.
//
// Authenticated deletion flow, after verifying the app kind and full scope:
//
//	lease, err := lifecycle.Begin(ctx, accountID, tokenID)
//	if err != nil { return err }
//	defer lease.Done()
//	cleanup, err := lease.Delete()
//	if err != nil { return err } // PendingCleanups retains interrupted teardown.
//	if err = cleanup.Drain(ctx); err != nil { return err }
//	if err = cleanup.Close(ctx, closeServiceIfOpen); err != nil { return err }
//	if err = cleanup.Remove(ctx, removeAccountDirectory); err != nil { return err }
//	if err = cleanup.Done(ctx); err != nil { return err }
//	if cleanup.AppleRevocationID != 0 {
//	    _ = store.RetryAppleRevocation(ctx, cleanup.AppleRevocationID, freshCode, appleClient)
//	}
//	return nil
//
// Store.Submit(ctx, kind, accountID, argument) (int64, error) queues an admin
// request without taking flock. AdminDisable, AdminEnable, AdminDelete and
// AdminBindApple define kinds. Only bind_apple accepts a nonempty argument, the
// verified subject; other arguments must be empty. Missing valid account IDs
// become completed failures in the owner. Store.Wait(ctx, id, timeout)
// (AdminRequest, error) polls through the read pool. A timeout/cancellation leaves
// the request queued. AdminRequest has ID, Kind, AccountID, Argument, CreatedAt,
// DoneAt and Error. A nil Wait error means completion; inspect Error for the
// operation result. Error holds a fixed diagnostic, never a raw database error.
//
// Lifecycle.RunPending(ctx) error processes a snapshot of open requests in ID
// order. Concurrent calls serialize. Normal traffic shares only the affected
// account lock. The daemon calls it every second; executing commits and drain
// deadlines may delay completion. Each status transition and its result commit
// together, so restart cannot repeat a binding. DoneAt means durable marking;
// it does not promise draining, service closure or directory removal. RunPending
// drains marked accounts and returns ErrDrainTimeout if holders remain. The
// daemon also retries PendingCleanups. It should log operational RunPending
// failures; individual admin failures are recorded in AdminRequest.Error.
//
// Online admin request flow:
//
//	id, err := store.Submit(ctx, accounts.AdminDisable, accountID, "")
//	if err != nil { return err }
//	result, err := store.Wait(ctx, id, 5*time.Second)
//	if err != nil { return err }
//	if result.Error != "" { return errors.New(result.Error) }
//	return nil
//
// The daemon separately calls lifecycle.RunPending(ctx) every second. An offline
// admin first tries AcquireOwner. When successful, it constructs NewLifecycle
// and executes directly; when ErrOwnerHeld, it uses the queued flow above.
//
// Store.CreateLinkCode(ctx, accountID, purpose) (string, error) returns an
// eight-character single-use code that expires after ten minutes. PurposeWeb and
// PurposeTelegram define purposes. RedeemLinkCode(ctx, code, purpose) (Account,
// error) consumes the matching purpose. RedeemWebCode(ctx, code, name, scope)
// (Token, string, error) also creates a web token atomically. These are primitives,
// not C6's two-sided browser handshake. RedeemTelegramCode(ctx, code, userID)
// (Account, error) replaces a link atomically. ResolveTelegram(ctx, userID)
// (Account, error) requires an active account. UnlinkTelegram(ctx, accountID,
// userID) error scopes removal to its account. Telegram transitions lock the user
// then both affected accounts in ID order and cannot run inside Commit.
// LinkVersion(ctx, userID) (accountID, linkedAt string, err error) returns the
// active link identity on either Store or Lifecycle. Keep linkedAt as an opaque
// string in durable jobs. Every replacement changes it, including after unlink
// or a clock rollback. Version history survives unlink and account deletion.
// CheckTelegramLink(ctx, userID, accountID, linkedAt) error is available on both
// types. Pass a Commit callback context so the check shares its account lock.
// A missing, replaced or inactive binding returns ErrUnauthorized.
//
// Lifecycle.ExecuteTelegramCommand(ctx, updateID, userID, name, code, accountID,
// version) (string, error) accepts start or unlink, with an optional leading slash.
// Start consumes a telegram-purpose code and replaces the link. Unlink removes
// only the supplied account/version pair. Results are linked, unlinked, invalid
// or stale. Invalid codes and unknown names get durable invalid receipts.
// A stale unlink gets a durable stale receipt. Operational errors roll back both
// the link change and receipt. Update IDs must be nonnegative and user IDs positive.
// Same-user replays return the original result before checking code or link state.
// A reused update ID from another user returns ErrConflict. One database serves
// one bot's update namespace. Receipts are retained indefinitely, exceeding the
// queue's 48-hour retention requirement. No code plaintext is stored in receipts.
//
// Telegram command flow, outside any Commit callback:
//
//	result, err := lifecycle.ExecuteTelegramCommand(ctx, updateID, userID, "start", code, "", "")
//	if err != nil { return err }
//	return finishCommandJob(result)
//
// Telegram unlink flow, using the identity captured when accepting the command:
//
//	result, err := lifecycle.ExecuteTelegramCommand(ctx, updateID, userID, "unlink", "", job.AccountID, job.LinkedAt)
//	if err != nil { return err }
//	return finishCommandJob(result)
//
// Lifecycle.BeginTelegram(ctx, userID, accountID, linkedAt, generation) (*Lease,
// error) checks the saved identity and generation at admission and at Commit.
// BeginPrincipal remains available for trusted callers, but cannot infer a link
// from an account ID. Those callers must run CheckTelegramLink inside Commit.
// Prefer BeginTelegram for jobs. Never replace a saved version or generation
// with a fresh lookup when recovering an old job.
//
// Telegram job flow, after saving LinkVersion and State.Generation at admission:
//
//	lease, err := lifecycle.BeginTelegram(ctx, job.UserID, job.AccountID, job.LinkedAt, job.Generation)
//	if err != nil { return err }
//	defer lease.Done()
//	return lease.Commit(func(commitCtx context.Context) error {
//	    return commitAccountData(commitCtx)
//	})
//
// Store.GetUsage(ctx, accountID, day) (Usage, error) returns Turns and PhotoTurns.
// CheckQuota(ctx, accountID, day, Limits) error only reads. Limits has Turns and
// PhotoTurns; zero means unlimited. AddUsage(ctx, accountID, day, photo) error
// increments, while AddUsageWithinQuota(ctx, accountID, day, photo, Limits) error
// checks and increments atomically. Call within Lease.Commit at new-turn admission
// after validation and replay detection. The HTTP layer must not charge retries.
// AdmitWithQuota(ctx, accountID, clientID, requestHash, photo, limits, day)
// (AdmissionResult, error) atomically stores an admission and its usage charge on
// the Store's single writer. Use it for durable retry protection. New charges once;
// Replay returns for an identical hash without charging, even on a later day or
// after quota exhaustion. Conflict means the client ID has another hash. OverQuota
// leaves no admission or charge, so a later retry can succeed. These four outcomes
// return nil errors. Inactive accounts return ErrInactive before replay lookup.
// IDs and hashes must be nonempty; day must be YYYY-MM-DD. Negative limits fail.
// Only photo turns check PhotoTurns. Identity is scoped to account and client ID,
// retained indefinitely, and never inferred from domain rows or another receipt
// store. Callers must migrate any earlier admission receipts before switching.
//
// Quota admission flow, after body validation and before starting model work:
//
//	return lease.Commit(func(commitCtx context.Context) error {
//	    result, err := store.AdmitWithQuota(commitCtx, accountID, clientID, hash, photo, limits, day)
//	    if err != nil { return err }
//	    return handleAdmission(result) // Only New starts new work; Replay resumes it.
//	})
//
// AppleClient contains TeamID, KeyID, ClientID, PrivateKey, Transport, Now and
// Keys. ParseApplePrivateKey([]byte) loads the ES256 key. ClientSecret(time.Time)
// returns the signed secret. Revoke(ctx, code) exchanges and revokes;
// RevokeForSubject(ctx, code, expectedSub) also verifies the exchanged identity.
// RevokeForSubjectHash(ctx, code, expectedHash) matches a completed deletion.
// SubjectAppleRevoker embeds AppleRevoker and requires RevokeForSubject. A
// revocation attempt refuses a client that only implements Revoke. Store.DeleteWithApple(ctx,
// accountID, code, client) error is the older admin convenience; it requires an
// initialized owner coordinator and leaves files for PendingCleanups. Remote
// failures never roll back local deletion. PendingAppleRevocations(ctx)
// ([]AppleRevocation, error) lists ID, AccountID, CreatedAt, DoneAt, Attempts and
// LastError. RetryAppleRevocation(ctx, id, freshCode, client) error needs a new
// authorization code; it reports remote errors and preserves the obligation.
// Completed cleanup requires HashedSubjectAppleRevoker for later retries.
// No refresh token or authorization code is stored.
//
// Sentinels also include ErrNotFound, ErrConflict, ErrInactive, ErrInvalid,
// ErrCode and ErrQuota. Use errors.Is for joined drain/context errors. The HTTP
// layer maps errors, validates device/token names and request bodies, applies
// signup policy and scopes, and keeps consumer features disabled until integrated.
package accounts
