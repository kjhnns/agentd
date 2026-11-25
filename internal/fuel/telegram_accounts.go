package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

// TelegramAccounts resolves links without exposing credentials to the bot.
// *accounts.Store implements it.
type TelegramAccounts interface {
	ResolveTelegram(context.Context, int64) (accounts.Account, error)
	RedeemTelegramCode(context.Context, string, int64) (accounts.Account, error)
	UnlinkTelegram(context.Context, string, int64) error
	GetAccount(context.Context, string) (accounts.Account, error)
}

// TelegramAccountRegistry pins the account Service through replies and charts.
// *Registry implements it.
type TelegramAccountRegistry interface {
	Acquire(context.Context, string) (AccountService, func(), error)
}

// TelegramPrincipal identifies durable channel work without an app token.
type TelegramPrincipal struct {
	AccountID  string `json:"account_id"`
	Kind       string `json:"kind"`
	TokenID    string `json:"token_id,omitempty"`
	Scope      string `json:"scope"`
	UserID     int64  `json:"user_id"`
	Generation int64  `json:"generation"`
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
	} {
		if _, err = db.Exec(q); err != nil {
			return fail(err)
		}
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
			b.signal()
		}
	}
	return ctx.Err()
}

// accept binds an account once and advances the cursor in the same transaction.
func (b *TelegramAccountsBot) accept(ctx context.Context, j tgJob, offset int64) error {
	key := "update-" + strconv.FormatInt(j.first, 10)
	if len(j.msgs) > 0 {
		key = tgClientID(j.msgs[0])
	}
	var exists int
	err := b.db.QueryRowContext(ctx, "SELECT 1 FROM telegram_jobs WHERE job_key=?", key).Scan(&exists)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var p TelegramPrincipal
	done := true
	msgs := j.msgs
	now := b.bot.o.Now()
	if exists == 0 && len(msgs) > 0 {
		m := msgs[0]
		text := strings.Fields(m.Text)
		switch {
		case len(text) > 0 && text[0] == "/start" && len(text) > 1:
			reply := tgBadCode
			if len(text) == 2 {
				_, err := b.cfg.Accounts.RedeemTelegramCode(ctx, text[1], m.From.ID)
				if err == nil {
					reply = tgLinked
				} else if !errors.Is(err, accounts.ErrCode) && !errors.Is(err, accounts.ErrInactive) && !errors.Is(err, accounts.ErrUnauthorized) {
					return err
				}
			}
			b.bot.send(ctx, m.Chat.ID, m.MessageID, reply)
		default:
			a, err := b.cfg.Accounts.ResolveTelegram(ctx, m.From.ID)
			if err != nil {
				if !errors.Is(err, accounts.ErrUnauthorized) && !errors.Is(err, accounts.ErrNotFound) && !errors.Is(err, accounts.ErrInactive) {
					return err
				}
				if err = b.notice(ctx, m); err != nil {
					return err
				}
			} else if len(text) == 1 && text[0] == "/unlink" {
				if err := b.cfg.Accounts.UnlinkTelegram(ctx, a.ID, m.From.ID); err != nil {
					return err
				}
				b.bot.send(ctx, m.Chat.ID, m.MessageID, tgUnlinkedDone)
			} else {
				a, err = b.cfg.Accounts.GetAccount(ctx, a.ID)
				if err != nil {
					return err
				}
				if a.Status != accounts.StatusActive {
					return accounts.ErrInactive
				}
				state, err := b.cfg.Lifecycle.State(ctx, a.ID)
				if err != nil {
					return err
				}
				if state.Status != accounts.StatusActive || state.CleanupPending {
					return accounts.ErrInactive
				}
				p = TelegramPrincipal{AccountID: a.ID, Kind: ViaTelegram, Scope: accounts.ScopeFull, UserID: m.From.ID, Generation: state.Generation}
				done = false
			}
		}
	}
	if done {
		msgs = nil
	}
	principal, err := json.Marshal(p)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO telegram_jobs(job_key,principal,messages,accepted_at,done) VALUES(?,?,?,?,?)`, key, principal, payload, now.UTC().Format(time.RFC3339Nano), done); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE telegram_cursor SET offset=max(offset,?) WHERE id=1", offset); err != nil {
		return err
	}
	return tx.Commit()
}

// Reserve the notice before sending so crashes cannot bypass the rate limit.
func (b *TelegramAccountsBot) notice(ctx context.Context, m *tgMessage) error {
	now := b.bot.o.Now().UTC()
	result, err := b.db.ExecContext(ctx, `INSERT INTO telegram_notices(chat,sent_at) VALUES(?,?) ON CONFLICT(chat) DO UPDATE SET sent_at=excluded.sent_at WHERE sent_at<=?`, m.Chat.ID, now.Format("2006-01-02T15:04:05.000000000Z"), now.Add(-time.Minute).Format("2006-01-02T15:04:05.000000000Z"))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n > 0 {
		b.bot.send(ctx, m.Chat.ID, m.MessageID, tgUnlinked)
	}
	return err
}

type telegramAcceptedJob struct {
	id        int64
	principal TelegramPrincipal
	msgs      []*tgMessage
	accepted  time.Time
	retry     time.Time
}

func (b *TelegramAccountsBot) pending(ctx context.Context) ([]telegramAcceptedJob, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT id,principal,messages,accepted_at,retry_at FROM telegram_jobs WHERE done=0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []telegramAcceptedJob
	for rows.Next() {
		var j telegramAcceptedJob
		var p, m []byte
		var at, retry string
		if err := rows.Scan(&j.id, &p, &m, &at, &retry); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(p, &j.principal); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(m, &j.msgs); err != nil {
			return nil, err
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
		if _, ok := TelegramPrincipalFromContext(context.WithValue(ctx, telegramPrincipalKey{}, j.principal)); !ok || len(j.msgs) == 0 {
			return nil, errors.New("telegram accounts: corrupt job")
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// dispatch reserves at most one worker per account, including pending replies.
// A retry releases its worker but keeps its place ahead of later account jobs.
func (b *TelegramAccountsBot) dispatch(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	busy := map[string]bool{}
	completed := make(chan telegramAcceptedJob, b.cfg.Workers)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		jobs, err := b.pending(ctx)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, j := range jobs {
			id := j.principal.AccountID
			if seen[id] {
				continue
			}
			seen[id] = true
			if busy[id] || len(busy) >= b.cfg.Workers || time.Now().Before(j.retry) {
				continue
			}
			busy[id] = true
			workers.Add(1)
			go func(j telegramAcceptedJob) {
				defer workers.Done()
				done := b.execute(ctx, j)
				if ctx.Err() == nil {
					retry := time.Now().Add(b.bot.o.RetryWait).UTC().Format(time.RFC3339Nano)
					if _, err := b.db.ExecContext(ctx, "UPDATE telegram_jobs SET done=?,retry_at=?,messages=CASE WHEN ? THEN NULL ELSE messages END WHERE id=?", done, retry, done, j.id); err != nil {
						// A failed receipt write leaves the original job replayable.
						telegramPause(ctx, b.bot.o.RetryWait)
					}
				}
				completed <- j
			}(j)
		}
		select {
		case <-ctx.Done():
		case j := <-completed:
			delete(busy, j.principal.AccountID)
		case <-b.wake:
		case <-tick.C:
		}
	}
	return ctx.Err()
}

func (b *TelegramAccountsBot) execute(ctx context.Context, j telegramAcceptedJob) bool {
	a, err := b.cfg.Accounts.GetAccount(ctx, j.principal.AccountID)
	if errors.Is(err, accounts.ErrNotFound) || err == nil && a.Status != accounts.StatusActive {
		return true
	}
	if err != nil {
		return false
	}
	state, err := b.cfg.Lifecycle.State(ctx, j.principal.AccountID)
	if err != nil {
		return false
	}
	if state.Status != accounts.StatusActive || state.CleanupPending || state.Generation != j.principal.Generation {
		return true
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
		a, err := b.cfg.Accounts.GetAccount(r.Context(), j.principal.AccountID)
		if err != nil || a.Status != accounts.StatusActive {
			accountError(w, accounts.ErrUnauthorized)
			return
		}
		p := j.principal
		state, err := b.cfg.Lifecycle.State(r.Context(), p.AccountID)
		if err != nil || state.Status != accounts.StatusActive || state.CleanupPending || state.Generation != p.Generation {
			accountError(w, accounts.ErrUnauthorized)
			return
		}
		requestCtx := context.WithValue(r.Context(), telegramPrincipalKey{}, p)
		requestCtx = WithPrincipal(requestCtx, Principal{AccountID: p.AccountID, Scope: p.Scope})
		r.Header.Del("Authorization")
		// LIFECYCLE SEAM: the Service must authorize the actual commit, after model work.
		// Use the doc.go flow: lease, err := lifecycle.Begin(ctx, accountID, tokenID)
		// defer lease.Done(); return lease.Commit(func(commitCtx context.Context) error {
		//     return commitAccountData(commitCtx)
		// })
		// Recovery uses lifecycle.BeginGeneration(ctx, p.AccountID, p.TokenID, p.Generation).
		// Both calls currently reject an empty tokenID. Add token-less telegram
		// support and read TelegramPrincipalFromContext in the Service gate first.
		svc.Handler().ServeHTTP(w, r.WithContext(requestCtx))
	})
	child := NewTelegramBot(o)
	child.accountMode = true
	return child.handle(ctx, j.msgs)
}
