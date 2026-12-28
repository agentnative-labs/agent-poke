// Package store keeps settings, credentials, runtime state and run history in one JSON file.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	fileName    = "state.json"
	tempPattern = "state-*.tmp"

	maxHistory      = 200
	maxOutputBytes  = 4 << 10
	maxMessageBytes = 500
)

// Store is safe for concurrent use.
type Store struct {
	path string
	now  func() time.Time

	mu    sync.Mutex
	state state
}

// Open reads the state file in dir, or starts from defaults when there is none. An
// unreadable file is an error and is left untouched. Temp files of interrupted writes are
// deleted, because they hold credentials.
func Open(dir string) (*Store, error) { return OpenWithClock(dir, time.Now) }

// OpenWithClock is Open with the given clock, for tests that need a fixed time.
func OpenWithClock(dir string, now func() time.Time) (*Store, error) {
	if err := removeStaleTemps(dir); err != nil {
		return nil, fmt.Errorf("remove stale temp files: %w", err)
	}
	s := &Store{path: filepath.Join(dir, fileName), now: now, state: defaultState()}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		s.state.setFreshHours()
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("state file %s is corrupt: %w", s.path, err)
	}
	for _, p := range Providers() {
		if err := s.state.Settings.For(p).validate(p); err != nil {
			return nil, fmt.Errorf("state file %s: %s: %w", s.path, p, err)
		}
	}
	return s, nil
}

// Snapshot returns a copy of the state without token values.
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Snapshot{Settings: s.state.Settings, Runtime: s.state.Runtime, History: slices.Clone(s.state.History)}
	now := s.now()
	out.At = now
	for _, p := range Providers() {
		*out.States.For(p) = s.state.display(p)
		out.Runtime.For(p).NextDueAt = s.state.shownDue(p, now)
	}
	if a := s.state.OpenAIAuth; a != nil {
		at := a.SignedInAt
		out.OpenAI = OpenAIStatus{
			SignedIn: true, AccountID: a.AccountID, Email: a.Email, PlanType: a.PlanType,
			AccessExpiry: a.AccessExpiry, SignedInAt: &at,
		}
	}
	if a := s.state.ClaudeAuth; a != nil {
		at := a.SetAt
		out.Claude = ClaudeStatus{TokenSet: true, SetAt: &at}
	}
	return out
}

// History returns the recorded runs, newest first.
func (s *Store) History() []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.state.History)
}

// Settings returns the provider's settings; an unknown provider has none.
func (s *Store) Settings(p Provider) Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.state.Settings.For(p); v != nil {
		return *v
	}
	return Settings{}
}

// UpdateSettings validates and saves the provider's settings. Enabling a disabled provider makes
// it due now; changed active hours can only postpone a pending check-in.
func (s *Store) UpdateSettings(p Provider, next Settings) error {
	if !p.Valid() {
		return ErrUnknownProvider
	}
	if err := next.validate(p); err != nil {
		return err
	}
	return s.update(func(st *state) {
		current, rt := st.Settings.For(p), st.Runtime.For(p)
		hoursChanged := next.ActiveStart != current.ActiveStart || next.ActiveEnd != current.ActiveEnd
		if hoursChanged {
			// The time under the old hours covers a nil or overdue value, which would otherwise move forward.
			if pending := st.shownDue(p, s.now()); pending != nil {
				due := next.NextActive(*pending, time.Local)
				rt.NextDueAt = &due
			}
		}
		if next.Enabled && !current.Enabled {
			rt.makeDue()
		}
		*current = next
	})
}

// LoggedIn reports whether credentials are stored for the provider, not whether they still work.
func (s *Store) LoggedIn(p Provider) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.loggedIn(p)
}

// Due reports whether the provider is enabled, has credentials, its next check-in time is
// missing or has passed, and now is inside its active hours.
func (s *Store) Due(p Provider, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, rt := s.state.Settings.For(p), s.state.Runtime.For(p)
	if settings == nil || !settings.Enabled || !s.state.loggedIn(p) {
		return false
	}
	if rt.NextDueAt != nil && rt.NextDueAt.After(now) {
		return false
	}
	return settings.NextActive(now, time.Local).Equal(now)
}

// DueResets returns the provider's Runtime.DueResets; an unknown provider has none.
func (s *Store) DueResets(p Provider) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt := s.state.Runtime.For(p); rt != nil {
		return rt.DueResets
	}
	return 0
}

// RecordRun adds the run to the history and lets update change the provider's runtime
// state with the current settings, in one write. Stored text is redacted and capped; the
// stored run and runtime are returned. They are valid even when the write fails, since the
// new state is then kept in memory: losing the next due time would repeat the run every tick.
func (s *Store) RecordRun(run Run, update func(Settings, *Runtime)) (Run, Runtime, error) {
	if !run.Provider.Valid() {
		return Run{}, Runtime{}, ErrUnknownProvider
	}
	var rt Runtime
	err := s.updateKeeping(func(st *state) {
		secrets := st.secrets()
		run.Message = text.Head(text.Redact(run.Message, secrets...), maxMessageBytes)
		run.Output = text.Head(text.Redact(run.Output, secrets...), maxOutputBytes)
		history := append([]Run{run}, st.History...)
		st.History = history[:min(len(history), maxHistory)]
		target := st.Runtime.For(run.Provider)
		target.LastRunAt = &run.At
		target.LastOutcome = run.Outcome
		target.LastMessage = run.Message
		update(*st.Settings.For(run.Provider), target)
		rt = *target
	})
	return run, rt, err
}

// MarkNotified records when a failure message was last delivered.
func (s *Store) MarkNotified(p Provider, at time.Time) error {
	if !p.Valid() {
		return ErrUnknownProvider
	}
	return s.updateKeeping(func(st *state) { st.Runtime.For(p).LastNotifiedAt = &at })
}

// SetUsage records the usage window's values outside a run.
func (s *Store) SetUsage(p Provider, usedPercent *float64, resetAt *time.Time) error {
	if !p.Valid() {
		return ErrUnknownProvider
	}
	return s.update(func(st *state) {
		rt := st.Runtime.For(p)
		rt.UsedPercent, rt.WindowResetAt = usedPercent, resetAt
	})
}

// OpenAIAuth returns the stored sign-in with its tokens; ok is false when signed out.
func (s *Store) OpenAIAuth() (auth OpenAIAuth, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.OpenAIAuth == nil {
		return OpenAIAuth{}, false
	}
	return *s.state.OpenAIAuth, true
}

// SetOpenAIAuth stores a new sign-in and makes the provider due now.
func (s *Store) SetOpenAIAuth(auth OpenAIAuth) error {
	return s.update(func(st *state) {
		st.OpenAIAuth = &auth
		st.Runtime.OpenAI.makeDue()
	})
}

// ClearOpenAIAuth signs out of OpenAI locally.
func (s *Store) ClearOpenAIAuth() error {
	return s.update(func(st *state) { st.OpenAIAuth = nil })
}

// ReplaceOpenAIAuth stores next (nil clears the sign-in) only if the stored refresh token is
// still the given one, so a refresh in flight cannot undo a sign-out or a new sign-in. The
// new tokens stay in memory when the write fails, because the old refresh token is spent.
func (s *Store) ReplaceOpenAIAuth(refreshToken string, next *OpenAIAuth) (replaced bool, err error) {
	err = s.updateKeeping(func(st *state) {
		if st.OpenAIAuth != nil && st.OpenAIAuth.RefreshToken == refreshToken {
			st.OpenAIAuth, replaced = next, true
		}
	})
	return replaced, err
}

// ClaudeToken returns the stored token, or an empty string.
func (s *Store) ClaudeToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.ClaudeAuth == nil {
		return ""
	}
	return s.state.ClaudeAuth.OAuthToken
}

// SetClaudeToken stores a new token and makes the provider due now.
func (s *Store) SetClaudeToken(token string) error {
	token = strings.TrimSpace(token)
	// A token pasted from a wrapped terminal line has a line break inside.
	if token == "" || len(strings.Fields(token)) != 1 || strings.ContainsRune(token, 0) {
		return ErrInvalidToken
	}
	return s.update(func(st *state) {
		st.ClaudeAuth = &claudeAuth{OAuthToken: token, SetAt: s.now()}
		st.Runtime.Claude.makeDue()
	})
}

func (s *Store) ClearClaudeToken() error {
	return s.update(func(st *state) { st.ClaudeAuth = nil })
}

// update applies change only if the new state reaches the disk.
func (s *Store) update(change func(*state)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	change(&next)
	if err := s.write(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

// updateKeeping applies change in memory even when the write fails; the next write saves it.
func (s *Store) updateKeeping(change func(*state)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.state)
	return s.write(s.state)
}

func (s *Store) write(st state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	// CreateTemp makes the file with mode 0600.
	f, err := os.CreateTemp(filepath.Dir(s.path), tempPattern)
	if err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), s.path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("write state file: %w", err)
	}
	if err := syncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("sync data directory: %w", err)
	}
	return nil
}

// syncDir makes a rename in dir survive a power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	// Some file systems cannot sync a directory and answer EINVAL; no save could succeed there otherwise.
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

func removeStaleTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if match, _ := filepath.Match(tempPattern, e.Name()); !match || !e.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
