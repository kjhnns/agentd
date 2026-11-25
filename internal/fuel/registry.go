package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/media"
)

// AccountService owns all open resources of one account.
type AccountService interface {
	Handler() http.Handler
	Close()
}

type ServiceFactory func(context.Context, string, string, chan struct{}) (AccountService, error)

type registryEntry struct {
	service AccountService
	busy    bool
	refs    int
	used    time.Time
}

// Registry retains entries while opening or closing so those operations cannot overlap.
type Registry struct {
	mu        sync.Mutex
	entries   map[string]*registryEntry
	blocked   map[string]bool
	changed   chan struct{}
	root      string
	max       int
	idle      time.Duration
	slots     chan struct{}
	factory   ServiceFactory
	state     func(context.Context, string) (accounts.LifecycleState, error)
	lifecycle *accounts.Lifecycle
	closed    bool
	stop      chan struct{}
	done      chan struct{}
}

func NewRegistry(root string, max int, idle time.Duration, slots int, factory ServiceFactory) (*Registry, error) {
	if !filepath.IsAbs(root) || max < 1 || idle <= 0 || slots < 1 || factory == nil {
		return nil, accounts.ErrInvalid
	}
	r := &Registry{entries: map[string]*registryEntry{}, blocked: map[string]bool{}, changed: make(chan struct{}), root: root, max: max, idle: idle, slots: make(chan struct{}, slots), factory: factory, stop: make(chan struct{}), done: make(chan struct{})}
	go r.reap()
	return r, nil
}

func (r *Registry) notify() { close(r.changed); r.changed = make(chan struct{}) }

func waitRegistry(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	}
}

// Acquire pins a Service until the idempotent release function runs.
func (r *Registry) Acquire(ctx context.Context, id string) (AccountService, func(), error) {
	dir, err := accounts.AccountDir(r.root, id)
	if err != nil {
		return nil, nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		r.mu.Lock()
		if r.closed || r.blocked[id] {
			r.mu.Unlock()
			return nil, nil, accounts.ErrInactive
		}
		if e := r.entries[id]; e != nil {
			if !e.busy {
				e.refs++
				e.used = time.Now()
				var once sync.Once
				release := func() { once.Do(func() { r.mu.Lock(); e.refs--; e.used = time.Now(); r.notify(); r.mu.Unlock() }) }
				r.mu.Unlock()
				return e.service, release, nil
			}
			changed := r.changed
			r.mu.Unlock()
			if err := waitRegistry(ctx, changed); err != nil {
				return nil, nil, err
			}
			continue
		}
		if len(r.entries) >= r.max {
			victim := r.oldest(false)
			if victim != "" {
				r.entries[victim].busy = true
				r.mu.Unlock()
				r.closeEntry(victim)
				continue
			}
			changed := r.changed
			r.mu.Unlock()
			if err := waitRegistry(ctx, changed); err != nil {
				return nil, nil, err
			}
			continue
		}
		e := &registryEntry{busy: true, used: time.Now()}
		r.entries[id] = e
		r.mu.Unlock()
		var svc AccountService
		if r.state != nil {
			var state accounts.LifecycleState
			state, err = r.state(ctx, id)
			if err == nil && (state.Status != accounts.StatusActive || state.CleanupPending) {
				err = accounts.ErrUnauthorized
			}
		}
		if err == nil {
			if r.lifecycle != nil {
				err = AccountOwnerCommit(ctx, r.lifecycle, id, func(ctx context.Context) error {
					var openErr error
					svc, openErr = r.factory(ctx, id, dir, r.slots)
					return openErr
				})
			} else {
				svc, err = r.factory(ctx, id, dir, r.slots)
			}
		}
		r.mu.Lock()
		if err != nil {
			delete(r.entries, id)
		} else {
			e.service = svc
			e.busy = false
		}
		r.notify()
		r.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
	}
}

func (r *Registry) oldest(expired bool) string {
	var id string
	var oldest time.Time
	for k, e := range r.entries {
		if e.busy || e.refs != 0 || (expired && time.Since(e.used) < r.idle) {
			continue
		}
		if id == "" || e.used.Before(oldest) {
			id, oldest = k, e.used
		}
	}
	return id
}

func (r *Registry) closeEntry(id string) {
	r.mu.Lock()
	e := r.entries[id]
	r.mu.Unlock()
	e.service.Close()
	r.mu.Lock()
	delete(r.entries, id)
	r.notify()
	r.mu.Unlock()
}

// Remove prevents reopening before waiting for requests and closing the Service.
// The caller removes files only after this method succeeds.
func (r *Registry) Remove(ctx context.Context, id string) error {
	r.mu.Lock()
	r.blocked[id] = true
	r.notify()
	r.mu.Unlock()
	for {
		r.mu.Lock()
		e := r.entries[id]
		if e == nil {
			r.mu.Unlock()
			return nil
		}
		if !e.busy && e.refs == 0 {
			e.busy = true
			r.mu.Unlock()
			r.closeEntry(id)
			return nil
		}
		changed := r.changed
		r.mu.Unlock()
		if err := waitRegistry(ctx, changed); err != nil {
			return err
		}
	}
}

func (r *Registry) reap() {
	defer close(r.done)
	period := r.idle / 2
	if period < time.Millisecond {
		period = time.Millisecond
	}
	if period > time.Minute {
		period = time.Minute
	}
	tick := time.NewTicker(period)
	defer tick.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-tick.C:
			for {
				r.mu.Lock()
				id := r.oldest(true)
				if id != "" {
					r.entries[id].busy = true
				}
				r.mu.Unlock()
				if id == "" {
					break
				}
				r.closeEntry(id)
			}
		}
	}
}

func (r *Registry) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.stop)
		r.notify()
	}
	r.mu.Unlock()
	<-r.done
	for {
		r.mu.Lock()
		if len(r.entries) == 0 {
			r.mu.Unlock()
			return
		}
		id := r.oldest(false)
		if id != "" {
			r.entries[id].busy = true
			r.mu.Unlock()
			r.closeEntry(id)
			continue
		}
		changed := r.changed
		r.mu.Unlock()
		<-changed
	}
}

func prepareAccountOptions(o *Options) {
	// In account mode, non-empty protocol_debug_dir enables account-local files.
	// Its value never selects a shared directory for an account.
	if o.AccountID != "" && o.ProtocolDebugDir != "" {
		o.ProtocolDebugDir = filepath.Join(o.StateDir, "protocol-debug")
	}

	if o.AccountID != "" {
		o.TargetsFile = accountTargetsFile
		o.DisableRemote = true
		o.Recal = RecalOptions{}
		o.Question = QuestionOptions{}
		o.Chat = ChatOptions{}
		o.Web = WebOptions{}
	}
	if o.DisableRemote {
		o.StoreMode = "local"
		o.Vars = nil
		no := false
		o.ExportVariables = &no
		o.StravaDir = ""
	}
	if o.ModelSlots != nil {
		if o.ProtocolTransport != nil {
			o.ProtocolTransport = slotTransport{o.ProtocolTransport, o.ModelSlots}
		}
		if o.Model != nil {
			o.Model = slotModel{o.Model, o.ModelSlots}
		}
		if o.ChatModel != nil {
			o.ChatModel = slotModel{o.ChatModel, o.ModelSlots}
		}
		if o.ASR != nil {
			o.ASR = slotTranscriber{o.ASR, o.ModelSlots}
		}
	}
}

func takeModelSlot(ctx context.Context, slots chan struct{}) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cap(slots) == 0 {
		return nil, errors.New("fuel: model semaphore has no slots")
	}
	select {
	case slots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-slots
			return nil, err
		}
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type slotModel struct {
	Model
	slots chan struct{}
}

type codexSlotsKey struct{}

func (m slotModel) Estimate(ctx context.Context, in ModelInput) (json.RawMessage, error) {
	if _, ok := m.Model.(*Codex); ok {
		return m.Model.Estimate(context.WithValue(ctx, codexSlotsKey{}, m.slots), in)
	}
	release, err := takeModelSlot(ctx, m.slots)
	if err != nil {
		return nil, err
	}
	defer release()
	return m.Model.Estimate(ctx, in)
}

type slotTranscriber struct {
	media.Transcriber
	slots chan struct{}
}

func (m slotTranscriber) Transcribe(ctx context.Context, path string) (media.Transcript, error) {
	release, err := takeModelSlot(ctx, m.slots)
	if err != nil {
		return media.Transcript{}, err
	}
	defer release()
	return m.Transcriber.Transcribe(ctx, path)
}

func (s *Service) accountTranscribe(ctx context.Context, audio []byte, ext string) (string, *apiError) {
	if s.o.ASR == nil {
		return "", errf(http.StatusServiceUnavailable, "busy", false, "voice transcription is not configured")
	}
	var path string
	create := func(context.Context) error {
		dir := filepath.Join(s.o.StateDir, "tmp")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, "audio-*"+ext)
		if err != nil {
			return err
		}
		path = f.Name()
		_, err = f.Write(audio)
		return errors.Join(err, f.Close())
	}
	guard := func(fn func(context.Context) error) error {
		if s.o.AccountID != "" {
			return AccountCommit(ctx, fn)
		}
		return fn(ctx)
	}
	defer func() {
		if path != "" {
			// Cleanup owns only this request's scratch file and must survive revocation.
			_ = os.Remove(path)
		}
	}()
	if err := guard(create); err != nil {
		return "", errf(500, "internal", true, "tmp write")
	}
	actx, cancel := context.WithTimeout(ctx, s.o.ASRTimeout)
	defer cancel()
	tr, err := s.o.ASR.Transcribe(actx, path)
	if err != nil && ctx.Err() != nil {
		return "", errf(http.StatusGatewayTimeout, "timeout", true, "took too long; nothing was written, retry")
	}
	if err != nil {
		log.Printf("fuel: transcription failed (%s)", errClass(err))
		return "", errf(http.StatusBadGateway, "upstream_failed", true, "transcription failed")
	}
	return strings.TrimSpace(tr.Text), nil
}

// New preferences must name food or workout buttons owned by this account.
func (s *Service) accountButtonKey(ctx context.Context, key string) error {
	prefs, err := s.local.db.ListButtons(ctx)
	if err != nil {
		return err
	}
	for _, pref := range prefs {
		if pref.Key == key {
			return nil
		}
	}
	if strings.HasPrefix(key, "workout:") {
		buttons, err := s.local.db.ListWorkoutButtons(ctx)
		if err != nil {
			return err
		}
		for _, button := range buttons {
			if "workout:"+button.ID == key {
				return nil
			}
		}
	} else {
		owned, err := s.local.db.HasLoggedButtonKey(ctx, key)
		if err != nil {
			return err
		}
		if owned {
			return nil
		}
	}
	return accounts.ErrNotFound
}

// slotTransport shares the daemon limit with estimation and transcription.
type slotTransport struct {
	Transport
	slots chan struct{}
}

func (s slotTransport) Call(ctx context.Context, in TransportRequest) (json.RawMessage, TransportUsage, error) {
	if isCodexTransport(s.Transport) {
		return s.Transport.Call(context.WithValue(ctx, codexSlotsKey{}, s.slots), in)
	}
	release, err := takeModelSlot(ctx, s.slots)
	if err != nil {
		return nil, TransportUsage{}, err
	}
	defer release()
	return s.Transport.Call(ctx, in)
}

// ProtocolOptimized preserves the provider capability through the slot wrapper.
func (t slotTransport) ProtocolOptimized() bool { return protocolOptimized(t.Transport) }

func isCodexTransport(t Transport) bool {
	switch t := t.(type) {
	case *CodexTransport:
		return true
	case *ProtocolOptimizedTransport:
		return isCodexTransport(t.Transport)
	default:
		return false
	}
}
