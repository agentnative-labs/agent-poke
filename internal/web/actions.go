package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	fieldEnabled     = "enabled"
	fieldFollowReset = "follow_reset"
	fieldInterval    = "interval"
	fieldPrompt      = "prompt"
	fieldModel       = "model"
	fieldToken       = "token"
	fieldActiveStart = "active_start"
	fieldActiveEnd   = "active_end"
)

// flashKey names a fixed message; the URL carries only the key.
type flashKey string

const (
	flashNone           flashKey = ""
	flashStarted        flashKey = "started"
	flashAlreadyRunning flashKey = "already-running"
	flashLoginNeeded    flashKey = "login-needed"
	flashStopping       flashKey = "stopping"
	flashSaved          flashKey = "saved"
	flashFailed         flashKey = "failed"
	flashLoginActive    flashKey = "login-active"
	flashLoginCancelled flashKey = "login-cancelled"
	flashUsageRead      flashKey = "usage-read"
	flashUsageFailed    flashKey = "usage-failed"
	flashSignedOut      flashKey = "signed-out"
	flashTokenSaved     flashKey = "token-saved"
	flashTokenInvalid   flashKey = "token-invalid"
	flashTokenRemoved   flashKey = "token-removed"
)

type flash struct {
	Text    string
	IsError bool
}

var flashes = map[flashKey]flash{
	flashStarted:        {Text: "Check-in started."},
	flashAlreadyRunning: {Text: "A check-in for this provider is already running.", IsError: true},
	flashLoginNeeded:    {Text: "Login needed: this provider has no usable credentials.", IsError: true},
	flashStopping:       {Text: "The service is shutting down.", IsError: true},
	flashSaved:          {Text: "Settings saved."},
	flashFailed:         {Text: "The action failed. The service log has the reason.", IsError: true},
	flashLoginActive:    {Text: "An OpenAI sign-in is already in progress.", IsError: true},
	flashLoginCancelled: {Text: "OpenAI sign-in cancelled."},
	flashUsageRead:      {Text: "Usage refreshed."},
	flashUsageFailed:    {Text: "Usage could not be read. The service log has the reason.", IsError: true},
	flashSignedOut:      {Text: "Signed out of OpenAI on this service."},
	flashTokenSaved:     {Text: "Claude token saved."},
	flashTokenInvalid:   {Text: "The token was not saved: it is empty or contains whitespace.", IsError: true},
	flashTokenRemoved:   {Text: "Claude token removed."},
}

// action wraps a state change that ends in a redirect to the page with the returned message.
func (h *handler) action(do func(*http.Request) flashKey) http.HandlerFunc {
	return limited(func(w http.ResponseWriter, r *http.Request) { redirect(w, r, do(r)) })
}

func redirect(w http.ResponseWriter, r *http.Request, key flashKey) {
	target := pagePath
	if key != flashNone {
		target += "?" + url.Values{queryFlash: {string(key)}}.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// failed logs an error that has no message of its own.
func (h *handler) failed(action string, err error) flashKey {
	h.Log.Error("web action failed", "action", action, "error", err)
	return flashFailed
}

func (h *handler) run(p store.Provider) func(*http.Request) flashKey {
	return func(*http.Request) flashKey {
		err := h.Runner.Start(p, store.TriggerManual)
		switch {
		case err == nil:
			return flashStarted
		case errors.Is(err, checkin.ErrAlreadyRunning):
			return flashAlreadyRunning
		case errors.Is(err, checkin.ErrLoginNeeded):
			return flashLoginNeeded
		case errors.Is(err, checkin.ErrStopped):
			return flashStopping
		}
		return h.failed("run", err)
	}
}

// saveSettings answers invalid input with the page itself, so the typed values are not lost.
func (h *handler) saveSettings(p store.Provider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		form := settingsForm{
			Enabled:     r.PostForm.Has(fieldEnabled),
			FollowReset: r.PostForm.Has(fieldFollowReset),
			Interval:    strings.TrimSpace(r.PostForm.Get(fieldInterval)),
			// Browsers send the line breaks of a textarea as CRLF.
			Prompt: strings.ReplaceAll(r.PostForm.Get(fieldPrompt), "\r\n", "\n"),
			Model:  strings.TrimSpace(r.PostForm.Get(fieldModel)),

			ActiveStart: strings.TrimSpace(r.PostForm.Get(fieldActiveStart)),
			ActiveEnd:   strings.TrimSpace(r.PostForm.Get(fieldActiveEnd)),
		}
		err := h.Store.UpdateSettings(p, form.settings())
		switch {
		case errors.Is(err, store.ErrInvalidSettings):
			form.Error = err.Error()
			h.render(w, http.StatusUnprocessableEntity, h.view(viewRequest{rejected: map[store.Provider]settingsForm{p: form}}))
		case err != nil:
			redirect(w, r, h.failed("settings", err))
		default:
			redirect(w, r, flashSaved)
		}
	}
}

// settings leaves an interval that is not a number at 0, which the store rejects.
func (f settingsForm) settings() store.Settings {
	minutes, err := strconv.Atoi(f.Interval)
	if err != nil {
		minutes = 0
	}
	return store.Settings{
		Enabled: f.Enabled, FollowReset: f.FollowReset, IntervalMinutes: minutes, Prompt: f.Prompt, Model: f.Model,
		ActiveStart: f.ActiveStart, ActiveEnd: f.ActiveEnd,
	}
}

func (h *handler) startLogin(*http.Request) flashKey {
	_, err := h.Login.Start()
	switch {
	case errors.Is(err, openai.ErrLoginInProgress):
		return flashLoginActive
	case errors.Is(err, openai.ErrLoginCancelled):
		return flashLoginCancelled
	case err != nil:
		// The login's status has the message, and the page shows it.
		h.Log.Warn("OpenAI login could not start", "error", err)
	}
	return flashNone
}

func (h *handler) cancelLogin(*http.Request) flashKey {
	h.Login.Cancel()
	return flashLoginCancelled
}

func (h *handler) refreshUsage(r *http.Request) flashKey {
	_, err := h.Usage.RefreshUsage(r.Context())
	switch {
	case err == nil:
		return flashUsageRead
	case errors.Is(err, openai.ErrLoginRequired):
		return flashLoginNeeded
	}
	_ = h.failed("usage", err)
	return flashUsageFailed
}

func (h *handler) signOut(*http.Request) flashKey {
	if err := h.Store.ClearOpenAIAuth(); err != nil {
		return h.failed("sign out", err)
	}
	return flashSignedOut
}

func (h *handler) saveToken(r *http.Request) flashKey {
	err := h.Store.SetClaudeToken(r.PostForm.Get(fieldToken))
	switch {
	case errors.Is(err, store.ErrInvalidToken):
		return flashTokenInvalid
	case err != nil:
		return h.failed("save token", err)
	}
	return flashTokenSaved
}

func (h *handler) removeToken(*http.Request) flashKey {
	if err := h.Store.ClearClaudeToken(); err != nil {
		return h.failed("remove token", err)
	}
	return flashTokenRemoved
}
