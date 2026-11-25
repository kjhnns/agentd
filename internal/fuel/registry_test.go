package fuel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/media"
)

const registryA = "ac_00000000000000000001"
const registryB = "ac_00000000000000000002"
const registryC = "ac_00000000000000000003"

type registryStub struct{ close func() }

func (s *registryStub) Handler() http.Handler { return http.NotFoundHandler() }
func (s *registryStub) Close() {
	if s.close != nil {
		s.close()
	}
}

func TestC6Registry(t *testing.T) {
	for _, name := range []string{"reuse", "lru", "idle", "wait", "open failure", "remove", "invalid id", "close waits"} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			opened, closed := map[string]int{}, map[string]int{}
			fail := name == "open failure"
			factory := func(_ context.Context, id, dir string, slots chan struct{}) (AccountService, error) {
				mu.Lock()
				defer mu.Unlock()
				if filepath.Base(dir) != id || cap(slots) != 2 {
					t.Error("factory options")
				}
				opened[id]++
				if fail {
					fail = false
					return nil, errors.New("injected")
				}
				return &registryStub{close: func() { mu.Lock(); closed[id]++; mu.Unlock() }}, nil
			}
			idle := time.Hour
			if name == "idle" {
				idle = 10 * time.Millisecond
			}
			max := 1
			if name == "lru" {
				max = 2
			}
			r, err := NewRegistry(t.TempDir(), max, idle, 2, factory)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx := context.Background()
			acquire := func(id string) (AccountService, func()) {
				t.Helper()
				s, release, err := r.Acquire(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return s, release
			}
			switch name {
			case "reuse":
				a, releaseA := acquire(registryA)
				b, releaseB := acquire(registryA)
				if a != b {
					t.Fatal("two Services for one account")
				}
				releaseA()
				releaseA()
				releaseB()
			case "lru":
				_, release := acquire(registryA)
				release()
				_, release = acquire(registryB)
				release()
				_, release = acquire(registryA)
				release()
				_, release = acquire(registryC)
				release()
				mu.Lock()
				defer mu.Unlock()
				if closed[registryB] != 1 || closed[registryA] != 0 {
					t.Errorf("eviction: %v", closed)
				}
			case "idle":
				_, release := acquire(registryA)
				time.Sleep(25 * time.Millisecond)
				mu.Lock()
				n := closed[registryA]
				mu.Unlock()
				if n != 0 {
					t.Fatal("closed in-flight Service")
				}
				release()
				deadline := time.After(time.Second)
				for {
					mu.Lock()
					n = closed[registryA]
					mu.Unlock()
					if n == 1 {
						break
					}
					select {
					case <-deadline:
						t.Fatal("idle close missing")
					case <-time.After(time.Millisecond):
					}
				}
				_, release = acquire(registryA)
				release()
			case "wait":
				_, release := acquire(registryA)
				cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				_, _, err := r.Acquire(cctx, registryB)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wait: %v", err)
				}
				release()
				_, release = acquire(registryB)
				release()
			case "open failure":
				if _, _, err := r.Acquire(ctx, registryA); err == nil {
					t.Fatal("missing open error")
				}
				_, release := acquire(registryA)
				release()
			case "remove":
				_, release := acquire(registryA)
				done := make(chan error, 1)
				go func() { done <- r.Remove(ctx, registryA) }()
				select {
				case <-done:
					t.Fatal("removed active Service")
				case <-time.After(10 * time.Millisecond):
				}
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if _, _, err := r.Acquire(ctx, registryA); !errors.Is(err, accounts.ErrInactive) {
					t.Fatalf("reopened deleted account: %v", err)
				}
			case "invalid id":
				for _, id := range []string{"../escape", "ac_bad", "", registryA + "/x"} {
					if _, _, err := r.Acquire(ctx, id); err == nil {
						t.Fatal(id)
					}
				}
			case "close waits":
				_, release := acquire(registryA)
				done := make(chan struct{})
				go func() { r.Close(); close(done) }()
				select {
				case <-done:
					t.Fatal("close did not drain")
				case <-time.After(10 * time.Millisecond):
				}
				release()
				<-done
				if _, _, err := r.Acquire(ctx, registryA); err == nil {
					t.Fatal("acquired after close")
				}
			}
		})
	}
}

func TestC6RegistryCloseOpenNeverOverlap(t *testing.T) {
	for _, concurrent := range []int{2, 12} {
		t.Run(fmt.Sprint(concurrent), func(t *testing.T) {
			var mu sync.Mutex
			live := map[string]bool{}
			factory := func(_ context.Context, id, _ string, _ chan struct{}) (AccountService, error) {
				mu.Lock()
				if live[id] {
					t.Error("open overlaps existing Service or close")
				}
				live[id] = true
				mu.Unlock()
				return &registryStub{close: func() { time.Sleep(time.Millisecond); mu.Lock(); live[id] = false; mu.Unlock() }}, nil
			}
			r, err := NewRegistry(t.TempDir(), 1, time.Hour, 1, factory)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var wg sync.WaitGroup
			for i := 0; i < concurrent; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					id := registryA
					if i%2 == 1 {
						id = registryB
					}
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_, release, err := r.Acquire(ctx, id)
					if err != nil {
						t.Error(err)
						return
					}
					time.Sleep(time.Millisecond)
					release()
				}(i)
			}
			wg.Wait()
		})
	}
}

type failOutbound struct{ t *testing.T }

func (f failOutbound) RoundTrip(r *http.Request) (*http.Response, error) {
	f.t.Errorf("unexpected outbound request: %s", r.URL)
	return nil, errors.New("outbound forbidden")
}

func TestC6AccountServiceNoRemoteRequests(t *testing.T) {
	for _, account := range []string{"", registryA} {
		t.Run(account, func(t *testing.T) {
			if account != "" {
				f := newAccountFixture(t)
				svc, release := f.service(t, f.b.ID)
				defer release()
				if svc.local.remote != nil || svc.local.export || svc.o.StravaDir != "" {
					t.Fatal("remote integration remained enabled")
				}
				return
			}
			h := newHarnessMode(t, true, func(o *Options) {
				o.DisableRemote = true
				o.AccountID = account
				o.Vars = &VariablesHTTP{Base: "https://must-not-contact.invalid", Key: "private", Client: &http.Client{Transport: failOutbound{t}}}
			})
			if h.svc.local.remote != nil || h.svc.local.export || h.svc.o.StravaDir != "" {
				t.Fatal("remote integration remained enabled")
			}
			ctx := context.Background()
			if err := h.svc.local.importOnce(ctx, "", h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			if err := h.svc.local.exportOnce(ctx, h.clk.Now()); err != nil {
				t.Fatal(err)
			}
			h.svc.localSync(ctx, "")
			h.svc.Stop()
			h.svc.localLoop(ctx)
		})
	}
}

type concurrencyModel struct {
	active, maximum *atomic.Int32
	entered         chan struct{}
	finish          <-chan struct{}
}

func (m concurrencyModel) Estimate(ctx context.Context, _ ModelInput) (json.RawMessage, error) {
	n := m.active.Add(1)
	defer m.active.Add(-1)
	for {
		old := m.maximum.Load()
		if n <= old || m.maximum.CompareAndSwap(old, n) {
			break
		}
	}
	m.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.finish:
		return json.RawMessage(`{}`), nil
	}
}

type concurrencyASR struct{ model concurrencyModel }

func (a concurrencyASR) Transcribe(ctx context.Context, _ string) (media.Transcript, error) {
	_, err := a.model.Estimate(ctx, ModelInput{})
	return media.Transcript{}, err
}

func TestC6SharedModelAndTranscriptionSlots(t *testing.T) {
	for _, capacity := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			slots := make(chan struct{}, capacity)
			var active, maximum atomic.Int32
			finish := make(chan struct{})
			entered := make(chan struct{}, 8)
			model := concurrencyModel{&active, &maximum, entered, finish}
			a := Options{Model: model, ModelSlots: slots}
			b := Options{Model: model, ChatModel: model, ASR: concurrencyASR{model}, ModelSlots: slots, ProtocolTransport: protocolTransportFunc(func(ctx context.Context, _ TransportRequest) (json.RawMessage, TransportUsage, error) {
				raw, err := model.Estimate(ctx, ModelInput{})
				return raw, TransportUsage{}, err
			})}
			prepareAccountOptions(&a)
			prepareAccountOptions(&b)
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					var err error
					switch i % 5 {
					case 0:
						_, err = a.Model.Estimate(context.Background(), ModelInput{})
					case 1:
						_, err = b.Model.Estimate(context.Background(), ModelInput{})
					case 2:
						_, err = b.ChatModel.Estimate(context.Background(), ModelInput{})
					case 3:
						_, err = b.ASR.Transcribe(context.Background(), "audio")
					case 4:
						_, _, err = b.ProtocolTransport.Call(context.Background(), TransportRequest{})
					}
					if err != nil {
						t.Error(err)
					}
				}(i)
			}
			for i := 0; i < capacity; i++ {
				<-entered
			}
			select {
			case <-entered:
				t.Error("exceeded shared slots")
			case <-time.After(10 * time.Millisecond):
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := a.Model.Estimate(ctx, ModelInput{}); !errors.Is(err, context.Canceled) {
				t.Errorf("cancel: %v", err)
			}
			close(finish)
			wg.Wait()
			if maximum.Load() != int32(capacity) || len(slots) != 0 {
				t.Fatalf("max %d slots %d", maximum.Load(), len(slots))
			}
		})
	}
}

func TestC6RegistryConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, root string
		max, slots int
		idle       time.Duration
		factory    ServiceFactory
	}{
		{name: "root", root: "relative", max: 1, slots: 1, idle: time.Minute, factory: func(context.Context, string, string, chan struct{}) (AccountService, error) {
			return &registryStub{}, nil
		}},
		{name: "max", root: "/tmp", max: 0, slots: 1, idle: time.Minute, factory: func(context.Context, string, string, chan struct{}) (AccountService, error) {
			return &registryStub{}, nil
		}},
		{name: "slots", root: "/tmp", max: 1, slots: 0, idle: time.Minute, factory: func(context.Context, string, string, chan struct{}) (AccountService, error) {
			return &registryStub{}, nil
		}},
		{name: "idle", root: "/tmp", max: 1, slots: 1, idle: 0, factory: func(context.Context, string, string, chan struct{}) (AccountService, error) {
			return &registryStub{}, nil
		}},
		{name: "factory", root: "/tmp", max: 1, slots: 1, idle: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r, err := NewRegistry(tc.root, tc.max, tc.idle, tc.slots, tc.factory); err == nil {
				r.Close()
				t.Fatal("invalid registry accepted")
			}
		})
	}
}

type cleanupASR func(context.Context, string) (media.Transcript, error)

func (f cleanupASR) Transcribe(ctx context.Context, path string) (media.Transcript, error) {
	return f(ctx, path)
}

func TestAccountTranscriptionScratchCleanup(t *testing.T) {
	for _, mode := range []string{"success", "failure", "cancel", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			s, release := f.service(t, f.b.ID)
			defer release()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lease, err := f.h.lifecycle.Begin(ctx, f.b.ID, f.bid)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Done()
			p := Principal{f.b.ID, f.bid, accounts.ScopeFull}
			ctx = context.WithValue(WithPrincipal(lease.Context(), p), accountLeaseKey{}, &requestLease{lease: lease, lifecycle: f.h.lifecycle, principal: p})
			var path string
			s.o.ASR = cleanupASR(func(_ context.Context, name string) (media.Transcript, error) {
				path = name
				if raw, err := os.ReadFile(name); err != nil || string(raw) != "private audio" {
					t.Fatal("missing scratch audio", err)
				}
				switch mode {
				case "cancel":
					cancel()
				case "revoke":
					if err := f.store.RevokeToken(context.Background(), f.b.ID, f.bid); err != nil {
						t.Fatal(err)
					}
				}
				if mode != "success" {
					return media.Transcript{}, errors.New("ASR failed")
				}
				return media.Transcript{Text: "food"}, nil
			})
			_, api := s.accountTranscribe(ctx, []byte("private audio"), ".wav")
			if (api == nil) != (mode == "success") {
				t.Fatal(api)
			}
			if path == "" {
				t.Fatal("ASR was not called")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("raw audio survived", err)
			}
		})
	}
}

func TestCodexQueueDoesNotHoldModelSlot(t *testing.T) {
	for _, adapter := range []string{"legacy", "transport", "optimized"} {
		t.Run(adapter, func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			c := newTestCodex(t, bin, home, "test", "")
			c.pacer.closeFor(time.Second)
			slots := make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if adapter == "legacy" {
					_, err := (slotModel{Model: c, slots: slots}).Estimate(ctx, ModelInput{})
					done <- err
					return
				}
				var tr Transport = &CodexTransport{codex: c}
				if adapter == "optimized" {
					tr = &ProtocolOptimizedTransport{Transport: tr}
				}
				_, _, err := (slotTransport{Transport: tr, slots: slots}).Call(ctx, transportTestRequest())
				done <- err
			}()
			waitCodexQueue(t, c.pacer, 1)
			if len(slots) != 0 {
				t.Fatal("queued call holds a model slot")
			}
			if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: %v", err)
			}
			if len(slots) != 0 {
				t.Fatal("slot leaked")
			}
		})
	}
}

func TestCodexSharedBudgetAcrossAdapters(t *testing.T) {
	for _, first := range []string{"legacy", "transport"} {
		t.Run(first, func(t *testing.T) {
			bin, home := fakeCodex(t, `echo call >> "$HOME/calls"; printf '{}' > "$output"`)
			a := newTestCodex(t, bin, home, "test", "")
			b := newTestCodex(t, bin, home, "test", "")
			a.pacer = newCodexPacer(1, time.Second, time.Second)
			b.pacer = a.pacer
			if first == "legacy" {
				_, _ = a.Estimate(context.Background(), ModelInput{})
			} else {
				_, _, _ = (&CodexTransport{codex: a}).Call(context.Background(), transportTestRequest())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			var err error
			if first == "legacy" {
				_, _, err = (&CodexTransport{codex: b}).Call(ctx, transportTestRequest())
			} else {
				_, err = b.Estimate(ctx, ModelInput{})
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("shared budget: %v", err)
			}
			if got := string(codexTestRead(t, filepath.Join(home, "calls"))); got != "call\n" {
				t.Fatalf("extra call: %q", got)
			}
		})
	}
}

func TestCodexCooldownWhileWaitingForSlot(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprint(fallback), func(t *testing.T) {
			bin, home := fakeCodex(t, `printf '{}' > "$output"`)
			c := newTestCodex(t, bin, home, "test", "")
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), codexSlotsKey{}, slots), 100*time.Millisecond)
			defer cancel()
			fallbackAt := time.Time{}
			if fallback {
				fallbackAt = time.Now().Add(50 * time.Millisecond)
			}
			done := make(chan error, 1)
			go func() {
				release, err := c.acquire(ctx, fallbackAt)
				if release != nil {
					release()
				}
				done <- err
			}()
			waitCodexQueue(t, c.pacer, 1)
			c.pacer.mu.Lock()
			tokens := c.pacer.tokens
			c.pacer.mu.Unlock()
			if tokens != 5 {
				t.Fatalf("slot waiter consumed a permit: %v", tokens)
			}
			c.pacer.closeFor(time.Second)
			<-slots
			err := <-done
			want := error(context.DeadlineExceeded)
			if fallback {
				want = errCodexFallback
			}
			if !errors.Is(err, want) {
				t.Fatalf("cooldown bypassed: %v", err)
			}
			if len(slots) != 0 {
				t.Fatal("slot leaked")
			}
		})
	}
}

func TestAccountDebugConfigSwitch(t *testing.T) {
	for _, setting := range []string{"", "enabled", "/shared/debug"} {
		t.Run(setting, func(t *testing.T) {
			root := t.TempDir()
			o := Options{AccountID: registryA, StateDir: root, ProtocolDebugDir: setting}
			prepareAccountOptions(&o)
			want := ""
			if setting != "" {
				want = filepath.Join(root, "protocol-debug")
			}
			if o.ProtocolDebugDir != want {
				t.Fatalf("debug directory=%q want=%q", o.ProtocolDebugDir, want)
			}
		})
	}
}
