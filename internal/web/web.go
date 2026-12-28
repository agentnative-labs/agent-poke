// Package web serves the health endpoint and the one-page UI. It has no authentication:
// access control is in front of the service.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	// HealthPath answers 200 while the service is up.
	HealthPath = "/healthz"

	pagePath     = "/"
	cssPath      = "/static/app.css"
	scriptPath   = "/static/app.js"
	maxBodyBytes = 64 << 10

	contentTypeHTML = "text/html; charset=utf-8"
)

var securityHeaders = map[string]string{
	"Cache-Control":          "no-store",
	"X-Frame-Options":        "DENY",
	"X-Content-Type-Options": "nosniff",
	"Referrer-Policy":        "no-referrer",
	"Content-Security-Policy": "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; " +
		"form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
}

//go:embed static
var staticFiles embed.FS

//go:embed templates
var templateFiles embed.FS

var pageTemplate = template.Must(template.New("page.html").Funcs(templateFuncs).ParseFS(templateFiles, "templates/*.html"))

// Store is the part of the state the UI shows and changes.
type Store interface {
	Snapshot() store.Snapshot
	Due(p store.Provider, now time.Time) bool
	UpdateSettings(p store.Provider, next store.Settings) error
	ClearOpenAIAuth() error
	SetClaudeToken(token string) error
	ClearClaudeToken() error
}

// Runner starts check-ins in the background.
type Runner interface {
	Start(p store.Provider, trigger store.Trigger) error
	Running(p store.Provider) bool
}

// Login drives the OpenAI device code login.
type Login interface {
	Start() (openai.LoginStatus, error)
	Status() openai.LoginStatus
	Cancel()
}

// UsageRefresher reads and saves OpenAI's usage window without a model request.
type UsageRefresher interface {
	RefreshUsage(ctx context.Context) (checkin.Window, error)
}

type Options struct {
	Store    Store
	Runner   Runner
	Login    Login
	Usage    UsageRefresher
	Log      *slog.Logger
	Hostname string
}

type handler struct{ Options }

// NewHandler returns the service's HTTP handler.
func NewHandler(o Options) http.Handler {
	h := &handler{o}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET "+pagePath+"{$}", h.page)
	for _, path := range []string{cssPath, scriptPath} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, staticFiles, path[1:])
		})
	}
	for _, p := range store.Providers() {
		mux.HandleFunc("POST /"+string(p)+"/run", h.action(h.run(p)))
		mux.HandleFunc("POST /"+string(p)+"/settings", limited(h.saveSettings(p)))
	}
	mux.HandleFunc("POST /openai/login", h.action(h.startLogin))
	mux.HandleFunc("POST /openai/login/cancel", h.action(h.cancelLogin))
	mux.HandleFunc("POST /openai/usage", h.action(h.refreshUsage))
	mux.HandleFunc("POST /openai/logout", h.action(h.signOut))
	mux.HandleFunc("POST /claude/token", h.action(h.saveToken))
	mux.HandleFunc("POST /claude/token/remove", h.action(h.removeToken))
	return withHeaders(http.NewCrossOriginProtection().Handler(mux))
}

func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, value := range securityHeaders {
			w.Header().Set(name, value)
		}
		next.ServeHTTP(w, r)
	})
}

// limited parses the form before next runs, and rejects a body that is too large or malformed.
func limited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := r.ParseForm(); err != nil {
			status := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		next(w, r)
	}
}

func (h *handler) page(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	h.render(w, http.StatusOK, h.view(viewRequest{
		flash: flashes[flashKey(query.Get(queryFlash))], runs: query.Get(queryRuns),
	}))
}

func (h *handler) render(w http.ResponseWriter, status int, view pageView) {
	var body bytes.Buffer
	if err := pageTemplate.Execute(&body, view); err != nil {
		h.Log.Error("could not render the page", "error", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentTypeHTML)
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}
