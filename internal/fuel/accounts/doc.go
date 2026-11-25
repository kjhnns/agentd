// Package accounts stores Fuel identities and credentials in accounts.sqlite.
// It registers no routes. Call Open only when accounts_enabled is configured.
// Open preserves the round-one schema and uses WAL, a read-only connection pool,
// and one writer connection. Close releases both pools. AccountDir validates an
// account ID before forming root/accounts/<id>; callers own directory contents.
//
// CreateAccount creates an unbound account. GetAccount and ListAccounts return
// metadata. SignInApple accepts a verified Apple subject and finds by subject
// only. BindAppleSub is the explicit admin binding operation. Account, Token,
// Usage and AppleRevocation contain metadata, never stored plaintext credentials.
// Status, kind, scope and link purpose constants define accepted string values.
//
// CreateToken returns metadata and a plaintext token once. Resolve returns
// (Account, scope, tokenID, error). All credential/read failures are
// ErrUnauthorized. It may return the snapshot preceding a concurrent revocation;
// use Lifecycle for mutation authorization. Timestamp writes are best effort.
// ListTokens lists metadata; RevokeToken scopes revocation to its account.
// Callers enforce route scopes and the prohibition on self-revocation.
//
// CreateLinkCode creates a single-use ten-minute code. RedeemLinkCode consumes
// it for the requested purpose. RedeemWebCode consumes and creates a web token
// atomically. These primitives do not implement C6's two-sided browser handshake.
// RedeemTelegramCode replaces a user's link atomically; ResolveTelegram looks
// up an active account and UnlinkTelegram removes a matching link.
// GetUsage and CheckQuota only read. AddUsage increments usage;
// AddUsageWithinQuota reserves quota atomically. Limits uses zero for unlimited.
//
// NewLifecycle(ctx, store, drainTimeout) explicitly enables coordination before
// handlers start. Repeat initialization on that Store returns the same object.
// A positive timeout bounds draining after marking. Ordinary Open does not add
// lifecycle tables. Initialize only in the owning server process. Enablement
// must refuse configurations with other servers, direct SQLite admin writers,
// or domain writers that bypass the coordinator. It is not a distributed lock.
//
// Lifecycle.Begin(ctx, accountID, tokenID) rechecks authorization under the
// account lock and registers a cancellable Lease. Begin returns ErrUnauthorized
// for every admission failure. Use Lease.Context for model and worker work,
// record Lease.Generation with durable work, and defer Lease.Done. Begin does
// not retain the lock while a model runs. Every domain write must run inside
// Lease.Commit(func(context.Context) error), which rechecks the original token
// and generation and holds the same account lock through the synchronous commit.
// Commit returns the callback's result and finishes the lease. Done is idempotent;
// it cannot release a callback still running. Do not retain file handles or
// launch asynchronous writes after Commit returns. Keep other file users on a
// separate lease until Done. Callers enforce scope and any linked-channel binding.
// Lock order is lifecycle, domain locks, then domain transactions. Token creation,
// revocation, Apple binding and code operations reuse a Commit callback's lock
// when passed its context. Status and Telegram link transitions inside a Commit
// return ErrInvalid. Telegram changes lock the user, then both affected accounts
// in ID order. A linked-channel Commit must recheck its original link identity.
//
// Store.Disable, Enable, Delete, DeleteWithApple and RevokeToken join the
// coordinator after initialization. Credential and link mutations also join it.
// Lifecycle also exports these status/token
// methods except DeleteWithApple. Disable and Delete atomically advance the
// generation with the status. Delete also revokes tokens, removes links and open
// codes, and records cleanup pending. Cancellation is immediate after marking,
// following draft 5.1.1; draining waits without holding the account lock.
// ErrDrainTimeout means marking succeeded but holders remain. Never remove files
// on that error. A context deadline while waiting for an executing commit can
// fail before marking; inspect State if the caller needs the durable outcome.
// Enable never restores an old generation or revives a cancelled lease.
//
// Lifecycle.Cleanup(ctx, accountID, fn) drains, rechecks deletion under the lock,
// and calls an idempotent callback to close services and remove files. It clears
// cleanup pending only after success. On restart, read Lifecycle.State before
// opening account directories. Deleted accounts resume Cleanup only. Use
// BeginGeneration with the recorded generation for recovery of active work.
// Generation fences work across disable/enable; a separate durable owner epoch
// fences leases retained by a previous coordinator. Startup preserves matching
// generations so durable receipts can reconcile without another model call.
//
// VerifyAppleIdentityToken verifies RS256 JWTs through KeySource, with an
// optional nonce. NewHTTPKeySource caches keys, shares one bounded-wait fetch,
// and keeps its fetch slot until the transport exits. AppleClient signs client
// secrets, exchanges codes and revokes refresh tokens. ParseApplePrivateKey
// loads its key. RevokeForSubject verifies the exchanged identity before revoke.
// DeleteWithApple commits locally first. SubjectAppleRevoker is required for
// deletion; an older AppleRevoker stays accepted but cannot satisfy an obligation.
// PendingAppleRevocations and RetryAppleRevocation expose durable retries with
// fresh codes. No refresh token is stored. Apple errors never undo deletion.
//
// Other sentinels are ErrNotFound, ErrConflict, ErrInactive, ErrInvalid, ErrCode,
// ErrQuota and ErrAppleIdentity. Use errors.Is for wrapped drain/context errors.
package accounts
