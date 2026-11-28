package watch

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjhnns/agentd/internal/channel"
	"github.com/kjhnns/agentd/internal/media"
	"github.com/kjhnns/agentd/internal/notify"
)

//go:embed ui.html
var uiHTML []byte

// tokenCookie carries the watch token for BROWSER clients (the desktop UI).
// A browser cannot set an Authorization header on a plain page load, so the
// token arrives once as ?token= on /watch/ui, is stored in this cookie, and
// the handler then redirects to the clean URL so the secret does not linger
// in the address bar, the history or a screenshot.
const tokenCookie = "agentd_watch_token"

// maxInboundText bounds a delegation's text on BOTH the JSON and the multipart
// branch. The multipart one used to have no cap of its own, so a 5 MiB text
// field could produce a store record the replay could not read.
const maxInboundText = 64 << 10

// DefaultUserID keys the wrist conversation in session.RouteInbound's per-user
// map when the channel runs its own session. With share_session the wiring
// overrides it with the Telegram chat id so both surfaces drive ONE session.
const DefaultUserID = "watch"

// Adapter is the wrist ChannelAdapter + notify.Sink + its HTTP surface.
type Adapter struct {
	title      string
	token      string
	userID     string
	store      *Store
	media      *media.Service
	inbound    chan channel.InboundMsg
	mirror     func(text string, silent bool)
	mirrorQ    chan mirrorJob
	fails      authFailures
	maxWait    time.Duration
	now        func() time.Time
	usage      *usageReader
	codexUsage *usageReader
	// artifactDir is where conversation artifacts are exported (R4).
	artifactDir string
	// feed is the agent session feed (feed.go); feedToken gates its hook.
	feed      *Feed
	feedToken string
}

// New builds a watch adapter gated by its own bearer token (NOT the API
// bearer: this surface is meant to be reachable through a public HTTPS proxy,
// so a leaked token must not unlock the code-executing API).
func New(token string, store *Store) *Adapter {
	return &Adapter{
		title:      "agentd",
		usage:      newUsageReader(),
		codexUsage: newCodexUsageReader(),
		token:      token,
		userID:     DefaultUserID,
		store:      store,
		inbound:    make(chan channel.InboundMsg, 64),
		maxWait:    30 * time.Second,
		now:        func() time.Time { return time.Now().UTC() },
	}
}

// WithMedia enables voice uploads (transcribed by the core media service).
func (a *Adapter) WithMedia(svc *media.Service) *Adapter { a.media = svc; return a }

// WithUserID sets the session key inbound messages route under.
func (a *Adapter) WithUserID(id string) *Adapter {
	if id != "" {
		a.userID = id
	}
	return a
}

// WithMirror installs a best-effort echo of every inbound transcript and
// outbound reply to another channel (Joe's Telegram chat), so the phone
// keeps the full record and pushes replies while the watch is asleep.
func (a *Adapter) WithMirror(fn func(text string, silent bool)) *Adapter {
	a.mirror = fn
	// ONE worker, not a goroutine per echo: the mirror has to preserve order.
	// A split reply is a long half followed by its summary, and delivering
	// those to Telegram out of order would put the truncated half last, which
	// is the exact thing the split exists to avoid.
	a.mirrorQ = make(chan mirrorJob, 64)
	go func() {
		for j := range a.mirrorQ {
			fn(j.text, j.silent)
		}
	}()
	return a
}

// mirrorJob is one queued echo to the mirror channel.
type mirrorJob struct {
	text   string
	silent bool
}

// WithTitle labels the channel in /watch/ping.
func (a *Adapter) WithTitle(t string) *Adapter {
	if t != "" {
		a.title = t
	}
	return a
}

// Store exposes the conversation store (tests, health).
func (a *Adapter) Store() *Store { return a.store }

// ---- channel.Adapter ----

func (a *Adapter) Name() string                       { return "watch" }
func (a *Adapter) Start(ctx context.Context) error    { return nil }
func (a *Adapter) Inbound() <-chan channel.InboundMsg { return a.inbound }

// Send stores the turn's reply (or its failure notice) as an agent message
// attributed to the user message that started the turn (OutboundMsg.InReplyTo).
func (a *Adapter) Send(ctx context.Context, m channel.OutboundMsg) (channel.SendReceipt, error) {
	msg := Message{Role: RoleAgent, Kind: KindReply, Text: m.Text}
	if m.Failure {
		msg.Kind = KindFailure
	} else if m.Summary {
		msg.Kind = KindSummary
	} else if m.Silent {
		// The long half of a split reply: its summary is still to come.
		msg.Part = PartBody
	}
	// The originating message travels with the reply (D2). Only a reply that
	// does not name one (an old caller) falls back to the store's guess.
	u, ok := Message{}, false
	if m.InReplyTo != "" {
		u, ok = a.store.Get(m.InReplyTo)
		ok = ok && u.Role == RoleUser
	}
	if !ok && m.InReplyTo == "" {
		u, ok = a.store.Attribute()
	}
	if ok {
		msg.ReplyTo = u.ID
		msg.Conv = u.Conv
		if u.Status == StatusFailed {
			msg.Kind = KindFailure
			msg.Part = ""
		}
	} else if m.InReplyTo != "" {
		msg.ReplyTo = m.InReplyTo // exact identity even when the question was evicted
	}
	if msg.Kind != KindFailure && len(m.Replies) > 0 {
		msg.Replies = append([]string{}, m.Replies...)
	}
	// Durable or an error: a reply that is not on disk must not be followed
	// by a "done" that is (the turn then fails and says so instead).
	stored, err := a.store.AppendDurable(msg)
	if err != nil {
		return channel.SendReceipt{}, err
	}
	// Silence carries into the mirror too: the long half of a split reply must
	// not raise a Telegram push either, or the user gets the truncated one.
	// Side conversations never mirror to Telegram.
	if convOf(stored) == ConvMain {
		a.echo("⌚ "+m.Text, m.Silent)
	}
	return channel.SendReceipt{ID: stored.ID}, nil
}

// Ack maps the lifecycle reaction chain onto the user message's status. This
// is what makes the wrist show queued / working / done / failed without a
// second signalling path.
func (a *Adapter) Ack(chatID, msgID, reaction string) error {
	_ = a.ack(msgID, reaction)
	return nil
}

// AckDurable is Ack that reports a failed write (channel.DurableAcker). The
// session layer calls it for "working" before the harness runs.
func (a *Adapter) AckDurable(chatID, msgID, reaction string) error {
	return a.ack(msgID, reaction)
}

func (a *Adapter) ack(msgID, reaction string) error {
	status := ""
	switch reaction {
	case channel.ReactionWorking:
		status = StatusWorking
	case channel.ReactionNeedsInput:
		status = StatusNeedsInput
	case channel.ReactionDone:
		status = StatusDone
	case channel.ReactionError:
		status = StatusFailed
	default:
		return nil
	}
	_, _, err := a.store.UpdateDurable(msgID, func(m *Message) bool {
		if m.Role != RoleUser || m.Status == status {
			return false
		}
		if Terminal(m.Status) && !Terminal(status) {
			return false // never regress a finished turn
		}
		m.Status = status
		if Terminal(status) {
			m.Inbound = nil // the payload is only needed until the turn ends
		}
		return true
	})
	if err != nil {
		log.Printf("watch: status %s for %s not persisted: %v", status, msgID, err)
	}
	return err
}

// ---- notify.Sink ----

// Notify records a system notification (job issues/results) as a notice
// entry so the wrist sees it on its next fetch.
func (a *Adapter) Notify(n notify.Notification) error {
	text := n.Text
	if n.Source != "" {
		text = n.Source + ": " + text
	}
	_, err := a.store.AppendDurable(Message{Role: RoleSystem, Kind: KindNotice, Text: text, TS: n.Ts})
	return err
}

func (a *Adapter) echo(text string, silent bool) {
	if a.mirrorQ == nil {
		return
	}
	select {
	case a.mirrorQ <- mirrorJob{text: text, silent: silent}:
	default:
		log.Printf("watch: mirror queue full, dropping an echo")
	}
}

// ---- HTTP ----

// Handler serves the wrist API under /watch/. It carries its OWN token gate
// and is mounted on the api server as a PUBLIC route (api.MountPublic), so the
// API bearer is neither required nor accepted here.
//
//	GET  /watch/ping                          {ok, title, pending}
//	GET  /watch/messages?limit=M              newest page + has_more
//	GET  /watch/messages?after=N&limit=M&wait=S   incremental, long-polled
//	GET  /watch/messages?before=<id>&limit=M  one page of OLDER messages
//	POST /watch/messages   JSON {text}  |  multipart file (+text)  -> 202 {message}
//	POST /watch/transcribe multipart audio file -> 200 {text}; no message, no turn
//	GET  /watch/ui[?token=]                   the desktop web UI
func (a *Adapter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/watch/ping", a.handlePing)
	mux.HandleFunc("/watch/usage", a.handleUsage)
	mux.HandleFunc("/watch/messages", a.handleMessages)
	mux.HandleFunc("/watch/transcribe", a.handleTranscribe)
	mux.HandleFunc("/watch/conversations", a.handleConversations)
	mux.HandleFunc("/watch/conversations/", a.handleConversation)
	mux.HandleFunc("/watch/feed", a.handleFeed)
	mux.HandleFunc("/watch/feed/seen", a.handleFeedMark(false))
	mux.HandleFunc("/watch/feed/hide", a.handleFeedMark(true))
	mux.HandleFunc("/watch/feed/reply", a.handleFeedReply)
	gated := a.auth(mux)

	// The UI route runs BEFORE the gate: it owns the sign-in flow (it turns a
	// ?token= into the cookie and, without one, serves the token form instead
	// of a bare 401 a browser cannot act on).
	outer := http.NewServeMux()
	outer.HandleFunc("/watch/ui", a.handleUI)
	// The feed hook has its own token and is not a watch client.
	outer.HandleFunc("/watch/feed/events", a.handleFeedEvent)
	outer.Handle("/watch/", gated)
	return outer
}

// authed reports whether the request carries the watch token, and whether it
// arrived as the browser cookie (which needs an extra origin check on writes).
func (a *Adapter) authed(r *http.Request) (ok, viaCookie bool) {
	if a.token == "" {
		return false, false // an unset token means CLOSED, never open
	}
	if a.matches(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
		return true, false
	}
	// Browser path: the cookie set by /watch/ui. SameSite=Strict keeps it off
	// CROSS-SITE requests, but "site" is the registrable domain: a page on any
	// sibling host under the same domain is same-site and the cookie rides
	// along. That is why cookie-authenticated WRITES also demand a matching
	// Origin (see sameOrigin). The ?token= query param is never accepted here.
	if c, err := r.Cookie(tokenCookie); err == nil && a.matches(c.Value) {
		return true, true
	}
	return false, false
}

// sameOrigin is the CSRF check for cookie-authenticated writes. Two signals
// prove a same-origin browser request and either is enough: Fetch Metadata's
// `Sec-Fetch-Site: same-origin`, or an Origin header naming exactly this host
// over the scheme the request used. A missing or `null` Origin is a refusal.
//
// Referrer policy matters here: under `no-referrer` browsers send `Origin:
// null` even on a same-origin form post, which is how this check once refused
// the page's own sign-in. The UI therefore ships `Referrer-Policy:
// same-origin`, and Sec-Fetch-Site is honoured because it is unaffected.
func sameOrigin(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "same-origin") {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" || r.Host == "" {
		return false
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return strings.EqualFold(origin, scheme+"://"+r.Host)
}

func isWrite(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// authFailures is a small global brake on token guessing: after `limit`
// failures inside one window, unauthenticated requests answer 429 until the
// window turns. Authenticated requests are never slowed. It exists for
// detection and abuse control; a 64-hex token is not guessable either way.
type authFailures struct {
	mu     sync.Mutex
	window time.Time
	count  int
}

const (
	authFailLimit  = 30
	authFailWindow = time.Minute
)

// note records one failure and reports whether the brake is now engaged.
func (f *authFailures) note(now time.Time) (engaged bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now.Sub(f.window) > authFailWindow {
		f.window, f.count = now, 0
	}
	f.count++
	return f.count > authFailLimit
}

func (f *authFailures) engaged(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return now.Sub(f.window) <= authFailWindow && f.count > authFailLimit
}

// clientIP is the address to log: the first X-Forwarded-For hop when the
// request came through the proxy, else the socket peer.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *Adapter) matches(got string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) == 1
}

func (a *Adapter) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := a.now()
		ok, viaCookie := a.authed(r)
		if !ok {
			if a.fails.note(now) {
				log.Printf("watch: auth brake engaged (%d+ failures/min), last from %s", authFailLimit, clientIP(r))
				http.Error(w, "too many attempts", http.StatusTooManyRequests)
				return
			}
			log.Printf("watch: rejected %s %s from %s", r.Method, r.URL.Path, clientIP(r))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if viaCookie && isWrite(r.Method) && !sameOrigin(r) {
			log.Printf("watch: refused cookie write with origin %q from %s", r.Header.Get("Origin"), clientIP(r))
			http.Error(w, "cross-origin write refused", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (a *Adapter) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// max_files tells a client how many photos one delegation takes. A
	// server from before it took only the first file part and dropped the
	// rest without a word, so a client sends several only when it reads this.
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "title": a.title, "pending": a.store.PendingF(MainOnly), "server_time": a.now(),
		"max_files": maxPostFiles,
		// features: what a new app may use. "conversations" = side
		// conversations, conv/scope reads, /watch/conversations (R4).
		"features": a.features(),
		// pending_all counts side conversations too (operators, the app).
		"pending_all": a.store.Pending(),
	})
}

func (a *Adapter) handleMessages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.handleFetch(w, r)
	case http.MethodPost:
		a.handlePost(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleTranscribe is dictation: one audio file in, its transcript out. It
// stores no message and starts no turn, so the client can put the text into
// its composer, where it is edited and sent like typed text (the same shape as
// tix's /api/v1/transcribe). The audio is never kept, also not when the
// transcription fails: a dictation that did not work is simply spoken again.
func (a *Adapter) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.media == nil {
		writeErr(w, http.StatusServiceUnavailable, "media not configured")
		return
	}
	cap := int64(20 << 20)
	if a.media.MaxBytes > 0 {
		cap = a.media.MaxBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, cap+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "bad multipart body: "+err.Error())
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no audio: give a file field")
		return
	}
	defer file.Close()
	if kind, ok := media.KindFor(hdr.Filename, hdr.Header.Get("Content-Type")); !ok || kind != media.KindAudio {
		writeErr(w, http.StatusUnsupportedMediaType, "only audio can be transcribed")
		return
	}
	art, ierr := a.media.Ingest(r.Context(), media.Request{
		Reader:    io.LimitReader(file, cap+1),
		Filename:  hdr.Filename,
		Mime:      hdr.Header.Get("Content-Type"),
		Source:    "watch-dictate",
		ChatLabel: a.userID,
	})
	if art.Path != "" {
		_ = os.Remove(art.Path)
	}
	if ierr != nil {
		switch {
		case errors.Is(ierr, media.ErrTooLarge):
			writeErr(w, http.StatusRequestEntityTooLarge, ierr.Error())
		case errors.Is(ierr, media.ErrTranscribe):
			writeErr(w, http.StatusBadGateway, "transcription failed, please try again")
		default:
			writeErr(w, http.StatusInternalServerError, ierr.Error())
		}
		return
	}
	if art.Unreliable != "" {
		// OPS-81: a likely invented transcript must not land in the composer
		// as if the user had said it.
		writeErr(w, http.StatusBadGateway, "speech not understood ("+art.Unreliable+"), please try again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": strings.TrimSpace(art.Transcript), "duration_s": art.DurationS})
}

// handleFetch serves the three read shapes a paging client needs: the newest
// page (no params), one page of OLDER messages (before=<id>, for lazy history
// loading), and everything after a seq (after=N, optionally long-polled). Only
// the incremental shape long-polls; a history page must answer at once.
func (a *Adapter) handleFetch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	waitS, _ := strconv.Atoi(q.Get("wait"))
	before := q.Get("before")
	// Which messages (R4): no conv and no scope = main only, today's
	// contract for the wrist, the complications, /watch/ui and old builds.
	filter := Filter(MainOnly)
	labelled := false
	switch scope, conv := q.Get("scope"), q.Get("conv"); {
	case scope != "" && conv != "":
		writeErr(w, http.StatusBadRequest, "give conv or scope, not both")
		return
	case scope == "all":
		filter, labelled = nil, true
	case scope != "":
		writeErr(w, http.StatusBadRequest, "bad scope")
		return
	case conv != "":
		if conv != ConvMain && !ValidConvID(conv) {
			writeErr(w, http.StatusBadRequest, "bad conv")
			return
		}
		filter, labelled = InConv(conv), true
	}

	var (
		msgs        []Message
		latest      int64
		reset       bool
		hasMore     bool
		moreChanges bool
	)
	switch {
	case before != "":
		msgs, hasMore, latest = a.store.PageF(filter, before, limit)
	case after > 0:
		if waitS > 0 {
			d := time.Duration(waitS) * time.Second
			if d > a.maxWait {
				d = a.maxWait
			}
			a.store.Wait(r.Context(), after, d)
		}
		msgs, latest, reset, moreChanges = a.store.SincePageF(filter, after, limit)
		if reset {
			// The client is being handed a fresh tail, so tell it whether
			// older messages are still pageable.
			_, hasMore, _ = a.store.TailF(filter, limit)
		}
	default:
		msgs, hasMore, latest = a.store.TailF(filter, limit)
	}
	msgs = publicAll(msgs)
	if labelled {
		// A new client reads conv on every row.
		for i := range msgs {
			msgs[i].Conv = convOf(msgs[i])
		}
	}
	// latest_seq is the cursor to ask from next. On an incremental read it is
	// the seq of the last returned change when the page was cut
	// (has_more_changes), so paging never skips a change (D3).
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":         msgs,
		"latest_seq":       latest,
		"reset":            reset,
		"has_more":         hasMore,
		"has_more_changes": moreChanges,
		"pending":          a.store.PendingF(filter),
		"server_time":      a.now(),
	})
}

// handleUI serves the desktop web UI and owns its sign-in. With ?token= it
// stores the token in a cookie and redirects to the clean URL; with a valid
// cookie it serves the page; otherwise it serves the same page, which then
// shows its token form (a 401 body a browser can act on, not a dead end).
func (a *Adapter) handleUI(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		// A token in a URL ends up in history, referrers and logs, so the GET
		// form of sign-in is gone: the page shows its form instead, and the
		// page's script scrubs a stray ?token= out of the address bar.
		code := http.StatusOK
		if ok, _ := a.authed(r); !ok {
			code = http.StatusUnauthorized
		}
		a.serveUI(w, code)
	case http.MethodPost:
		// Sign-in: the token travels in the body, the cookie comes back, and a
		// 303 lands on the clean URL. Same-origin only: a foreign page must not
		// be able to sign this browser into a token of the attacker's choosing.
		if !sameOrigin(r) {
			http.Error(w, "cross-origin sign-in refused", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		tok := strings.TrimSpace(r.PostFormValue("token"))
		if !a.matches(tok) {
			if a.fails.note(a.now()) {
				http.Error(w, "too many attempts", http.StatusTooManyRequests)
				return
			}
			log.Printf("watch: rejected sign-in from %s", clientIP(r))
			a.serveUI(w, http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     tokenCookie,
			Value:    tok,
			Path:     "/watch/",
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteStrictMode,
			MaxAge:   30 * 24 * 3600,
		})
		http.Redirect(w, r, "/watch/ui", http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// noStore sets the headers every sign-in related response carries, including
// the redirect, which used to skip them.
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	// same-origin, NOT no-referrer: see sameOrigin. Nothing secret is in a URL
	// any more, and no-referrer would blank the Origin header on the page's own
	// form posts.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (a *Adapter) serveUI(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	noStore(w)
	w.WriteHeader(code)
	_, _ = w.Write(uiHTML)
}

// isHTTPS reports whether the ORIGINAL request was TLS. The daemon itself is
// plain HTTP behind a reverse proxy that terminates TLS, so the forwarded
// header is the only evidence; without it the cookie must not be Secure or the
// browser would drop it on a local plain-HTTP run.
func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// maxPostFiles is how many "file" parts one delegation takes. More than one
// is allowed for photos only: several angles or pages for ONE question.
const maxPostFiles = 6

// handlePost accepts one delegation: JSON {"text"} or multipart with a "file"
// (voice, transcribed synchronously so the receipt already carries the text)
// and an optional "text" field. The "file" part can repeat, up to
// maxPostFiles times, when every part is an image; all of them go to the
// SAME turn. It answers 202 with the stored user message as soon as the turn
// is QUEUED; the reply arrives later through fetch.
func (a *Adapter) handlePost(w http.ResponseWriter, r *http.Request) {
	var (
		text        string
		arts        []media.Artifact
		requestID   string
		convParam   string
		conv        string
		contextConv string
	)
	// checkConv validates the R4 fields before anything is ingested.
	checkConv := func(c, cc string) bool {
		var msg string
		convParam = c
		conv, contextConv, msg = a.checkConvFields(c, cc)
		if msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return false
		}
		return true
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case strings.HasPrefix(ct, "multipart/"):
		cap := int64(20 << 20)
		if a.media != nil && a.media.MaxBytes > 0 {
			cap = a.media.MaxBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, cap+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "bad multipart body: "+err.Error())
			return
		}
		text = strings.TrimSpace(r.FormValue("text"))
		if len(text) > maxInboundText {
			writeErr(w, http.StatusRequestEntityTooLarge, "text too long")
			return
		}
		requestID = strings.TrimSpace(r.FormValue("request_id"))
		if !validRequestID(requestID) {
			writeErr(w, http.StatusBadRequest, "bad request_id")
			return
		}
		if !checkConv(strings.TrimSpace(r.FormValue("conv")), strings.TrimSpace(r.FormValue("context_conv"))) {
			return
		}
		// A repeat answers the original receipt before anything is ingested
		// again (no second transcription, no second copy of the photos).
		if a.answerDuplicate(w, requestID, convParam) {
			return
		}
		var headers []*multipart.FileHeader
		if r.MultipartForm != nil {
			headers = r.MultipartForm.File["file"]
		}
		if len(headers) > maxPostFiles {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("too many files: at most %d photos in one message", maxPostFiles))
			return
		}
		// Several files must all be photos, by their CONTENT (the part's
		// Content-Type is the client's word: an audio file labelled image/jpeg
		// would skip transcription and reach the agent as a picture). Checked
		// BEFORE anything is ingested: a voice file among them would be
		// transcribed and kept for a message that is refused.
		sniffed := make([]string, len(headers))
		if len(headers) > 1 {
			for i, hdr := range headers {
				kind, err := sniffPart(hdr)
				if err != nil {
					writeErr(w, http.StatusBadRequest, "bad file field: "+err.Error())
					return
				}
				if !strings.HasPrefix(kind, "image/") {
					writeErr(w, http.StatusBadRequest, "several files in one message must all be photos (JPEG, PNG, GIF or WebP)")
					return
				}
				sniffed[i] = kind
			}
		}
		if len(headers) > 0 && a.media == nil {
			writeErr(w, http.StatusServiceUnavailable, "media not configured")
			return
		}
		dur, _ := strconv.Atoi(r.FormValue("duration_s"))
		for i, hdr := range headers {
			got, ierr := a.ingestPart(r, hdr, sniffed[i], cap, dur)
			if ierr == nil && len(headers) > 1 && got.Kind != media.KindImage {
				// The content is an image and the pipeline says otherwise.
				removeImages([]media.Artifact{got})
				ierr = media.ErrUnsupported
			}
			if ierr != nil {
				// Photos of this message that were stored before the failure
				// belong to no turn: remove them now.
				removeImages(arts)
				switch {
				case errors.Is(ierr, errBadFilePart):
					writeErr(w, http.StatusBadRequest, "bad file field: "+ierr.Error())
				case errors.Is(ierr, media.ErrTooLarge):
					writeErr(w, http.StatusRequestEntityTooLarge, ierr.Error())
				case errors.Is(ierr, media.ErrUnsupported):
					writeErr(w, http.StatusUnsupportedMediaType, ierr.Error())
				case errors.Is(ierr, media.ErrTranscribe):
					writeErr(w, http.StatusBadGateway, "transcription failed; the audio was kept, please try again")
				default:
					writeErr(w, http.StatusInternalServerError, ierr.Error())
				}
				return
			}
			arts = append(arts, got)
		}
	default:
		var body struct {
			Text        string `json:"text"`
			RequestID   string `json:"request_id"`
			Conv        string `json:"conv"`
			ContextConv string `json:"context_conv"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxInboundText+(4<<10))
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "bad JSON body")
			return
		}
		text = strings.TrimSpace(body.Text)
		if len(text) > maxInboundText {
			writeErr(w, http.StatusRequestEntityTooLarge, "text too long")
			return
		}
		requestID = strings.TrimSpace(body.RequestID)
		if !validRequestID(requestID) {
			writeErr(w, http.StatusBadRequest, "bad request_id")
			return
		}
		if !checkConv(strings.TrimSpace(body.Conv), strings.TrimSpace(body.ContextConv)) {
			return
		}
		if a.answerDuplicate(w, requestID, convParam) {
			return
		}
	}
	if text == "" && len(arts) == 0 {
		writeErr(w, http.StatusBadRequest, "nothing to send: give text or a file")
		return
	}

	// The stored user message is the RECEIPT of the delegation: what was
	// understood (the transcript for voice), shown on the wrist at once.
	msg := Message{Role: RoleUser, Kind: KindText, Text: text, Status: StatusQueued}
	if len(arts) > 1 {
		// Several files are always photos (checked above).
		msg.Text = joinText(text, fmt.Sprintf("[%d photos]", len(arts)))
	} else if len(arts) == 1 {
		art := arts[0]
		msg.DurationS = art.DurationS
		switch art.Kind {
		case media.KindAudio:
			msg.Kind = KindVoice
			tr := art.Transcript
			if art.Unreliable != "" {
				// OPS-81: the stored row is shown on the wrist and replayed
				// into later context, so it carries the warning too.
				tr = "[transcript unreliable: " + art.Unreliable + "] " + tr
			}
			msg.Text = joinText(text, tr)
		case media.KindImage:
			msg.Text = joinText(text, "[photo]")
		default:
			msg.Text = joinText(text, "[file: "+art.Name+"]")
		}
	}
	msg.RequestID = requestID
	if conv != ConvMain {
		msg.Conv = conv // main stays absent: old readers see today's rows
	}
	if contextConv != "" {
		msg.Attachments = []Attachment{{Kind: KindConv, ID: contextConv, Title: a.store.ConvTitle(contextConv)}}
	}
	in := channel.InboundMsg{
		Channel:     "watch",
		UserID:      a.userID,
		Sender:      "watch",
		TS:          a.now().Unix(),
		Text:        text,
		RequestID:   requestID,
		Conv:        msg.Conv,
		ContextConv: contextConv,
	}
	in.Media = arts
	stored, outcome, err := a.store.Admit(msg, in, func() bool {
		return len(a.inbound) < cap(a.inbound)
	}, func(in channel.InboundMsg) bool {
		select {
		case a.inbound <- in:
			return true
		default:
			return false
		}
	})
	switch {
	case err != nil:
		// Nothing was stored: the client may simply send it again.
		log.Printf("watch: %v", err)
		removeImages(arts)
		writeErr(w, http.StatusServiceUnavailable, "could not store the message, try again")
		return
	case outcome == Duplicate:
		// A concurrent repeat was admitted first: this copy's files belong to
		// no turn.
		removeImages(arts)
		writeJSON(w, http.StatusAccepted, map[string]any{"message": receipt(stored, convParam), "pending": a.receiptPending(convParam), "duplicate": true})
		return
	case outcome == Rejected:
		// The photos of a message that starts no turn would stay on disk
		// until the retention sweep, one more copy for every retry.
		removeImages(arts)
		writeErr(w, http.StatusServiceUnavailable, "inbound queue full, try again")
		return
	}
	if convOf(stored) == ConvMain {
		a.echo("⌚ You: "+stored.Text, false) // side conversations never mirror
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": receipt(stored, convParam), "pending": a.receiptPending(convParam)})
}

// receipt is the stored user message as the 202 answer: it carries conv
// when the client named one (a new app), and is today's shape otherwise.
func receipt(m Message, convParam string) Message {
	p := m.Public()
	if convParam != "" {
		p.Conv = convOf(m)
	}
	return p
}

// receiptPending is the pending count of a receipt: main only for a client
// that names no conversation (as its reads and the ping), every
// conversation for a new one.
func (a *Adapter) receiptPending(convParam string) int {
	if convParam == "" {
		return a.store.PendingF(MainOnly)
	}
	return a.store.Pending()
}

// checkConvFields validates conv and context_conv of a POST. It returns the
// target conversation ("main" when absent), the context conversation ("" =
// none) and a 400 message when they are not acceptable.
func (a *Adapter) checkConvFields(conv, contextConv string) (string, string, string) {
	if conv == "" {
		conv = ConvMain
	}
	if conv != ConvMain && !ValidConvID(conv) {
		return "", "", "bad conv"
	}
	if contextConv != "" {
		if contextConv != ConvMain && !ValidConvID(contextConv) {
			return "", "", "bad context_conv"
		}
		if contextConv == conv {
			return "", "", "context_conv is the conversation itself"
		}
		if !a.store.ConvExists(contextConv) {
			return "", "", "unknown context_conv"
		}
	}
	return conv, contextConv, ""
}

// maxRequestID bounds a client idempotency key.
const maxRequestID = 128

// validRequestID accepts an empty id (an old client) or up to maxRequestID
// printable ASCII characters without spaces.
func validRequestID(id string) bool {
	if len(id) > maxRequestID {
		return false
	}
	for _, c := range id {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

// answerDuplicate answers a repeat of a known, not rejected request with its
// original receipt. It reports whether it answered.
func (a *Adapter) answerDuplicate(w http.ResponseWriter, requestID, convParam string) bool {
	prev, ok := a.store.LookupRequest(requestID)
	if !ok || prev.Status == StatusRejected {
		return false
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": receipt(prev, convParam), "pending": a.receiptPending(convParam), "duplicate": true})
	return true
}

// errBadFilePart marks an uploaded part that could not be opened (the 400 of
// the one-file path before several files were allowed).
var errBadFilePart = errors.New("the uploaded file could not be read")

// sniffPart answers the content type of an uploaded part from its first
// bytes (http.DetectContentType: JPEG, PNG, GIF, WebP and BMP are images).
func sniffPart(hdr *multipart.FileHeader) (string, error) {
	file, err := hdr.Open()
	if err != nil {
		return "", errBadFilePart
	}
	defer file.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", errBadFilePart
	}
	return http.DetectContentType(head[:n]), nil
}

// removeImages deletes the stored files of images that belong to no turn.
func removeImages(arts []media.Artifact) {
	for _, a := range arts {
		if a.Kind == media.KindImage && a.Path != "" {
			_ = os.Remove(a.Path)
		}
	}
}

// ingestPart stores one uploaded "file" part through the media pipeline.
// sniffed, when set, is the content type read from the bytes and replaces
// the client's header (several photos in one message).
func (a *Adapter) ingestPart(r *http.Request, hdr *multipart.FileHeader, sniffed string, cap int64, dur int) (media.Artifact, error) {
	file, err := hdr.Open()
	if err != nil {
		return media.Artifact{}, errBadFilePart
	}
	defer file.Close()
	mimeType := hdr.Header.Get("Content-Type")
	if sniffed != "" {
		mimeType = sniffed
	}
	return a.media.Ingest(r.Context(), media.Request{
		Reader:    io.LimitReader(file, cap+1),
		Filename:  hdr.Filename,
		Mime:      mimeType,
		Source:    "watch",
		ChatLabel: a.userID,
		DurationS: dur,
		KeepAudio: true, // OPS-81: a bad transcript of a watch note can be redone
	})
}

func joinText(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n" + b
}

var _ channel.Adapter = (*Adapter)(nil)
var _ notify.Sink = (*Adapter)(nil)

// features lists what this server offers a client.
func (a *Adapter) features() []string {
	f := []string{"conversations"}
	if a.feed != nil {
		f = append(f, "feed")
		if a.feed.relay != nil {
			f = append(f, "feed_reply")
		}
	}
	return f
}
