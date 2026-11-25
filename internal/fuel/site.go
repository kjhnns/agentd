package fuel

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const siteLastChanged = "2026-11-25"

//go:embed site/*.html site/style.css
var siteFiles embed.FS

var siteTemplates = template.Must(template.ParseFS(siteFiles, "site/*.html"))

type siteData struct {
	Title, LastChanged, Operator, Contact, TestFlightURL string
	Provider, Voice, BaseURL                             string
	BackupDays, Turns, PhotoTurns, ModelSlots            int
}

// siteHandler keeps public pages outside account authentication and mux redirects.
// SitePath reports whether a path belongs to the public website of account mode.
// The daemon passes only these paths and /fuel/ to the account handler.
func SitePath(path string) bool {
	return path == "/" || path == "/privacy" || path == "/docs" || path == "/site" || strings.HasPrefix(path, "/site/")
}

func (a *AccountHandler) siteHandler(next http.Handler) http.Handler {
	if !a.cfg.AccountsEnabled {
		return next
	}
	if strings.TrimSpace(a.cfg.SiteContact) == "" {
		log.Print("fueld: site_contact is empty; /privacy returns 503")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !SitePath(path) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			siteReply(w, r, 405, "text/plain; charset=utf-8", []byte("Use GET or HEAD.\n"))
			return
		}
		if !a.public.allow(r) {
			w.Header().Set("Retry-After", "60")
			siteReply(w, r, 429, "application/json", []byte("{\"error\":{\"code\":\"rate_limited\",\"message\":\"too many public requests\",\"retryable\":true}}\n"))
			return
		}
		if strings.HasPrefix(path, "/site") {
			// Only this exact asset path is public, including its escaped spelling.
			if path != "/site/style.css" || r.URL.EscapedPath() != path {
				siteReply(w, r, 404, "text/plain; charset=utf-8", []byte("No such file.\n"))
				return
			}
			css, _ := siteFiles.ReadFile("site/style.css")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			siteReply(w, r, 200, "text/css; charset=utf-8", css)
			return
		}
		if path == "/privacy" && strings.TrimSpace(a.cfg.SiteContact) == "" {
			siteReply(w, r, 503, "text/plain; charset=utf-8", []byte("Privacy information is unavailable because the operator contact is not configured.\n"))
			return
		}
		name := "landing.html"
		d := a.siteData(r)
		d.Title = "Fuel"
		switch path {
		case "/privacy":
			name, d.Title = "privacy.html", "Privacy | Fuel"
		case "/docs":
			name, d.Title = "docs.html", "API | Fuel"
		}
		var body bytes.Buffer
		if err := siteTemplates.ExecuteTemplate(&body, name, d); err != nil {
			siteReply(w, r, 500, "text/plain; charset=utf-8", []byte("Page unavailable.\n"))
			return
		}
		css, _ := siteFiles.ReadFile("site/style.css")
		if body.Len()+len(css) >= 30<<10 {
			siteReply(w, r, 503, "text/plain; charset=utf-8", []byte("Page configuration exceeds the size limit.\n"))
			return
		}
		siteReply(w, r, 200, "text/html; charset=utf-8", body.Bytes())
	})
}

func siteReply(w http.ResponseWriter, r *http.Request, status int, typ string, body []byte) {
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (a *AccountHandler) siteData(r *http.Request) siteData {
	c := a.cfg
	d := siteData{LastChanged: siteLastChanged, Operator: c.SiteOperator, Contact: c.SiteContact,
		BackupDays: c.SiteBackupDays, Turns: c.QuotaTurnsDay, PhotoTurns: c.QuotaPhotoTurnsDay, ModelSlots: c.ModelSlots}
	if u, err := url.Parse(c.SiteTestflightURL); err == nil && u.Scheme == "https" && u.Host == "testflight.apple.com" && u.User == nil && strings.HasPrefix(u.Path, "/join/") {
		d.TestFlightURL = u.String()
	}
	d.Provider = siteProvider(c)
	d.Voice = "Voice input is disabled on this server."
	if c.ResolvedWhisperKey() != "" {
		d.Voice = "Voice audio goes to OpenAI for transcription. The transcript can then go to the model provider as chat text."
	}
	// Use HTTPS for the public API, including behind a TLS terminating proxy.
	u := url.URL{Scheme: "https", Host: r.Host}
	d.BaseURL = u.String()
	for _, ch := range r.Host {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-:[]", ch) {
			d.BaseURL = "https://invalid.invalid"
			break
		}
	}
	return d
}

func siteProvider(c DaemonConfig) string {
	if c.ModelProvider == "openai" {
		if c.ModelBaseURL == "" {
			return "The model provider is OpenAI, through its API."
		}
		u, err := url.Parse(c.ModelBaseURL)
		if err == nil && u.Hostname() == "api.openai.com" {
			return "The model provider is OpenAI, through its API."
		}
		if err == nil && u.Hostname() == "generativelanguage.googleapis.com" {
			return "The model provider is Google, through its OpenAI-compatible API."
		}
		return "The model uses an OpenAI-compatible endpoint configured by the operator. Contact the operator to identify its provider."
	}
	if c.ModelProvider == "codex" {
		return "The model provider is OpenAI, through the experimental Codex adapter using a ChatGPT login."
	}
	return fmt.Sprintf("The configured model provider is %q. Contact the operator for details about this provider.", c.ModelProvider)
}
