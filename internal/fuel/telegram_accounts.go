package fuel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
	"github.com/kjhnns/agentd/internal/fuel/turnproto"
)

// TelegramAccounts resolves links without exposing credentials to the bot.
// *accounts.Store implements it.
type TelegramAccounts interface {
	ResolveTelegram(context.Context, int64) (accounts.Account, error)
	RedeemTelegramCode(context.Context, string, int64) (accounts.Account, error)
	UnlinkTelegram(context.Context, string, int64) error
	GetAccount(context.Context, string) (accounts.Account, error)
}

// TelegramLink identifies one binding. Version must change on every replacement.
// Use linked_at when the accounts store has no separate link identifier.
type TelegramLink struct {
	AccountID string `json:"account_id"`
	Version   string `json:"version"`
}

// TelegramCommand is keyed by the bot's update ID, scoped to this bot.
type TelegramCommand struct {
	UpdateID int64
	UserID   int64
	Name     string
	Code     string
	Link     TelegramLink
}

// TelegramLinkStore supplies operations missing from the original accounts API.
// ResolveTelegramLink returns ErrUnauthorized when there is no active binding.
// ExecuteTelegramCommand must lock the user and affected lifecycle barriers.
// It must commit the link change and its result in ONE accounts-store transaction.
// Replays return the stored result, including after unlink or code expiration.
// Results are "linked", "unlinked", "invalid", or "stale".
// Keep receipts until at least 48 hours after the queue job becomes terminal.
// An unlink changes only the exact Link supplied with the command.
// Never call the command operation from inside a lifecycle Commit callback.
type TelegramLinkStore interface {
	ResolveTelegramLink(context.Context, int64) (TelegramLink, error)
	ExecuteTelegramCommand(context.Context, TelegramCommand) (string, error)
}

type telegramLinkCheckKey struct{}

// CheckTelegramCommit verifies a binding inside an already held lifecycle lock.
// Call it from withinAccountCommit before invoking the account-data callback.
// Non-Telegram contexts need no additional check.
func CheckTelegramCommit(ctx context.Context) error {
	if _, ok := TelegramPrincipalFromContext(ctx); !ok {
		return nil
	}
	check, ok := ctx.Value(telegramLinkCheckKey{}).(func(context.Context) error)
	if !ok {
		return accounts.ErrUnauthorized
	}
	return check(ctx)
}

// TelegramAccountCommit wraps AccountCommit for callers that can select a hook.
// Central wiring through withinAccountCommit also covers direct AccountCommit calls.
func TelegramAccountCommit(ctx context.Context, fn func(context.Context) error) error {
	return AccountCommit(ctx, func(commitCtx context.Context) error {
		if err := CheckTelegramCommit(commitCtx); err != nil {
			return err
		}
		return fn(commitCtx)
	})
}

// TelegramAccountRegistry pins the account Service through replies and charts.
// *Registry implements it.
type TelegramAccountRegistry interface {
	Acquire(context.Context, string) (AccountService, func(), error)
}

// TelegramPrincipal identifies durable channel work without an app token.
type TelegramPrincipal struct {
	AccountID   string `json:"account_id"`
	Kind        string `json:"kind"`
	TokenID     string `json:"token_id,omitempty"`
	Scope       string `json:"scope"`
	UserID      int64  `json:"user_id"`
	Generation  int64  `json:"generation"`
	LinkVersion string `json:"link_version,omitempty"`
}

type telegramPrincipalKey struct{}

func TelegramPrincipalFromContext(ctx context.Context) (TelegramPrincipal, bool) {
	p, ok := ctx.Value(telegramPrincipalKey{}).(TelegramPrincipal)
	return p, ok && p.Kind == ViaTelegram && p.AccountID != "" && p.TokenID == "" && p.Scope == accounts.ScopeFull && p.UserID > 0 && p.Generation > 0
}

// TelegramAccountsOptions is used only when accounts_enabled is true.
// The caller must integrate token-less lifecycle leases before enabling it.
type TelegramAccountsOptions struct {
	AccountsEnabled bool
	Accounts        TelegramAccounts
	Lifecycle       *accounts.Lifecycle
	Registry        TelegramAccountRegistry
	Workers         int // Default 4.
	Links           TelegramLinkStore
	// LinkCommits confirms that withinAccountCommit calls CheckTelegramCommit.
	LinkCommits bool
}

// TelegramAccountsBot owns one poller and a durable queue for the entire bot.
// Run once, cancel it, wait for Run to return, then call Close.
type TelegramAccountsBot struct {
	bot  *TelegramBot
	cfg  TelegramAccountsOptions
	db   *sql.DB
	wake chan struct{}
}

const tgUnlinked = "Link Fuel in the app, then send /start CODE here."
const tgLinked = "Telegram is now linked to Fuel."
const tgBadCode = "That link code is invalid, used or expired. Get a new code in Fuel."
const tgUnlinkedDone = "Telegram is now unlinked from Fuel."

// NewTelegramAccountsBot opens a separate queue without changing legacy state.
// StateDir must be a durable directory owned by the daemon's exclusive owner.
func NewTelegramAccountsBot(o TelegramOptions, cfg TelegramAccountsOptions) (*TelegramAccountsBot, error) {
	if !cfg.AccountsEnabled || cfg.Accounts == nil || cfg.Lifecycle == nil || cfg.Registry == nil || o.StateDir == "" || cfg.Workers < 0 {
		return nil, errors.New("telegram accounts: invalid or disabled configuration")
	}
	if cfg.Links == nil || !cfg.LinkCommits {
		return nil, errors.New("telegram accounts: link store and TelegramAccountCommit wiring required")
	}
	if cfg.Workers == 0 {
		cfg.Workers = 4
	}
	b := NewTelegramBot(o)
	if err := os.MkdirAll(b.o.StateDir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(b.o.StateDir, "telegram-accounts.sqlite")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*TelegramAccountsBot, error) { db.Close(); return nil, err }
	for _, q := range []string{
		"PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL", "PRAGMA busy_timeout=5000",
		`CREATE TABLE IF NOT EXISTS telegram_jobs (id INTEGER PRIMARY KEY, job_key TEXT NOT NULL UNIQUE, principal BLOB NOT NULL, messages BLOB, accepted_at TEXT NOT NULL, done INTEGER NOT NULL DEFAULT 0, retry_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS telegram_cursor (id INTEGER PRIMARY KEY CHECK(id=1), offset INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS telegram_notices (chat INTEGER PRIMARY KEY, sent_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS telegram_link_attempts (chat INTEGER NOT NULL, at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS telegram_link_attempts_chat ON telegram_link_attempts(chat,at)`,
	} {
		if _, err = db.Exec(q); err != nil {
			return fail(err)
		}
	}
	// Add queue fields without rewriting old payloads.
	columns := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(telegram_jobs)")
	if err != nil {
		return fail(err)
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def any
		if err = rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			rows.Close()
			return fail(err)
		}
		columns[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fail(err)
	}
	for _, column := range []struct{ name, decl string }{
		{"turn_mode", "TEXT"},
		{"action_target", "TEXT"},
		{"update_id", "INTEGER NOT NULL DEFAULT 0"},
		{"kind", "TEXT NOT NULL DEFAULT 'food'"},
		{"work_done", "INTEGER NOT NULL DEFAULT 0"},
		{"replies", "BLOB"},
		{"delivery", "TEXT NOT NULL DEFAULT 'pending'"},
		{"reply_index", "INTEGER NOT NULL DEFAULT 0"},
		{"attempts", "INTEGER NOT NULL DEFAULT 0"},
		{"terminal_at", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if !columns[column.name] {
			if _, err = db.Exec("ALTER TABLE telegram_jobs ADD COLUMN " + column.name + " " + column.decl); err != nil {
				return fail(err)
			}
		}
	}
	if _, err = db.Exec("CREATE INDEX IF NOT EXISTS telegram_jobs_ready ON telegram_jobs(id) WHERE done=0 AND terminal_at=0"); err != nil {
		return fail(err)
	}
	if _, err = db.Exec("CREATE INDEX IF NOT EXISTS telegram_jobs_updates ON telegram_jobs(update_id)"); err != nil {
		return fail(err)
	}
	// A send interrupted by process exit has an unknown remote outcome.
	if _, err = db.Exec("UPDATE telegram_jobs SET delivery='uncertain',terminal_at=?,messages=NULL,replies=NULL WHERE delivery='sending'", b.o.Now().UnixNano()); err != nil {
		return fail(err)
	}
	if _, err = db.Exec("UPDATE telegram_jobs SET terminal_at=? WHERE done=1 AND terminal_at=0", b.o.Now().UnixNano()); err != nil {
		return fail(err)
	}
	b.loadOffset()
	if _, err = db.Exec("INSERT OR IGNORE INTO telegram_cursor VALUES (1, ?)", b.offset); err != nil {
		return fail(err)
	}
	return &TelegramAccountsBot{bot: b, cfg: cfg, db: db, wake: make(chan struct{}, 1)}, nil
}

func (b *TelegramAccountsBot) Close() error { return b.db.Close() }

func telegramPrivate(m *tgMessage) bool {
	return m.From != nil && m.From.ID > 0 && m.Chat.Type == "private" && m.Chat.ID == m.From.ID
}

// Scope album identifiers by chat before applying the legacy grouping rule.
func telegramAccountJobs(ups []tgUpdate) []tgJob {
	var jobs []tgJob
	album := map[string]int{}
	for _, u := range ups {
		m := u.Message
		if m == nil || !telegramPrivate(m) {
			jobs = append(jobs, tgJob{first: u.UpdateID})
			continue
		}
		if m.MediaGroupID == "" {
			jobs = append(jobs, tgJob{first: u.UpdateID, msgs: []*tgMessage{m}})
			continue
		}
		key := telegramAlbumKey(m)
		if i, ok := album[key]; ok {
			jobs[i].size++
			if len(jobs[i].msgs) < maxImages {
				jobs[i].msgs = append(jobs[i].msgs, m)
			}
		} else {
			album[key] = len(jobs)
			jobs = append(jobs, tgJob{first: u.UpdateID, size: 1, msgs: []*tgMessage{m}})
		}
	}
	return jobs
}

func telegramAlbumKey(m *tgMessage) string { return fmt.Sprintf("%d/%s", m.Chat.ID, m.MediaGroupID) }

func (b *TelegramAccountsBot) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func telegramPause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Run acknowledges only the cursor committed with accepted jobs.
// Model work never runs on the poller's goroutine.
func (b *TelegramAccountsBot) Run(ctx context.Context) (runErr error) {
	for b.bot.o.Ready != nil && !b.bot.o.Ready() {
		if !telegramPause(ctx, time.Second) {
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { err := b.dispatch(ctx); finished <- err; cancel() }()
	defer func() {
		cancel()
		if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
			runErr = err
		}
	}()
	albums := map[string]int{}
	backoff := time.Second
	short := false
	for ctx.Err() == nil {
		var offset int64
		if err := b.db.QueryRowContext(ctx, "SELECT offset FROM telegram_cursor WHERE id=1").Scan(&offset); err != nil {
			return err
		}
		secs := b.bot.o.PollSecs
		if short {
			if !telegramPause(ctx, 1500*time.Millisecond) {
				break
			}
			secs = 0
		}
		short = false
		var ups []tgUpdate
		if err := b.bot.call(ctx, "getUpdates", map[string]any{"offset": offset + 1, "timeout": secs, "allowed_updates": []string{"message"}}, &ups); err != nil {
			var te *tgError
			if errors.As(err, &te) && te.code == 409 {
				backoff = 60 * time.Second
			}
			if !telegramPause(ctx, backoff) {
				break
			}
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
			continue
		}
		backoff = time.Second
		jobs := telegramAccountJobs(ups)
		for i, j := range jobs {
			if len(j.msgs) > 0 && j.msgs[0].MediaGroupID != "" {
				key := telegramAlbumKey(j.msgs[0])
				if albums[key] != j.size {
					albums[key] = j.size
					short = true
					break
				}
			}
			if err := b.accept(ctx, j, ackAfter(jobs, i, ups)); err != nil {
				if !telegramPause(ctx, b.bot.o.RetryWait) {
					return ctx.Err()
				}
				break
			}
			if len(j.msgs) > 0 && j.msgs[0].MediaGroupID != "" {
				delete(albums, telegramAlbumKey(j.msgs[0]))
			}
			b.signal()
		}
	}
	return ctx.Err()
}

// accept stores work and the acknowledgement cursor together before any effect.
func (b *TelegramAccountsBot) accept(ctx context.Context, j tgJob, offset int64) error {
	var cursor int64
	if err := b.db.QueryRowContext(ctx, "SELECT offset FROM telegram_cursor WHERE id=1").Scan(&cursor); err != nil {
		return err
	}
	if j.first <= cursor {
		return nil
	}
	key := "update-" + strconv.FormatInt(j.first, 10)
	if len(j.msgs) > 0 {
		key = tgClientID(j.msgs[0])
	}
	var exists int
	err := b.db.QueryRowContext(ctx, "SELECT 1 FROM telegram_jobs WHERE job_key=? OR update_id=?", key, j.first).Scan(&exists)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var p TelegramPrincipal
	kind := ""
	now := b.bot.o.Now().UTC()
	if exists == 0 && len(j.msgs) > 0 && telegramPrivate(j.msgs[0]) {
		m := j.msgs[0]
		fields := strings.Fields(m.Text)
		if len(fields) > 1 && fields[0] == "/start" {
			kind = "start"
		} else {
			link, err := b.cfg.Links.ResolveTelegramLink(ctx, m.From.ID)
			if err != nil {
				if !telegramUnauthorized(err) {
					return err
				}
				kind = "notice"
			} else {
				state, err := b.cfg.Lifecycle.State(ctx, link.AccountID)
				if err != nil {
					return err
				}
				if state.Status != accounts.StatusActive || state.CleanupPending {
					kind = "notice"
				} else {
					p = TelegramPrincipal{AccountID: link.AccountID, Kind: ViaTelegram, Scope: accounts.ScopeFull, UserID: m.From.ID, Generation: state.Generation, LinkVersion: link.Version}
					if link.Version == "" {
						return errors.New("telegram accounts: empty link version")
					}
					kind = "food"
					if len(fields) == 1 && fields[0] == "/unlink" {
						kind = "unlink"
					}
					if len(fields) == 1 && (fields[0] == "/goals" || fields[0] == "/done") {
						kind = strings.TrimPrefix(fields[0], "/")
					}
				}
			}
		}
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if kind == "start" {
		// Keep a rolling minute of attempts, reserved in the acceptance transaction.
		var n int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM telegram_link_attempts WHERE chat=? AND at>?", j.msgs[0].Chat.ID, now.Add(-time.Minute).UnixNano()).Scan(&n); err != nil {
			return err
		}
		if n >= 5 {
			kind = ""
		} else {
			if _, err = tx.ExecContext(ctx, "INSERT INTO telegram_link_attempts VALUES(?,?)", j.msgs[0].Chat.ID, now.UnixNano()); err != nil {
				return err
			}
		}
	}
	if kind == "notice" {
		result, err := tx.ExecContext(ctx, `INSERT INTO telegram_notices(chat,sent_at) VALUES(?,?) ON CONFLICT(chat) DO UPDATE SET sent_at=excluded.sent_at WHERE sent_at<=?`, j.msgs[0].Chat.ID, telegramStamp(now), telegramStamp(now.Add(-time.Minute)))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			kind = ""
		}
	}
	if kind != "" {
		principal, err := json.Marshal(p)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(j.msgs)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO telegram_jobs(job_key,principal,messages,accepted_at,update_id,kind) VALUES(?,?,?,?,?,?)`, key, principal, payload, now.Format(time.RFC3339Nano), j.first, kind); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE telegram_cursor SET offset=max(offset,?) WHERE id=1", offset); err != nil {
		return err
	}
	return tx.Commit()
}

func telegramStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func telegramUnauthorized(err error) bool {
	return errors.Is(err, accounts.ErrUnauthorized) || errors.Is(err, accounts.ErrNotFound) || errors.Is(err, accounts.ErrInactive)
}

type telegramReply struct {
	Chat    int64  `json:"chat"`
	ReplyTo int64  `json:"reply_to"`
	Text    string `json:"text"`
	Photo   []byte `json:"photo,omitempty"`
}

type telegramAcceptedJob struct {
	id           int64
	updateID     int64
	kind         string
	principal    TelegramPrincipal
	msgs         []*tgMessage
	accepted     time.Time
	retry        time.Time
	workDone     bool
	replies      []telegramReply
	delivery     string
	replyIndex   int
	attempts     int
	mode         sql.NullString
	actionTarget sql.NullString
}

func (b *TelegramAccountsBot) pending(ctx context.Context) ([]telegramAcceptedJob, error) {
	return b.readJobs(ctx, 0)
}

func (b *TelegramAccountsBot) readJobs(ctx context.Context, id int64) ([]telegramAcceptedJob, error) {
	query := `SELECT id,principal,messages,accepted_at,retry_at,update_id,kind,work_done,replies,delivery,reply_index,attempts,turn_mode,action_target FROM telegram_jobs INDEXED BY telegram_jobs_ready WHERE done=0 AND terminal_at=0`
	var args []any
	if id != 0 {
		query += " AND id=?"
		args = append(args, id)
	}
	query += " ORDER BY id"
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []telegramAcceptedJob
	for rows.Next() {
		var j telegramAcceptedJob
		var p, m, replies []byte
		var at, retry string
		if err := rows.Scan(&j.id, &p, &m, &at, &retry, &j.updateID, &j.kind, &j.workDone, &replies, &j.delivery, &j.replyIndex, &j.attempts, &j.mode, &j.actionTarget); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(p, &j.principal); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(m, &j.msgs); err != nil {
			return nil, err
		}
		if len(replies) > 0 {
			if err := json.Unmarshal(replies, &j.replies); err != nil {
				return nil, err
			}
		}
		j.accepted, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, err
		}
		if retry != "" {
			j.retry, err = time.Parse(time.RFC3339Nano, retry)
			if err != nil {
				return nil, err
			}
		}
		if len(j.msgs) == 0 {
			return nil, errors.New("telegram accounts: corrupt job")
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (j telegramAcceptedJob) lane() string {
	if j.kind == "start" || j.kind == "unlink" || j.kind == "notice" {
		return fmt.Sprintf("chat:%d", j.msgs[0].Chat.ID)
	}
	return j.principal.AccountID
}

// prune keeps terminal update identities for 48 hours after completion.
func (b *TelegramAccountsBot) prune(ctx context.Context) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := b.bot.o.Now()
	for _, q := range []struct {
		sql string
		arg any
	}{
		{"DELETE FROM telegram_jobs WHERE terminal_at>0 AND terminal_at<=?", now.Add(-48 * time.Hour).UnixNano()},
		{"DELETE FROM telegram_link_attempts WHERE at<=?", now.Add(-time.Minute).UnixNano()},
		{"DELETE FROM telegram_notices WHERE sent_at<=?", telegramStamp(now.Add(-time.Minute))},
	} {
		if _, err = tx.ExecContext(ctx, q.sql, q.arg); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// dispatch reserves one food worker per account and one command worker per chat.
func (b *TelegramAccountsBot) dispatch(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	busy := map[string]bool{}
	completed := make(chan string, b.cfg.Workers)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	pruneAt := time.Time{}
	for ctx.Err() == nil {
		if time.Now().After(pruneAt) {
			if err := b.prune(ctx); err != nil {
				return err
			}
			pruneAt = time.Now().Add(time.Minute)
		}
		jobs, err := b.pending(ctx)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, j := range jobs {
			lane := j.lane()
			if seen[lane] {
				continue
			}
			seen[lane] = true
			if busy[lane] || len(busy) >= b.cfg.Workers || time.Now().Before(j.retry) {
				continue
			}
			busy[lane] = true
			workers.Add(1)
			go func(j telegramAcceptedJob) {
				defer workers.Done()
				if !b.execute(ctx, j) && ctx.Err() == nil {
					_, _ = b.db.ExecContext(ctx, "UPDATE telegram_jobs SET retry_at=max(retry_at,?) WHERE id=?", telegramStamp(time.Now().Add(b.bot.o.RetryWait)), j.id)
				}
				completed <- j.lane()
			}(j)
		}
		select {
		case <-ctx.Done():
		case lane := <-completed:
			delete(busy, lane)
		case <-b.wake:
		case <-tick.C:
		}
	}
	return ctx.Err()
}

func (b *TelegramAccountsBot) checkLink(ctx context.Context, p TelegramPrincipal) error {
	if p.LinkVersion == "" {
		return accounts.ErrUnauthorized
	}
	link, err := b.cfg.Links.ResolveTelegramLink(ctx, p.UserID)
	if err != nil {
		return err
	}
	if link.AccountID != p.AccountID || link.Version != p.LinkVersion {
		return accounts.ErrUnauthorized
	}
	return nil
}

func (b *TelegramAccountsBot) withLink(ctx context.Context, p TelegramPrincipal, fn func(context.Context) error) error {
	lease, err := b.cfg.Lifecycle.BeginPrincipal(ctx, p.AccountID, "telegram", p.Generation)
	if err != nil {
		return err
	}
	defer lease.Done()
	return lease.Commit(func(ctx context.Context) error {
		if err := b.checkLink(ctx, p); err != nil {
			return err
		}
		return fn(ctx)
	})
}

func (b *TelegramAccountsBot) terminal(ctx context.Context, j telegramAcceptedJob, state string) bool {
	_, err := b.db.ExecContext(ctx, `UPDATE telegram_jobs SET delivery=?,done=?,terminal_at=?,messages=NULL,replies=NULL WHERE id=?`, state, state == "sent" || state == "cancelled", b.bot.o.Now().UnixNano(), j.id)
	return err == nil
}

func (b *TelegramAccountsBot) completeWork(ctx context.Context, j *telegramAcceptedJob, replies []telegramReply) error {
	raw, err := json.Marshal(replies)
	if err != nil {
		return err
	}
	_, err = b.db.ExecContext(ctx, "UPDATE telegram_jobs SET work_done=1,replies=? WHERE id=?", raw, j.id)
	if err == nil {
		j.workDone = true
		j.replies = replies
	}
	return err
}

func (b *TelegramAccountsBot) execute(ctx context.Context, j telegramAcceptedJob) bool {
	// Re-read receipts so an old in-memory job cannot repeat completed work.
	jobs, err := b.readJobs(ctx, j.id)
	if err != nil {
		return false
	}
	if len(jobs) == 0 {
		return true
	}
	j = jobs[0]
	if !j.workDone {
		var replies []telegramReply
		if j.kind != "food" {
			m := j.msgs[0]
			text := tgUnlinked
			if j.kind != "notice" {
				fields := strings.Fields(m.Text)
				cmd := TelegramCommand{UpdateID: j.updateID, UserID: m.From.ID, Name: j.kind, Link: TelegramLink{j.principal.AccountID, j.principal.LinkVersion}}
				if j.kind == "start" && len(fields) == 2 {
					cmd.Code = fields[1]
				}
				var result string
				var err error
				if j.kind == "goals" || j.kind == "done" {
					err = b.withLink(ctx, j.principal, func(context.Context) error { return nil })
					if telegramUnauthorized(err) {
						return b.terminal(ctx, j, "cancelled")
					}
					if err != nil {
						return false
					}
					svc, release, acquireErr := b.cfg.Registry.Acquire(ctx, j.principal.AccountID)
					if acquireErr != nil {
						return false
					}
					service, ok := svc.(*Service)
					enabled := j.kind == "done" || ok && service.o.Consumer
					release()
					if enabled {
						result, err = b.cfg.Lifecycle.ExecuteTelegramCommand(ctx, cmd.UpdateID, cmd.UserID, cmd.Name, "", cmd.Link.AccountID, cmd.Link.Version)
					} else {
						result = "goals_disabled"
					}
				} else {
					result, err = b.cfg.Links.ExecuteTelegramCommand(ctx, cmd)
				}
				if err != nil {
					return false
				}
				switch result {
				case "goals_disabled":
					text = "Goals chat is unavailable."
				case "goals":
					text = "Goals mode is on. Tell me your goals, or send /done to return to food logging."
				case "done":
					text = "Goals mode is off."
				case "linked":
					text = tgLinked
				case "unlinked":
					text = tgUnlinkedDone
				case "invalid":
					text = tgBadCode
				case "stale":
					return b.terminal(ctx, j, "cancelled")
				default:
					return false
				}
			}
			replies = append(replies, telegramReply{Chat: m.Chat.ID, ReplyTo: m.MessageID, Text: text})
		} else {
			err := b.withLink(ctx, j.principal, func(context.Context) error { return nil })
			if telegramUnauthorized(err) {
				return b.terminal(ctx, j, "cancelled")
			}
			if err != nil {
				return false
			}
			if !j.mode.Valid {
				active, err := b.cfg.Lifecycle.TelegramGoalsMode(ctx, j.principal.UserID, j.principal.AccountID, j.principal.LinkVersion)
				if err != nil {
					return false
				}
				mode := "food"
				if active {
					mode = "goals"
				}
				if _, err = b.db.ExecContext(ctx, "UPDATE telegram_jobs SET turn_mode=? WHERE id=? AND turn_mode IS NULL", mode, j.id); err != nil {
					return false
				}
				j.mode = sql.NullString{String: mode, Valid: true}
			}
			svc, release, err := b.cfg.Registry.Acquire(ctx, j.principal.AccountID)
			if err != nil {
				return false
			}
			defer release()
			o := b.bot.o
			o.AppToken = ""
			o.Now = func() time.Time { return j.accepted }
			o.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := j.principal
				lease, err := b.cfg.Lifecycle.BeginPrincipal(r.Context(), p.AccountID, "telegram", p.Generation)
				if err != nil {
					accountError(w, err)
					return
				}
				defer lease.Done()
				if err = b.withLink(r.Context(), p, func(context.Context) error { return nil }); err != nil {
					accountError(w, err)
					return
				}
				requestCtx := context.WithValue(lease.Context(), telegramPrincipalKey{}, p)
				principal := Principal{AccountID: p.AccountID, Scope: p.Scope}
				requestCtx = WithPrincipal(requestCtx, principal)
				requestCtx = context.WithValue(requestCtx, accountLeaseKey{}, &requestLease{lease: lease, lifecycle: b.cfg.Lifecycle, principal: principal, kind: "telegram"})
				requestCtx = context.WithValue(requestCtx, telegramLinkCheckKey{}, func(ctx context.Context) error { return b.checkLink(ctx, p) })
				if service, ok := svc.(*Service); ok && service.o.Consumer {
					loc, err := service.protocolRequestLocation(requestCtx, "")
					if err != nil {
						accountError(w, err)
						return
					}
					// Keep the account calendar outside the legacy hashed request.
					requestCtx = context.WithValue(requestCtx, protocolLocationKey{}, loc)
				}
				r.Header.Del("Authorization")
				r = r.WithContext(requestCtx)
				rec := httptest.NewRecorder()
				if command := strings.TrimSpace(j.msgs[0].Text); r.Method == http.MethodPost && (command == "/yes" || command == "/no" || command == "/undo") {
					service, ok := svc.(*Service)
					if !ok {
						accountError(rec, accounts.ErrInvalid)
					} else {
						b.telegramAction(rec, r, service, &j, command)
					}
				} else if j.mode.String == "goals" && strings.TrimSpace(j.msgs[0].Text) == "/save" && r.Method == http.MethodPost {
					service, ok := svc.(*Service)
					if !ok {
						accountError(rec, accounts.ErrInvalid)
					} else {
						service.gate(http.HandlerFunc(service.telegramSaveGoals)).ServeHTTP(rec, r)
					}
				} else {
					if service, ok := svc.(*Service); ok {
						service.serveAccount(rec, r)
					} else {
						svc.Handler().ServeHTTP(rec, r)
					}
				}
				if service, ok := svc.(*Service); ok && j.mode.String == "goals" && rec.Code == http.StatusOK {
					var response struct {
						EntryID string `json:"entry_id"`
						Status  string `json:"status"`
					}
					if json.Unmarshal(rec.Body.Bytes(), &response) == nil && response.Status == StatusDone && response.EntryID != "" {
						saved, err := service.telegramGoalsSaved(requestCtx, response.EntryID)
						if err == nil && saved {
							err = b.withLink(requestCtx, p, func(ctx context.Context) error {
								return b.cfg.Lifecycle.FinishTelegramGoals(ctx, p.UserID, p.AccountID, p.LinkVersion)
							})
						}
						if err != nil {
							accountError(w, err)
							return
						}
					}
				}
				for key, values := range rec.Header() {
					w.Header()[key] = values
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			})
			child := NewTelegramBot(o)
			child.accountMode = true
			child.goalsMode = j.mode.String == "goals"
			child.outbox = &replies
			if !child.handle(ctx, j.msgs) || ctx.Err() != nil {
				return false
			}
		}
		if err := b.completeWork(ctx, &j, replies); err != nil {
			return false
		}
	}
	return b.deliver(ctx, j)
}

// deliver records sending before I/O. An interrupted send never retries itself.
func (b *TelegramAccountsBot) deliver(ctx context.Context, j telegramAcceptedJob) bool {
	if j.delivery == "sending" {
		return b.terminal(ctx, j, "uncertain")
	}
	for j.replyIndex < len(j.replies) {
		send := func(ctx context.Context) error {
			if _, err := b.db.ExecContext(ctx, "UPDATE telegram_jobs SET delivery='sending',attempts=attempts+1 WHERE id=?", j.id); err != nil {
				return err
			}
			j.attempts++
			state, wait := b.bot.deliverReply(ctx, j.replies[j.replyIndex])
			switch state {
			case "sent":
				j.replyIndex++
				j.attempts = 0
				_, err := b.db.ExecContext(ctx, "UPDATE telegram_jobs SET delivery='pending',reply_index=?,attempts=0 WHERE id=?", j.replyIndex, j.id)
				return err
			case "pending":
				if j.attempts >= 3 {
					state = "failed"
				} else {
					if wait < b.bot.o.RetryWait {
						wait = b.bot.o.RetryWait
					}
					_, err := b.db.ExecContext(ctx, "UPDATE telegram_jobs SET delivery='pending',retry_at=? WHERE id=?", telegramStamp(time.Now().Add(wait)), j.id)
					if err != nil {
						return err
					}
					return errTelegramDeliveryRetry
				}
			}
			if !b.terminal(ctx, j, state) {
				return errors.New("telegram accounts: delivery receipt failed")
			}
			return errTelegramDeliveryTerminal
		}
		var err error
		if j.principal.AccountID != "" && j.kind != "unlink" && j.kind != "start" {
			err = b.withLink(ctx, j.principal, send)
		} else {
			err = send(ctx)
		}
		if telegramUnauthorized(err) {
			return b.terminal(ctx, j, "cancelled")
		}
		if errors.Is(err, errTelegramDeliveryTerminal) {
			return true
		}
		if err != nil {
			return false
		}
	}
	return b.terminal(ctx, j, "sent")
}

var errTelegramDeliveryRetry = errors.New("telegram delivery retry")
var errTelegramDeliveryTerminal = errors.New("telegram delivery terminal")

// deliverReply retries only a definite API rejection. Transport errors are uncertain.
func (b *TelegramBot) deliverReply(ctx context.Context, r telegramReply) (string, time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	var err error
	if len(r.Photo) > 0 {
		child := NewTelegramBot(b.o)
		child.accountMode = true
		err = child.sendPhoto(ctx, r.Chat, r.ReplyTo, r.Photo, r.Text)
	} else {
		text := telegramAccountText(r.Text)
		p := map[string]any{"chat_id": r.Chat, "text": text, "link_preview_options": map[string]any{"is_disabled": true}}
		if r.ReplyTo != 0 {
			p["reply_parameters"] = map[string]any{"message_id": r.ReplyTo, "allow_sending_without_reply": true}
		}
		err = b.call(ctx, "sendMessage", p, nil)
	}
	if err == nil {
		return "sent", 0
	}
	var te *tgError
	if errors.As(err, &te) {
		if te.code == 429 || te.code >= 500 {
			wait := 3 * time.Second
			if te.retryAfter > 0 {
				wait = time.Duration(te.retryAfter) * time.Second
			}
			return "pending", wait
		}
		if te.code >= 400 && te.code < 500 {
			return "failed", 0
		}
	}
	return "uncertain", 0
}

// telegramSaveTransport submits the explicit command through the goals guards.
type telegramSaveTransport struct{}

func (telegramSaveTransport) Call(_ context.Context, req TransportRequest) (json.RawMessage, TransportUsage, error) {
	var c ProtocolGoalsContext
	if err := json.Unmarshal(req.Context, &c); err != nil {
		return nil, TransportUsage{}, err
	}
	id := "missing-proposal"
	if c.Proposal != nil {
		id = c.Proposal.ID
	}
	raw, err := json.Marshal(turnproto.GoalsAnswer{ContextID: c.ContextID, Operations: []turnproto.GoalsOperation{{OpID: "save", Kind: "accept_proposal", Payload: turnproto.GoalsPayload{ProposalID: id}}}})
	return raw, TransportUsage{}, err
}

// telegramSaveGoals uses the same admission and executor as HTTP goals turns.
func (s *Service) telegramSaveGoals(w http.ResponseWriter, r *http.Request) {
	if err := s.acquireSlot(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	defer func() { <-s.slots }()
	in, inputErr := s.readLogInput(w, r)
	if inputErr != nil {
		writeErr(w, inputErr)
		return
	}
	if s.local == nil || !s.o.Consumer || in.Intent != "goals" {
		protocolHTTPError(w, ErrProtocolTurnDisabled)
		return
	}
	s.protocolRouteMu.Lock()
	defer s.protocolRouteMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.o.LogBudget)
	defer cancel()
	ctx, done, err := protocolJobLease(ctx)
	if err != nil {
		accountError(w, err)
		return
	}
	defer done()
	id, hash, err := s.protocolIngressIdentity(ctx, in.ClientID)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	if id != "" {
		if hash != in.hash() {
			protocolHTTPError(w, sqlstore.ErrConflict)
			return
		}
		out, err := PollProtocolTurn(ctx, s, id)
		if err != nil {
			protocolHTTPError(w, err)
			return
		}
		writeProtocolLog(w, out)
		return
	}
	now, at := s.o.Now(), s.o.Now()
	if in.LocalTime != "" {
		at, err = time.Parse(time.RFC3339, in.LocalTime)
		if err != nil || now.Sub(at) > 48*time.Hour || at.Sub(now) > 5*time.Minute {
			writeErr(w, errf(400, "bad_input", false, "invalid local_time"))
			return
		}
	}
	if err := s.rateCheck(now); err != nil {
		writeErr(w, err)
		return
	}
	loc, err := s.protocolRequestLocation(ctx, in.LocalTime)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	p, _ := TelegramPrincipalFromContext(ctx)
	audit, _ := json.Marshal(struct {
		IngressHash    string `json:"ingress_hash"`
		AccountID      string `json:"account_id"`
		Generation     int64  `json:"generation"`
		TelegramUserID int64  `json:"telegram_user_id"`
		LinkVersion    string `json:"link_version"`
	}{in.hash(), p.AccountID, p.Generation, p.UserID, p.LinkVersion})
	req := ProtocolTurnRequest{Transport: telegramSaveTransport{}, Request: ProtocolExecuteRequest{ClientID: in.ClientID, Metadata: audit, EffectiveAtExplicit: in.LocalTime != "", Context: ProtocolContextRequest{
		Turn:    ProtocolTurn{StateRevision: "admission", ReceivedAt: now, EffectiveAt: at, TZ: loc.String(), Date: accountDate(at, loc), Mode: "goals", Via: ViaTelegram, Provider: "telegram", Model: "save"},
		Message: ProtocolMessage{Text: in.Text},
	}}}
	ctx = context.WithValue(ctx, protocolAdmissionKey{}, &protocolAdmissionPhase{identity: admissionIdentity{in.ClientID, in.hash()}})
	out, err := RunProtocolTurn(ctx, s, req)
	if err != nil {
		protocolHTTPError(w, err)
		return
	}
	writeProtocolLog(w, out)
}

func (s *Service) telegramGoalsSaved(ctx context.Context, id string) (bool, error) {
	t, err := s.local.db.GetTurn(ctx, id)
	if err != nil {
		return false, err
	}
	result, err := protocolStoredResult(t, true)
	if err != nil {
		return false, err
	}
	return t.State == sqlstore.TurnCommitted && result.Receipt != nil && result.Receipt.Goals != nil && result.Receipt.Goals.Save != nil, nil
}

// Pin the action before dispatch so a retry cannot select a newer turn.
func (b *TelegramAccountsBot) telegramAction(w http.ResponseWriter, r *http.Request, s *Service, j *telegramAcceptedJob, command string) {
	if !s.o.Consumer || !s.o.TurnProtocolEnabled {
		writeErr(w, errf(409, "unavailable", false, "Food confirmation and undo are unavailable."))
		return
	}
	if !j.actionTarget.Valid {
		err := s.withAccountWrites(r.Context(), func(ctx context.Context) error {
			var target string
			var err error
			if command == "/undo" {
				s.stateMu.Lock()
				selection, selectErr := (&ProtocolExecutor{Service: s}).selectUndo(ctx)
				s.stateMu.Unlock()
				err = selectErr
				if err == nil {
					raw, marshalErr := json.Marshal(selection)
					target, err = string(raw), marshalErr
				}
			} else {
				target, err = s.telegramActionTarget(ctx, j.principal, command)
			}
			if err != nil {
				return err
			}
			_, err = b.db.ExecContext(r.Context(), "UPDATE telegram_jobs SET action_target=? WHERE id=? AND action_target IS NULL", target, j.id)
			if err == nil {
				j.actionTarget = sql.NullString{String: target, Valid: true}
			}
			return err
		})
		if err != nil {
			protocolHTTPError(w, err)
			return
		}
	}
	if j.actionTarget.String == "" {
		message := "There is no pending food confirmation in this chat."
		if command == "/undo" {
			message = protocolNothingToUndo
		}
		writeErr(w, errf(409, "unavailable", false, message))
		return
	}
	body := map[string]any{"client_id": tgClientID(j.msgs[0])}
	path := "/fuel/log"
	if command == "/undo" {
		var selection protocolUndoSelection
		if err := json.Unmarshal([]byte(j.actionTarget.String), &selection); err != nil {
			// An older queued command lacks a food snapshot. Never retarget it.
			selection.Refusal = protocolUndoConflict
		}
		if selection.Refusal != "" || selection.TurnID == "" {
			message := selection.Refusal
			if message == "" {
				message = protocolNothingToUndo
			}
			writeErr(w, errf(409, "unavailable", false, message))
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), protocolUndoKey{}, selection))
		path = "/fuel/turn/" + selection.TurnID + "/revert"
	} else {
		body["confirm"] = ProtocolConfirm{PendingID: j.actionTarget.String, Accept: command == "/yes"}
	}
	raw, _ := json.Marshal(body)
	request := r.Clone(r.Context())
	request.URL.Path = path
	request.Body = io.NopCloser(bytes.NewReader(raw))
	request.ContentLength = int64(len(raw))
	request.Header.Set("Content-Type", "application/json")
	s.serveAccount(w, request)
}

// Preserve the structured action footer when a long account reply is clipped.
func telegramAccountText(text string) string {
	runes := []rune(text)
	if len(runes) <= tgMaxText {
		return text
	}
	suffix := " ..."
	for _, action := range []string{"Undo: /undo", "Apply: /yes\nCancel: /no"} {
		if strings.HasSuffix(text, action) {
			suffix += "\n\n" + action
			break
		}
	}
	return string(runes[:tgMaxText-len([]rune(suffix))]) + suffix
}
