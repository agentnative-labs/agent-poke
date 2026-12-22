package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type Provider string

const (
	OpenAI Provider = "openai"
	Claude Provider = "claude"
)

// Providers lists every supported provider.
func Providers() []Provider { return []Provider{OpenAI, Claude} }

func (p Provider) Valid() bool { return p == OpenAI || p == Claude }

type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeFailed  Outcome = "failed"
	OutcomeLimited Outcome = "limited"
)

// State sums up one provider for display.
type State string

const (
	StateDisabled State = "disabled"
	// StateLoginNeeded means there are no stored credentials, so nothing is scheduled.
	StateLoginNeeded State = "login needed"
	// StateWaiting means the first check-in has not run yet.
	StateWaiting State = "waiting"
	StateOK      State = State(OutcomeOK)
	StateFailed  State = State(OutcomeFailed)
	StateLimited State = State(OutcomeLimited)
)

type Trigger string

const (
	TriggerManual    Trigger = "manual"
	TriggerScheduled Trigger = "scheduled"
)

const (
	MinIntervalMinutes = 5
	// MaxIntervalMinutes keeps the due time computation far from overflowing a duration.
	MaxIntervalMinutes = 7 * 24 * 60

	defaultIntervalMinutes = 60
	defaultPrompt          = "Hey!"
	defaultOpenAIModel     = "gpt-6-luna"

	optionPrefix = "-"
)

var (
	ErrUnknownProvider = errors.New("unknown provider")
	// ErrInvalidSettings wraps every settings validation error.
	ErrInvalidSettings = errors.New("invalid settings")
	ErrInvalidToken    = errors.New("the token is empty or contains whitespace")
)

// Settings are the user-editable options of one provider.
type Settings struct {
	Enabled         bool   `json:"enabled"`
	IntervalMinutes int    `json:"interval_minutes"`
	FollowReset     bool   `json:"follow_reset"`
	Prompt          string `json:"prompt"`
	Model           string `json:"model"`
	// ActiveStart and ActiveEnd are "HH:MM" in local time; both empty means always active.
	ActiveStart string `json:"active_start"`
	ActiveEnd   string `json:"active_end"`
}

func (s Settings) Interval() time.Duration {
	return time.Duration(s.IntervalMinutes) * time.Minute
}

func (s Settings) validate(p Provider) error {
	switch {
	case s.IntervalMinutes < MinIntervalMinutes || s.IntervalMinutes > MaxIntervalMinutes:
		return fmt.Errorf("%w: interval must be %d to %d minutes", ErrInvalidSettings, MinIntervalMinutes, MaxIntervalMinutes)
	case strings.TrimSpace(s.Prompt) == "":
		return fmt.Errorf("%w: prompt is required", ErrInvalidSettings)
	// The claude CLI would read such a value as one of its options.
	case strings.HasPrefix(s.Prompt, optionPrefix) || strings.HasPrefix(s.Model, optionPrefix):
		return fmt.Errorf("%w: prompt and model must not start with %q", ErrInvalidSettings, optionPrefix)
	case strings.ContainsRune(s.Prompt, 0) || strings.ContainsRune(s.Model, 0):
		return fmt.Errorf("%w: prompt and model must not contain a null character", ErrInvalidSettings)
	case p == OpenAI && strings.TrimSpace(s.Model) == "":
		return fmt.Errorf("%w: model is required for %s", ErrInvalidSettings, p)
	}
	return s.validateHours()
}

// Runtime is what the service remembers about one provider's check-ins.
type Runtime struct {
	LastRunAt      *time.Time `json:"last_run_at"`
	LastOutcome    Outcome    `json:"last_outcome"`
	LastMessage    string     `json:"last_message"`
	UsedPercent    *float64   `json:"used_percent"`
	WindowResetAt  *time.Time `json:"window_reset_at"`
	NextDueAt      *time.Time `json:"next_due_at"`
	FailingSince   *time.Time `json:"failing_since"`
	LastNotifiedAt *time.Time `json:"last_notified_at"`
	// DueResets counts how often a user's change made the provider due now, so a run can tell
	// that one happened while it was in progress. No run outlives the process, so it is not saved.
	DueResets int `json:"-"`
}

func (r *Runtime) makeDue() {
	r.NextDueAt = nil
	r.DueResets++
}

// Run is one recorded check-in.
type Run struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Provider   Provider  `json:"provider"`
	Trigger    Trigger   `json:"trigger"`
	Outcome    Outcome   `json:"outcome"`
	DurationMS int64     `json:"duration_ms"`
	Message    string    `json:"message"`
	Output     string    `json:"output"`
}

// OpenAIAuth is the stored ChatGPT sign-in. It holds secrets.
type OpenAIAuth struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
	Email        string `json:"email"`
	PlanType     string `json:"plan_type"`
	// AccessExpiry is nil when the access token does not state one.
	AccessExpiry *time.Time `json:"access_expiry"`
	SignedInAt   time.Time  `json:"signed_in_at"`
}

type claudeAuth struct {
	OAuthToken string    `json:"oauth_token"`
	SetAt      time.Time `json:"set_at"`
}

// PerProvider holds one value per provider. Fixed fields rather than a map let JSON
// decoding keep the defaults of fields the file does not have.
type PerProvider[T any] struct {
	OpenAI T `json:"openai"`
	Claude T `json:"claude"`
}

// For returns the provider's value, or nil for an unknown provider.
func (v *PerProvider[T]) For(p Provider) *T {
	switch p {
	case OpenAI:
		return &v.OpenAI
	case Claude:
		return &v.Claude
	}
	return nil
}

// state is the file's content. Values behind its pointers and slices are never modified in
// place, only replaced, so a shallow copy is a safe snapshot.
type state struct {
	Settings   PerProvider[Settings] `json:"settings"`
	Runtime    PerProvider[Runtime]  `json:"runtime"`
	OpenAIAuth *OpenAIAuth           `json:"openai_auth"`
	ClaudeAuth *claudeAuth           `json:"claude_auth"`
	History    []Run                 `json:"history"`
}

func defaultState() state {
	base := Settings{Enabled: true, IntervalMinutes: defaultIntervalMinutes, FollowReset: true, Prompt: defaultPrompt}
	// An empty history rather than nil encodes as [] instead of null.
	st := state{Settings: PerProvider[Settings]{OpenAI: base, Claude: base}, History: []Run{}}
	st.Settings.OpenAI.Model = defaultOpenAIModel
	return st
}

// loggedIn reports whether credentials are stored for the provider, not whether they still work.
func (s *state) loggedIn(p Provider) bool {
	switch p {
	case OpenAI:
		return s.OpenAIAuth != nil
	case Claude:
		return s.ClaudeAuth != nil
	}
	return false
}

func (s *state) display(p Provider) State {
	outcome := s.Runtime.For(p).LastOutcome
	switch {
	case !s.Settings.For(p).Enabled:
		return StateDisabled
	case !s.loggedIn(p):
		return StateLoginNeeded
	case outcome == "":
		return StateWaiting
	}
	return State(outcome)
}

func (s *state) secrets() []string {
	var out []string
	if a := s.OpenAIAuth; a != nil {
		out = append(out, a.IDToken, a.AccessToken, a.RefreshToken)
	}
	if a := s.ClaudeAuth; a != nil {
		out = append(out, a.OAuthToken)
	}
	return out
}

// OpenAIStatus describes the ChatGPT sign-in without its tokens.
type OpenAIStatus struct {
	SignedIn     bool       `json:"signed_in"`
	AccountID    string     `json:"account_id"`
	Email        string     `json:"email"`
	PlanType     string     `json:"plan_type"`
	AccessExpiry *time.Time `json:"access_expiry"`
	SignedInAt   *time.Time `json:"signed_in_at"`
}

// ClaudeStatus describes the Claude token without its value.
type ClaudeStatus struct {
	TokenSet bool       `json:"token_set"`
	SetAt    *time.Time `json:"set_at"`
}

// Snapshot is a copy of the state without secrets. History is newest first.
type Snapshot struct {
	Settings PerProvider[Settings] `json:"settings"`
	Runtime  PerProvider[Runtime]  `json:"runtime"`
	States   PerProvider[State]    `json:"states"`
	OpenAI   OpenAIStatus          `json:"openai"`
	Claude   ClaudeStatus          `json:"claude"`
	History  []Run                 `json:"history"`
	// At is the clock reading the next due times were computed for.
	At time.Time `json:"-"`
}
