// Command fueld is the Fuel service: the fast food-logging path of the Fuel
// iOS app (docs/specs/2026-10-fuel-api.md, section 15). It serves ONLY
// /fuel/* behind its own token, on its own config and state dir, and shares
// no process with agentd.
//
//	fueld [-config ~/.config/fueld/config.toml]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kjhnns/agentd/internal/fuel"
	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/media"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		if err := adminCLI(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("fueld admin: %v", err)
		}
		return
	}

	cfgPath := flag.String("config", fuel.DefaultConfigPath(), "path to the fueld config (mode 0600)")
	flag.Parse()
	cfg, err := fuel.LoadDaemonConfig(*cfgPath)
	if err != nil {
		log.Fatalf("fueld: config: %v", err)
	}
	if len(flag.Args()) > 0 && flag.Args()[0] == "admin" {
		if err := runAdmin(context.Background(), cfg, flag.Args()[1:], os.Stdout); err != nil {
			log.Fatalf("fueld admin: %v", err)
		}
		return
	}
	stateOwner, err := acquireDaemonState(cfg)
	if err != nil {
		log.Fatalf("fueld: state owner: %v", err)
	}
	defer stateOwner.Close()
	if cfg.AccountsEnabled {
		if err := runAccountDaemon(cfg); err != nil {
			log.Fatalf("fueld: %v", err)
		}
		return
	}
	svc, err := build(cfg)
	if err != nil {
		log.Fatalf("fueld: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Resolve the variables: a definitive misconfiguration stops fueld; a
	// network error retries every 30 s while the routes answer 503.
	if err := svc.Resolve(ctx); err != nil {
		if fuel.IsConfigError(err) {
			log.Fatalf("fueld: %v", err)
		}
		go func() {
			for err != nil {
				log.Printf("fueld: resolving variables failed (%v); retry in 30s", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
				err = svc.Resolve(ctx)
				if err != nil && fuel.IsConfigError(err) {
					log.Printf("fueld: %v; routes stay unavailable", err)
					return
				}
			}
			svc.Start(ctx)
			log.Printf("fueld: ready")
		}()
	} else {
		go func() { svc.Start(ctx); log.Printf("fueld: ready") }()
	}

	// The Telegram bot (spec 24) runs on its own context: it stops and
	// finishes its open message before the service closes.
	botCtx, botCancel := context.WithCancel(context.Background())
	defer botCancel()
	botDone := make(chan struct{})
	if cfg.TelegramEnabled {
		bot, err := newBot(cfg, svc)
		if err != nil {
			log.Fatalf("fueld: %v", err)
		}
		go func() { defer close(botDone); bot.Run(botCtx) }()
	} else {
		close(botDone)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           Handler(svc.Handler()),
		ReadHeaderTimeout: 15 * time.Second,
		WriteTimeout:      5 * time.Minute, // a log turn may take the whole log_budget
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Printf("fueld: listening on http://%s (test_mode=%v, food_log_var=%q, web_enabled=%v)", cfg.Listen, cfg.TestMode, cfg.FoodLogVar, cfg.WebEnabled)
		errc <- srv.ListenAndServe()
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("fueld: listener: %v", err)
			svc.Close()
			os.Exit(1)
		}
	}
	log.Printf("fueld: shutting down")
	// The bot stops FIRST (no new message starts), then in-flight requests
	// finish: upload deadline 30 s + slot wait 10 s + log budget 90 s. Both
	// share one deadline under the unit's TimeoutStopSec (150 s). Detached
	// Variables writes are then drained by Close, so their outcome is
	// journaled before the stores close.
	botCancel()
	sctx, scancel := context.WithTimeout(context.Background(), 135*time.Second)
	defer scancel()
	if err := srv.Shutdown(sctx); err != nil {
		log.Printf("fueld: shutdown: %v (closing remaining connections)", err)
		_ = srv.Close()
	}
	select {
	case <-botDone:
	case <-sctx.Done():
		log.Printf("fueld: telegram bot did not stop in time")
	}
	cancel()
	svc.Close()
}

func newBot(cfg fuel.DaemonConfig, svc *fuel.Service) (*fuel.TelegramBot, error) {
	tok := fuel.ResolveSecret(cfg.TelegramToken)
	if tok == "" {
		return nil, errors.New("telegram_token resolves to empty")
	}
	user, _ := strconv.ParseInt(cfg.TelegramAllowUser, 10, 64)
	return fuel.NewTelegramBot(fuel.TelegramOptions{
		DisableGauges: !cfg.TelegramGauges,
		Token:         tok,
		AllowUser:     user,
		API:           strings.TrimRight(cfg.TelegramAPI, "/"),
		AppToken:      fuel.ResolveSecret(cfg.Token),
		Handler:       svc.Handler(),
		Ready:         svc.Ready,
		StateDir:      cfg.StateDir,
	}), nil
}

func build(cfg fuel.DaemonConfig, options ...func(*fuel.Options)) (*fuel.Service, error) {
	if err := cfg.ValidateCodex(context.Background()); err != nil {
		return nil, err
	}
	modelKey := fuel.ResolveSecret(cfg.ModelKey)
	varsKey := fuel.ResolveSecret(cfg.VariablesKey)
	switch {
	case modelKey == "" && cfg.ModelProvider != "codex":
		return nil, errors.New("model_key resolves to empty")
	case varsKey == "" && cfg.StoreMode != "local":
		return nil, errors.New("variables_key resolves to empty")
	}
	recal := fuel.RecalOptions{Enabled: cfg.RecalibrateEnabled, KillFile: cfg.RecalibrateKillFile}
	recal.Timeout, _ = time.ParseDuration(cfg.RecalibrateTimeout)
	recal.MinInterval, _ = time.ParseDuration(cfg.RecalibrateMinInterval)
	if recal.KillFile == "" {
		recal.KillFile = filepath.Join(cfg.StateDir, "recalibrate.off")
	}
	if cfg.RecalibrateEnabled {
		tok := fuel.ResolveSecret(cfg.RecalibrateAgentdToken)
		if tok == "" {
			return nil, errors.New("recalibrate_agentd_token resolves to empty")
		}
		// No client timeout: each job runs under its own deadline.
		recal.Agent = &fuel.AgentdClient{Base: cfg.RecalibrateAgentdURL, Token: tok, Client: &http.Client{}}
	}
	question := fuel.QuestionOptions{Backend: cfg.QuestionBackend, Model: cfg.QuestionAgentModel}
	question.Timeout, _ = time.ParseDuration(cfg.QuestionAgentTimeout)
	if cfg.QuestionBackend == "agent" {
		tok := fuel.ResolveSecret(cfg.RecalibrateAgentdToken)
		if tok == "" {
			return nil, errors.New("recalibrate_agentd_token resolves to empty (question_backend \"agent\")")
		}
		// No client timeout: each question turn runs under its own deadline.
		question.Agent = &fuel.AgentdClient{Base: cfg.RecalibrateAgentdURL, Token: tok, Client: &http.Client{}}
	}
	// The agent chat broker (spec 22). The agent token is set whenever the
	// config names one, so the turn-bound routes exist before the flag.
	chatOpts := fuel.ChatOptions{Backend: cfg.ChatBackend, Workspace: cfg.ChatAgentWorkspace, Model: cfg.ChatAgentModel,
		OpToken: fuel.ResolveSecret(cfg.AgentOpToken)}
	chatOpts.Timeout, _ = time.ParseDuration(cfg.ChatAgentTimeout)
	if cfg.ChatBackend == "agent" {
		tok := fuel.ResolveSecret(cfg.ChatAgentToken)
		switch {
		case tok == "":
			return nil, errors.New("chat_agent_token resolves to empty (chat_backend \"agent\")")
		case chatOpts.OpToken == "":
			return nil, errors.New("agent_op_token resolves to empty (chat_backend \"agent\")")
		case chatOpts.OpToken == fuel.ResolveSecret(cfg.Token):
			return nil, errors.New("agent_op_token must not be the app token")
		}
		// No client timeout: each turn runs under its own deadline.
		chatOpts.Agent = &fuel.AgentdClient{Base: cfg.ChatAgentURL, Token: tok, Client: &http.Client{}}
	}
	logBudget, _ := time.ParseDuration(cfg.LogBudget)
	modelTimeout, _ := time.ParseDuration(cfg.ModelTimeout)
	if cfg.ModelProvider == "codex" {
		// Codex applies its text or photo deadline inside the shared queue.
		modelTimeout = logBudget
	}
	var chat fuel.Model
	if cfg.ModelChat != "" || cfg.ModelChatEffort != "" {
		cm := cfg.ModelChat
		if cm == "" {
			cm = cfg.Model
		}
		chat = &fuel.OpenAI{Key: modelKey, BaseURL: cfg.ModelBaseURL, Model: cm, Effort: cfg.ModelChatEffort, Client: &http.Client{Timeout: modelTimeout + 5*time.Second}}
		if cfg.ModelProvider == "codex" {
			chatConfig := cfg
			chatConfig.Model, chatConfig.ModelEffort = cm, cfg.ModelChatEffort
			var err error
			chat, err = fuel.NewCodex(context.Background(), chatConfig)
			if err != nil {
				return nil, err
			}
		}
	}
	var model fuel.Model = &fuel.OpenAI{Key: modelKey, BaseURL: cfg.ModelBaseURL, Model: cfg.Model, Effort: cfg.ModelEffort, Client: &http.Client{Timeout: modelTimeout + 5*time.Second}}
	if cfg.ModelProvider == "codex" {
		var err error
		model, err = fuel.NewCodex(context.Background(), cfg)
		if err != nil {
			return nil, err
		}
	}
	var transport fuel.Transport
	if cfg.TurnProtocolEnabled {
		transport = &fuel.OpenAITransport{Key: modelKey, Model: cfg.Model, BaseURL: cfg.ModelBaseURL, Client: &http.Client{Timeout: modelTimeout + 5*time.Second}}
		if cfg.ModelProvider == "codex" {
			var err error
			transport, err = fuel.NewCodexTransport(context.Background(), cfg)
			if err != nil {
				return nil, err
			}
		}
		if cfg.TurnProtocolOptimized {
			transport = &fuel.ProtocolOptimizedTransport{Transport: transport}
		}
	}
	var asr media.Transcriber
	if key := cfg.ResolvedWhisperKey(); key != "" {
		asr = media.NewWhisper(key, cfg.WhisperModel, "")
	}
	opts := fuel.Options{
		Consumer:            cfg.ConsumerEnabled && cfg.StoreMode == "local",
		TurnProtocolEnabled: cfg.TurnProtocolEnabled,
		ProtocolDebugDir:    cfg.ProtocolDebugDir,
		ProtocolDebugAll:    cfg.ProtocolDebugAll,
		ProtocolTransport:   transport, ProtocolProvider: cfg.ModelProvider,
		ProtocolModel: cfg.Model, ProtocolEffort: cfg.ModelEffort,
		ProtocolEffortText: cfg.ProtocolEffortText, ProtocolEffortPhoto: cfg.ProtocolEffortPhoto,
		Recal:           recal,
		Question:        question,
		Chat:            chatOpts,
		ChatModel:       chat,
		Token:           fuel.ResolveSecret(cfg.Token),
		Vars:            &fuel.VariablesHTTP{Base: cfg.VariablesURL, Key: varsKey, Client: &http.Client{Timeout: 30 * time.Second}},
		FoodVar:         cfg.FoodLogVar,
		BodyVar:         cfg.BodyVar,
		BPVar:           cfg.BPVar,
		SymptomVar:      cfg.SymptomVar,
		Model:           model,
		LogBudget:       logBudget,
		ModelTimeout:    modelTimeout,
		ASR:             asr,
		TargetsFile:     cfg.TargetsFile,
		StaplesFile:     cfg.StaplesFile,
		StateDir:        cfg.StateDir,
		StorePath:       cfg.StorePath,
		StoreMode:       cfg.StoreMode,
		ExportVariables: &cfg.ExportVariables,
		StravaDir:       cfg.StravaDir,
		TestMode:        cfg.TestMode,
		Web:             fuel.WebOptions{Enabled: cfg.WebEnabled, PublicOrigin: cfg.PublicOrigin, InsecureTestCookie: cfg.WebInsecureTestCookie},
	}
	for _, option := range options {
		option(&opts)
	}
	return fuel.New(opts)
}

// Handler serves only /fuel/* (everything else 404) and recovers a panic
// per request (logged without the request body; 500 to the client).
func Handler(fuelH http.Handler) http.Handler { return handlerFor(fuelH, nil) }

// AccountModeHandler also passes the public website paths of account mode.
func AccountModeHandler(fuelH http.Handler) http.Handler { return handlerFor(fuelH, fuel.SitePath) }

func handlerFor(fuelH http.Handler, also func(string) bool) http.Handler {
	extra := func(path string) bool { return also != nil && also(path) }
	mux := http.NewServeMux()
	mux.Handle("/fuel/", fuelH)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if extra(r.URL.Path) {
			fuelH.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "no such route")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/fuel/") && !extra(r.URL.Path) {
			writeError(w, http.StatusNotFound, "not_found", "no such route")
			return
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				log.Printf("fueld: panic in %s %s: %v", r.Method, r.URL.Path, v)
				writeError(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		mux.ServeHTTP(w, r)
	})
}

func writeError(w http.ResponseWriter, code int, c, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": c, "message": msg, "retryable": code >= 500}})
}

func acquireDaemonState(cfg fuel.DaemonConfig) (*accounts.Owner, error) {
	stateDir := cfg.StateDir
	if strings.HasPrefix(stateDir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		stateDir = filepath.Join(home, stateDir[2:])
	}
	if err := refuseMigratedState(stateDir); err != nil {
		return nil, err
	}
	owner, err := accounts.AcquireOwner(stateDir)
	if err != nil {
		return nil, err
	}
	if err := refuseMigratedState(stateDir); err != nil {
		owner.Close()
		return nil, err
	}
	if _, err := fuel.EnsureAccountID(stateDir); err != nil {
		owner.Close()
		return nil, err
	}
	return owner, nil
}

func newAccountsBot(cfg fuel.DaemonConfig, handler *fuel.AccountHandler) (*fuel.TelegramAccountsBot, error) {
	token := fuel.ResolveSecret(cfg.TelegramToken)
	if token == "" {
		return nil, errors.New("telegram_token resolves to empty")
	}
	links, err := handler.TelegramLinks()
	if err != nil {
		return nil, err
	}
	options := handler.TelegramOptions()
	options.Links, options.LinkCommits = links, true
	return fuel.NewTelegramAccountsBot(fuel.TelegramOptions{
		DisableGauges: !cfg.TelegramGauges, Token: token,
		API: strings.TrimRight(cfg.TelegramAPI, "/"), StateDir: cfg.AccountsRoot,
	}, options)
}

func refuseMigratedState(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, importFenceName)); err == nil {
		return errors.New("state directory is fenced by an account migration; resume the import")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
