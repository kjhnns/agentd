package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

// telegramTestLinks models the required atomic account-store command API.
// Its receipts survive queue restarts because the fake account store stays alive.
type telegramTestLinks struct {
	mu         sync.Mutex
	store      *accounts.Store
	path       string
	receipts   map[int64]string
	loseResult bool
}

func (s *telegramTestLinks) ResolveTelegramLink(ctx context.Context, user int64) (TelegramLink, error) {
	db, err := sql.Open("sqlite", s.path)
	if err != nil {
		return TelegramLink{}, err
	}
	defer db.Close()
	var link TelegramLink
	err = db.QueryRowContext(ctx, `SELECT l.account_id,l.linked_at FROM telegram_links l JOIN accounts a ON a.id=l.account_id WHERE l.telegram_user_id=? AND a.status='active'`, user).Scan(&link.AccountID, &link.Version)
	if errors.Is(err, sql.ErrNoRows) {
		err = accounts.ErrUnauthorized
	}
	return link, err
}

func (s *telegramTestLinks) ExecuteTelegramCommand(ctx context.Context, c TelegramCommand) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if result, ok := s.receipts[c.UpdateID]; ok {
		return result, nil
	}
	result := "invalid"
	if c.Name == "start" {
		_, err := s.store.RedeemTelegramCode(ctx, c.Code, c.UserID)
		if err == nil {
			result = "linked"
		} else if !errors.Is(err, accounts.ErrCode) && !telegramUnauthorized(err) {
			return "", err
		}
	} else {
		link, err := s.ResolveTelegramLink(ctx, c.UserID)
		if err != nil && !telegramUnauthorized(err) {
			return "", err
		}
		result = "stale"
		if err == nil && link == c.Link {
			if err = s.store.UnlinkTelegram(ctx, link.AccountID, c.UserID); err != nil {
				return "", err
			}
			result = "unlinked"
		}
	}
	s.receipts[c.UpdateID] = result
	if s.loseResult {
		s.loseResult = false
		return "", errors.New("lost committed command response")
	}
	return result, nil
}

func telegramExecuteKind(t *testing.T, b *TelegramAccountsBot, kind string) {
	t.Helper()
	jobs, err := b.pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.kind == kind && !b.execute(context.Background(), j) {
			t.Fatal("job failed", kind)
		}
	}
}

type telegramTestService struct{ h http.Handler }

func (s telegramTestService) Handler() http.Handler { return s.h }
func (s telegramTestService) Close()                {}

type telegramTestRegistry struct {
	mu                               sync.Mutex
	handlers                         map[string]http.Handler
	active, peak, acquired, released int
}

func (r *telegramTestRegistry) Acquire(ctx context.Context, id string) (AccountService, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.handlers[id]
	if h == nil {
		return nil, nil, accounts.ErrNotFound
	}
	r.active++
	r.acquired++
	if r.active > r.peak {
		r.peak = r.active
	}
	var once sync.Once
	return telegramTestService{h}, func() { once.Do(func() { r.mu.Lock(); r.active--; r.released++; r.mu.Unlock() }) }, nil
}

type telegramAccountFixture struct {
	store     *accounts.Store
	lifecycle *accounts.Lifecycle
	a, b      accounts.Account
	api       *fakeTG
	registry  *telegramTestRegistry
	opts      TelegramOptions
	cfg       TelegramAccountsOptions
	path      string
}

func newTelegramAccountFixture(t *testing.T) *telegramAccountFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "accounts.sqlite")
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	owner, err := accounts.AcquireOwner(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close() })
	lifecycle, err := accounts.NewLifecycle(ctx, store, owner, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAccount(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateAccount(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for user, id := range map[int64]string{tgJoe: a.ID, tgElse: b.ID} {
		code, err := store.CreateLinkCode(ctx, id, accounts.PurposeTelegram)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.RedeemTelegramCode(ctx, code, user); err != nil {
			t.Fatal(err)
		}
	}
	api := newFakeTG(t)
	registry := &telegramTestRegistry{handlers: map[string]http.Handler{}}
	opts := TelegramOptions{Token: tgTok, StateDir: root, API: "http://telegram.test", Client: api.client, DisableGauges: true, RetryWait: 20 * time.Millisecond, PollSecs: 1}
	cfg := TelegramAccountsOptions{AccountsEnabled: true, Accounts: store, Lifecycle: lifecycle, Registry: registry, Workers: 2, Links: &telegramTestLinks{store: store, path: path, receipts: map[int64]string{}}, LinkCommits: true}
	return &telegramAccountFixture{store, lifecycle, a, b, api, registry, opts, cfg, path}
}
func (f *telegramAccountFixture) bot(t *testing.T) *TelegramAccountsBot {
	t.Helper()
	b, err := NewTelegramAccountsBot(f.opts, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}
func telegramMessage(user, id int64, text string) *tgMessage {
	m := &tgMessage{MessageID: id, Text: text, Date: time.Now().Unix()}
	m.From = &struct {
		ID int64 `json:"id"`
	}{user}
	m.Chat.ID = user
	m.Chat.Type = "private"
	return m
}
func telegramPush(f *fakeTG, id int, m *tgMessage) {
	raw, _ := json.Marshal(m)
	var msg map[string]any
	_ = json.Unmarshal(raw, &msg)
	f.push(id, msg)
}
func telegramAccept(t *testing.T, b *TelegramAccountsBot, id int64, m *tgMessage) {
	t.Helper()
	if err := b.accept(context.Background(), tgJob{first: id, msgs: []*tgMessage{m}}, id); err != nil {
		t.Fatal(err)
	}
}
func telegramWait(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for Telegram work")
}
func telegramRun(t *testing.T, b *TelegramAccountsBot, dispatchOnly bool) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		if dispatchOnly {
			done <- b.dispatch(ctx)
		} else {
			done <- b.Run(ctx)
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("run: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Telegram did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}
func telegramAnswer(w http.ResponseWriter) {
	_ = json.NewEncoder(w).Encode(LogResponse{Status: StatusDone, Blocks: []Block{textBlock("Logged.")}})
}
func telegramCheckPrincipal(t *testing.T, r *http.Request, id string) {
	t.Helper()
	p, ok := TelegramPrincipalFromContext(r.Context())
	if !ok || p.AccountID != id || p.Kind != "telegram" || p.TokenID != "" || p.Scope != accounts.ScopeFull {
		t.Errorf("principal: %+v (%v), want %s", p, ok, id)
	}
	if r.Header.Get("Authorization") != "" {
		t.Error("Telegram request used a bearer token")
	}
	if r.Method == "POST" && viaOf(r.Context()) != ViaTelegram {
		t.Error("missing Telegram duplicate-guard marker")
	}
}

func TestTelegramAccountsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*telegramAccountFixture)
		bad    bool
	}{
		{"disabled", func(f *telegramAccountFixture) { f.cfg.AccountsEnabled = false }, true},
		{"no accounts", func(f *telegramAccountFixture) { f.cfg.Accounts = nil }, true},
		{"no lifecycle", func(f *telegramAccountFixture) { f.cfg.Lifecycle = nil }, true},
		{"no registry", func(f *telegramAccountFixture) { f.cfg.Registry = nil }, true},
		{"no links", func(f *telegramAccountFixture) { f.cfg.Links = nil }, true},
		{"no commit wiring", func(f *telegramAccountFixture) { f.cfg.LinkCommits = false }, true},
		{"no state", func(f *telegramAccountFixture) { f.opts.StateDir = "" }, true},
		{"negative workers", func(f *telegramAccountFixture) { f.cfg.Workers = -1 }, true},
		{"default workers", func(f *telegramAccountFixture) { f.cfg.Workers = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			tc.mutate(f)
			b, err := NewTelegramAccountsBot(f.opts, f.cfg)
			if tc.bad {
				if err == nil {
					b.Close()
					t.Fatal("accepted invalid configuration")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if b.cfg.Workers != 4 {
				t.Fatalf("workers=%d", b.cfg.Workers)
			}
		})
	}
}

func TestTelegramAccountsPrivateAlbums(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*tgMessage)
		allowed bool
	}{
		{"private", func(*tgMessage) {}, true},
		{"group", func(m *tgMessage) { m.Chat.Type = "group" }, false},
		{"foreign chat", func(m *tgMessage) { m.Chat.ID++ }, false},
		{"no sender", func(m *tgMessage) { m.From = nil }, false},
		{"zero sender", func(m *tgMessage) { m.From.ID = 0; m.Chat.ID = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := telegramMessage(tgJoe, 1, "test")
			tc.modify(m)
			if telegramPrivate(m) != tc.allowed {
				t.Fatal("wrong private-chat check")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		users  []int64
		groups []string
		sizes  []int
	}{
		{"same album", []int64{tgJoe, tgJoe}, []string{"g", "g"}, []int{2}},
		{"same id different chats", []int64{tgJoe, tgElse, tgJoe}, []string{"g", "g", "g"}, []int{2, 1}},
		{"different albums", []int64{tgJoe, tgJoe}, []string{"g", "h"}, []int{1, 1}},
		{"four photos maximum", []int64{tgJoe, tgJoe, tgJoe, tgJoe, tgJoe}, []string{"g", "g", "g", "g", "g"}, []int{5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ups []tgUpdate
			for i, user := range tc.users {
				m := telegramMessage(user, int64(i+1), "")
				m.MediaGroupID = tc.groups[i]
				ups = append(ups, tgUpdate{int64(i + 1), m})
			}
			jobs := telegramAccountJobs(ups)
			var sizes []int
			for _, j := range jobs {
				sizes = append(sizes, j.size)
				if len(j.msgs) > maxImages {
					t.Fatal("too many photos")
				}
			}
			if !reflect.DeepEqual(sizes, tc.sizes) {
				t.Fatalf("sizes=%v, want %v", sizes, tc.sizes)
			}
		})
	}
}

func TestTelegramAccountsLinkCodes(t *testing.T) {
	for _, tc := range []struct {
		name, purpose string
		used, expired bool
		suffix        string
		want          string
	}{
		{name: "good", purpose: accounts.PurposeTelegram, want: tgLinked},
		{name: "used", purpose: accounts.PurposeTelegram, used: true, want: tgBadCode},
		{name: "expired", purpose: accounts.PurposeTelegram, expired: true, want: tgBadCode},
		{name: "wrong purpose", purpose: accounts.PurposeWeb, want: tgBadCode},
		{name: "extra argument", purpose: accounts.PurposeTelegram, suffix: " extra", want: tgBadCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			ctx := context.Background()
			code, err := f.store.CreateLinkCode(ctx, f.b.ID, tc.purpose)
			if err != nil {
				t.Fatal(err)
			}
			if tc.used {
				if _, err = f.store.RedeemTelegramCode(ctx, code, 99); err != nil {
					t.Fatal(err)
				}
			}
			if tc.expired {
				db, err := sql.Open("sqlite", f.path)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("UPDATE link_codes SET expires_at=?", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "/start "+code+tc.suffix))
			telegramExecuteKind(t, b, "start")
			got := f.api.sentTexts()
			if !reflect.DeepEqual(got, []string{tc.want}) {
				t.Fatalf("reply=%v", got)
			}
			a, err := f.store.ResolveTelegram(ctx, tgJoe)
			if err != nil {
				t.Fatal(err)
			}
			want := f.a.ID
			if tc.want == tgLinked {
				want = f.b.ID
			}
			if a.ID != want {
				t.Fatalf("linked to %s, want %s", a.ID, want)
			}
			pending, err := b.pending(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatalf("link command queued food: %v %v", pending, err)
			}
			// A Telegram redelivery must not consume the code twice or send another reply.
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "/start "+code+tc.suffix))
			if len(f.api.sentTexts()) != 1 {
				t.Fatal("command replayed")
			}
		})
	}
}

func TestTelegramAccountsUnlinkedRateLimit(t *testing.T) {
	f := newTelegramAccountFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.opts.Now = func() time.Time { return now }
	b := f.bot(t)
	for i, tc := range []struct {
		name    string
		advance time.Duration
		user    int64
		want    int
	}{
		{"first", 0, 99, 1}, {"same minute", 59 * time.Second, 99, 1},
		{"other chat", 0, 100, 2}, {"next minute", time.Second, 99, 3},
		{"same instant", 0, 99, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = now.Add(tc.advance)
			telegramAccept(t, b, int64(i+1), telegramMessage(tc.user, int64(i+1), "food"))
			telegramExecuteKind(t, b, "notice")
			texts := f.api.sentTexts()
			if len(texts) != tc.want {
				t.Fatalf("replies=%v", texts)
			}
			for _, s := range texts {
				if s != tgUnlinked || strings.Contains(s, "\n") {
					t.Fatalf("instructions=%q", s)
				}
			}
		})
	}
	// The limit survives restart.
	b.Close()
	b = f.bot(t)
	telegramAccept(t, b, 20, telegramMessage(99, 20, "food"))
	if len(f.api.sentTexts()) != 3 {
		t.Fatal("restart reset notice limit")
	}
}

func TestTelegramAccountsDurableAcceptance(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			if fail {
				if _, err := b.db.Exec(`CREATE TRIGGER fail_cursor BEFORE UPDATE ON telegram_cursor BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
			}
			err := b.accept(context.Background(), tgJob{first: 1, msgs: []*tgMessage{telegramMessage(tgJoe, 1, "food")}}, 1)
			if (err != nil) != fail {
				t.Fatalf("accept=%v", err)
			}
			var offset, count int
			if err = b.db.QueryRow("SELECT offset FROM telegram_cursor").Scan(&offset); err != nil {
				t.Fatal(err)
			}
			if err = b.db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 1
			if fail {
				want = 0
			}
			if offset != want || count != want {
				t.Fatalf("offset=%d jobs=%d", offset, count)
			}
		})
	}
}

func TestTelegramAccountsUnlinkRelinkRetryRestart(t *testing.T) {
	for _, tc := range []struct {
		name            string
		relink, restart bool
	}{
		{"unlink", false, false}, {"relink", true, false}, {"restart after unlink", false, true}, {"restart after relink", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			ctx := context.Background()
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "first"))
			jobs, err := b.pending(ctx)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("pending: %v %v", jobs, err)
			}
			var calls []string
			for _, id := range []string{f.a.ID, f.b.ID} {
				id := id
				f.registry.handlers[id] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					telegramCheckPrincipal(t, r, id)
					calls = append(calls, id)
					if len(calls) == 1 {
						w.WriteHeader(503)
						return
					}
					telegramAnswer(w)
				})
			}
			if b.execute(ctx, jobs[0]) {
				t.Fatal("transient failure was completed")
			}
			telegramAccept(t, b, 2, telegramMessage(tgJoe, 2, "/unlink"))
			telegramExecuteKind(t, b, "unlink")
			if _, err = f.store.ResolveTelegram(ctx, tgJoe); !errors.Is(err, accounts.ErrUnauthorized) {
				t.Fatalf("unlink=%v", err)
			}
			if tc.relink {
				code, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				telegramAccept(t, b, 3, telegramMessage(tgJoe, 3, "/start "+code))
				telegramExecuteKind(t, b, "start")
			}
			if tc.restart {
				b.Close()
				b = f.bot(t)
			}
			// Even redelivery after relinking keeps the first account and payload.
			telegramAccept(t, b, 4, telegramMessage(tgJoe, 1, "first"))
			jobs, err = b.pending(ctx)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("pending: %v %v", jobs, err)
			}
			if jobs[0].principal.AccountID != f.a.ID {
				t.Fatal("accepted job moved accounts")
			}
			if !b.execute(ctx, jobs[0]) {
				t.Fatal("retry failed")
			}
			if !reflect.DeepEqual(calls, []string{f.a.ID}) {
				t.Fatalf("dispatch=%v", calls)
			}
			if tc.relink {
				telegramAccept(t, b, 5, telegramMessage(tgJoe, 5, "second"))
				jobs, err = b.pending(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if jobs[len(jobs)-1].principal.AccountID != f.b.ID {
					t.Fatal("new job did not follow relink")
				}
			}
		})
	}
}

func TestTelegramAccountsInterleavedSlowAlbum(t *testing.T) {
	f := newTelegramAccountFixture(t)
	b := f.bot(t)
	slow := make(chan struct{})
	started := make(chan struct{}, 1)
	var mu sync.Mutex
	calls := map[string][]string{}
	for _, id := range []string{f.a.ID, f.b.ID} {
		id := id
		f.registry.handlers[id] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			telegramCheckPrincipal(t, r, id)
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			defer r.MultipartForm.RemoveAll()
			text := r.FormValue("text")
			if text == "slow" {
				started <- struct{}{}
				select {
				case <-slow:
				case <-r.Context().Done():
					return
				}
			}
			mu.Lock()
			calls[id] = append(calls[id], text)
			mu.Unlock()
			if text == "album" && len(r.MultipartForm.File["image"]) != 2 {
				t.Error("album split")
			}
			telegramAnswer(w)
		})
	}
	telegramPush(f.api, 1, telegramMessage(tgJoe, 1, "slow"))
	telegramPush(f.api, 2, telegramMessage(tgElse, 2, "B1"))
	for i := 3; i <= 5; i++ {
		if i == 4 {
			telegramPush(f.api, i, telegramMessage(tgElse, int64(i), "B2"))
			continue
		}
		m := telegramMessage(tgJoe, int64(i), "")
		m.MediaGroupID = "album1"
		m.Caption = "album"
		m.Photo = []struct {
			FileID   string `json:"file_id"`
			FileSize int64  `json:"file_size"`
		}{{"photo", 3}}
		telegramPush(f.api, i, m)
	}
	f.api.files["photo"] = []byte("jpg")
	stop := telegramRun(t, b, false)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow account never started")
	}
	telegramWait(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(calls[f.b.ID]) == 2 })
	telegramWait(t, func() bool {
		var offset int
		_ = b.db.QueryRow("SELECT offset FROM telegram_cursor").Scan(&offset)
		return offset == 5
	})
	mu.Lock()
	if len(calls[f.a.ID]) != 0 {
		t.Error("album overtook slow job")
	}
	mu.Unlock()
	close(slow)
	telegramWait(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(calls[f.a.ID]) == 2 })
	stop()
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(calls[f.a.ID], []string{"slow", "album"}) || !reflect.DeepEqual(calls[f.b.ID], []string{"B1", "B2"}) {
		t.Fatalf("order=%v", calls)
	}
	f.registry.mu.Lock()
	defer f.registry.mu.Unlock()
	if f.registry.peak > 2 || f.registry.active != 0 || f.registry.acquired != f.registry.released {
		t.Fatalf("registry refs: %+v", f.registry)
	}
}

func TestTelegramAccountsRecoveryAndPendingOrder(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "first"))
			telegramAccept(t, b, 2, telegramMessage(tgJoe, 2, "second"))
			b.Close()
			b = f.bot(t)
			var mu sync.Mutex
			var calls []string
			polled := false
			f.registry.handlers[f.a.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				telegramCheckPrincipal(t, r, f.a.ID)
				mu.Lock()
				defer mu.Unlock()
				if r.Method == "GET" {
					polled = true
					telegramAnswer(w)
					return
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					return
				}
				defer r.MultipartForm.RemoveAll()
				text := r.FormValue("text")
				calls = append(calls, text)
				if text == "second" && pending && !polled {
					t.Error("second job overtook pending first turn")
				}
				if text == "first" && pending {
					w.WriteHeader(202)
					_ = json.NewEncoder(w).Encode(LogResponse{Status: StatusPending, EntryID: "en_test"})
					return
				}
				telegramAnswer(w)
			})
			stop := telegramRun(t, b, true)
			telegramWait(t, func() bool {
				var n int
				_ = b.db.QueryRow("SELECT count(*) FROM telegram_jobs WHERE done=0").Scan(&n)
				return n == 0
			})
			stop()
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(calls, []string{"first", "second"}) {
				t.Fatalf("recovery=%v", calls)
			}
		})
	}
}

func TestTelegramAccountsInactive(t *testing.T) {
	for _, stage := range []string{"before acceptance", "after acceptance"} {
		t.Run(stage, func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			ctx := context.Background()
			if stage == "after acceptance" {
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			}
			if err := f.lifecycle.Disable(ctx, f.a.ID); err != nil {
				t.Fatal(err)
			}
			if stage == "before acceptance" {
				telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			}
			jobs, err := b.pending(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, j := range jobs {
				if !b.execute(ctx, j) {
					t.Fatal("inactive job retried")
				}
			}
			f.registry.mu.Lock()
			defer f.registry.mu.Unlock()
			if f.registry.acquired != 0 {
				t.Fatal("inactive account opened")
			}
		})
	}
}

func TestTelegramAccountsGaugesIsolation(t *testing.T) {
	f := newTelegramAccountFixture(t)
	f.opts.DisableGauges = false
	var mu sync.Mutex
	var snapshots []string
	for _, id := range []string{f.a.ID, f.b.ID} {
		id := id
		f.registry.handlers[id] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			telegramCheckPrincipal(t, r, id)
			if r.URL.Path != "/fuel/snapshot" {
				t.Errorf("unexpected request %s", r.URL.Path)
			}
			mu.Lock()
			snapshots = append(snapshots, id)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(gaugeFixture())
		})
	}
	var photos []string
	f.opts.Client = &http.Client{Transport: telegramTestTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendPhoto") {
			t.Errorf("unexpected Bot API request %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		photos = append(photos, r.FormValue("chat_id"))
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	})}}
	b := f.bot(t)
	for i, user := range []int64{tgJoe, tgElse} {
		telegramAccept(t, b, int64(i+1), telegramMessage(user, int64(i+1), "/gauges"))
	}
	jobs, err := b.pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if !b.execute(context.Background(), j) {
			t.Fatal("gauges failed")
		}
	}
	if !reflect.DeepEqual(snapshots, []string{f.a.ID, f.b.ID}) || !reflect.DeepEqual(photos, []string{fmt.Sprint(tgJoe), fmt.Sprint(tgElse)}) {
		t.Fatalf("snapshots=%v photos=%v", snapshots, photos)
	}
}

func TestTelegramLegacyModeInProcess(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		user       int64
		wantCalls  int
		wantReply  string
	}{
		{"allowed text", "food", tgJoe, 1, "Logged."},
		{"other user", "food", tgElse, 0, ""},
		{"help", "/start", tgJoe, 0, tgHelp},
		{"unlink remains text", "/unlink", tgJoe, 1, "Logged."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeTG(t)
			calls := 0
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("Authorization") != "Bearer legacy" || viaOf(r.Context()) != ViaTelegram {
					t.Error("legacy authentication changed")
				}
				if _, ok := TelegramPrincipalFromContext(r.Context()); ok {
					t.Error("legacy acquired account principal")
				}
				telegramAnswer(w)
			})
			b := NewTelegramBot(TelegramOptions{Token: tgTok, AllowUser: tgJoe, API: "http://telegram.test", Client: api.client, AppToken: "legacy", Handler: h, DisableGauges: true})
			jobs := tgJobs([]tgUpdate{{1, telegramMessage(tc.user, 1, tc.text)}}, b.allowed)
			if jobs[0].msgs != nil && !b.handle(context.Background(), jobs[0].msgs) {
				t.Fatal("legacy failed")
			}
			b.replies.Wait()
			if calls != tc.wantCalls {
				t.Fatalf("calls=%d", calls)
			}
			texts := api.sentTexts()
			if tc.wantReply == "" {
				if len(texts) != 0 {
					t.Fatalf("unexpected replies=%v", texts)
				}
			} else if len(texts) != 1 || texts[0] != tc.wantReply {
				t.Fatalf("replies=%v", texts)
			}
		})
	}
}

func TestTelegramAccountsPrincipalCannotComeFromWire(t *testing.T) {
	for _, header := range []string{"X-Account-ID", "X-Telegram-User", "Authorization"} {
		t.Run(header, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/fuel/log", nil)
			r.Header.Set(header, "ac_00000000000000000000")
			if _, ok := TelegramPrincipalFromContext(r.Context()); ok {
				t.Fatal("wire forged Telegram principal")
			}
		})
	}
}

func TestTelegramAccountsRetryKeepsOrder(t *testing.T) {
	for _, workers := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			f.cfg.Workers = workers
			f.opts.RetryWait = 100 * time.Millisecond
			b := f.bot(t)
			var mu sync.Mutex
			var calls []string
			tries := 0
			for _, id := range []string{f.a.ID, f.b.ID} {
				id := id
				f.registry.handlers[id] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					telegramCheckPrincipal(t, r, id)
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
						return
					}
					defer r.MultipartForm.RemoveAll()
					text := r.FormValue("text")
					mu.Lock()
					defer mu.Unlock()
					calls = append(calls, text)
					if text == "A1" {
						tries++
						if tries == 1 {
							w.WriteHeader(503)
							return
						}
					}
					if text == "A2" && tries < 2 {
						t.Error("later account job passed retry")
					}
					telegramAnswer(w)
				})
			}
			for i, m := range []*tgMessage{telegramMessage(tgJoe, 1, "A1"), telegramMessage(tgJoe, 2, "A2"), telegramMessage(tgElse, 3, "B1")} {
				telegramAccept(t, b, int64(i+1), m)
			}
			stop := telegramRun(t, b, true)
			telegramWait(t, func() bool {
				var n int
				_ = b.db.QueryRow("SELECT count(*) FROM telegram_jobs WHERE done=0").Scan(&n)
				return n == 0
			})
			stop()
			mu.Lock()
			defer mu.Unlock()
			var a []string
			for _, c := range calls {
				if strings.HasPrefix(c, "A") {
					a = append(a, c)
				}
			}
			if !reflect.DeepEqual(a, []string{"A1", "A1", "A2"}) {
				t.Fatalf("retry order=%v", calls)
			}
			f.registry.mu.Lock()
			defer f.registry.mu.Unlock()
			if f.registry.peak > workers {
				t.Fatalf("workers=%d peak=%d", workers, f.registry.peak)
			}
		})
	}
}

func TestTelegramAccountsInterruptedWorkRestarts(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			f := newTelegramAccountFixture(t)
			b := f.bot(t)
			telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
			started := make(chan struct{}, 1)
			f.registry.handlers[f.a.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				started <- struct{}{}
				if pending {
					w.WriteHeader(202)
					_ = json.NewEncoder(w).Encode(LogResponse{Status: StatusPending, EntryID: "en_test"})
					return
				}
				<-r.Context().Done()
			})
			stop := telegramRun(t, b, true)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("job never started")
			}
			stop()
			b.Close()
			b = f.bot(t)
			jobs, err := b.pending(context.Background())
			if err != nil || len(jobs) != 1 {
				t.Fatalf("unfinished job lost: %v %v", jobs, err)
			}
			f.registry.handlers[f.a.ID] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { telegramCheckPrincipal(t, r, f.a.ID); telegramAnswer(w) })
			stop = telegramRun(t, b, true)
			telegramWait(t, func() bool {
				var n int
				_ = b.db.QueryRow("SELECT count(*) FROM telegram_jobs WHERE done=0").Scan(&n)
				return n == 0
			})
			stop()
			var retained int
			if err := b.db.QueryRow("SELECT count(*) FROM telegram_jobs WHERE messages IS NOT NULL").Scan(&retained); err != nil {
				t.Fatal(err)
			}
			if retained != 0 {
				t.Fatal("completed queue retained food payload")
			}
		})
	}
}

func TestTelegramAccountsGenerationFence(t *testing.T) {
	f := newTelegramAccountFixture(t)
	b := f.bot(t)
	ctx := context.Background()
	telegramAccept(t, b, 1, telegramMessage(tgJoe, 1, "food"))
	if err := f.lifecycle.Disable(ctx, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.lifecycle.Enable(ctx, f.a.ID); err != nil {
		t.Fatal(err)
	}
	jobs, err := b.pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if !b.execute(ctx, j) {
			t.Fatal("obsolete generation retried")
		}
	}
	f.registry.mu.Lock()
	defer f.registry.mu.Unlock()
	if f.registry.acquired != 0 {
		t.Fatal("old job survived disable/enable")
	}
}

func TestTelegramAccountsDuplicateGuardIsolation(t *testing.T) {
	a, b := newLocalHarness(t), newLocalHarness(t)
	at := a.clk.Now()
	for _, tc := range []struct {
		h         *harness
		text, via string
		offset    time.Duration
	}{
		{a, "account A food", ViaTelegram, 0},
		{b, "account B food", ViaTelegram, 0},
		{a, "app food", "", 0},
		{a, "old Telegram food", ViaTelegram, -4 * time.Hour},
	} {
		text := tc.text
		if _, err := tc.h.svc.feed.Append(FeedItem{At: at.Add(tc.offset), Role: "user", Text: &text, Via: tc.via}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		h      *harness
		want   string
		offset time.Duration
	}{
		{"account A", a, "account A food", 0}, {"account B", b, "account B food", 0},
		{"three hour boundary", b, "account B food", 3 * time.Hour},
		{"outside window", b, "", 3*time.Hour + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.h.svc.recentTelegram(at.Add(tc.offset), telegramDupWindow, time.UTC)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("unexpected duplicates=%v", got)
				}
				return
			}
			if len(got) != 1 || !strings.HasSuffix(got[0], tc.want) {
				t.Fatalf("duplicates=%v want %s", got, tc.want)
			}
		})
	}
}

func TestTelegramAccountsRealServiceLease(t *testing.T) {
	for _, scenario := range []string{"linked", "relinked", "disabled", "disable-enable"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAccountFixture(t, func(o *Options) { o.Commit = TelegramAccountCommit })
			ctx := context.Background()
			code, err := f.store.CreateLinkCode(ctx, f.a.ID, accounts.PurposeTelegram)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.RedeemTelegramCode(ctx, code, tgJoe); err != nil {
				t.Fatal(err)
			}
			api := newFakeTG(t)
			opts := f.h.TelegramOptions()
			opts.Links = &telegramTestLinks{store: f.store, path: filepath.Join(f.cfg.AccountsRoot, "accounts.sqlite"), receipts: map[int64]string{}}
			opts.LinkCommits = true
			b, err := NewTelegramAccountsBot(TelegramOptions{Token: tgTok, StateDir: f.cfg.AccountsRoot, API: "http://telegram.test", Client: api.client, DisableGauges: true, Now: func() time.Time { return time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC) }}, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			message := telegramMessage(tgJoe, 1, "meal")
			message.Date = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).Unix()
			telegramAccept(t, b, 1, message)
			jobs, err := b.pending(ctx)
			if err != nil || len(jobs) != 1 {
				t.Fatal("job missing", err)
			}
			if scenario == "relinked" {
				code, err := f.store.CreateLinkCode(ctx, f.b.ID, accounts.PurposeTelegram)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.RedeemTelegramCode(ctx, code, tgJoe); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "disabled" || scenario == "disable-enable" {
				if err := f.h.lifecycle.Disable(ctx, f.a.ID); err != nil {
					t.Fatal(err)
				}
				if scenario == "disable-enable" {
					if err := f.h.lifecycle.Enable(ctx, f.a.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !b.execute(ctx, jobs[0]) {
				t.Fatal("job did not finish")
			}
			if scenario == "disabled" || scenario == "disable-enable" {
				return
			}
			svc, release := f.service(t, f.a.ID)
			defer release()
			wantEntries := 1
			if scenario == "relinked" {
				wantEntries = 0
			}
			if len(svc.journal.Entries()) != wantEntries {
				t.Fatalf("entries=%d want=%d", len(svc.journal.Entries()), wantEntries)
			}
			other, releaseOther := f.service(t, f.b.ID)
			defer releaseOther()
			if len(other.journal.Entries()) != 0 {
				t.Fatal("job moved to B after relink")
			}
			u, err := f.store.GetUsage(ctx, f.a.ID, time.Now().UTC().Format("2006-01-02"))
			if err != nil || u.Turns != wantEntries {
				t.Fatalf("Telegram quota: %+v %v", u, err)
			}
		})
	}
}
