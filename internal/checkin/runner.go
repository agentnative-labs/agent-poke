package checkin

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/notify"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

var (
	ErrAlreadyRunning = errors.New("a check-in for this provider is already running")
	ErrLoginNeeded    = errors.New("login needed: no credentials are stored for this provider")
	ErrStopped        = errors.New("the service is shutting down")
)

// Checker sends one real model request to a provider.
type Checker interface {
	CheckIn(ctx context.Context, s store.Settings) Result
}

// Notifier delivers a failure message and reports whether it was sent.
type Notifier interface {
	Notify(ctx context.Context, f notify.Failure) bool
}

type Options struct {
	Store    *store.Store
	Checkers store.PerProvider[Checker]
	Notifier Notifier
	Log      *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
}

// Runner executes check-ins, at most one at a time per provider.
type Runner struct {
	// ctx is the service's: a run must outlive the web request that started it.
	ctx context.Context
	Options

	mu      sync.Mutex
	running map[store.Provider]bool
	wg      sync.WaitGroup
}

// NewRunner returns a runner whose check-ins are cancelled when ctx ends.
func NewRunner(ctx context.Context, o Options) *Runner {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Runner{ctx: ctx, Options: o, running: map[store.Provider]bool{}}
}

// Start begins a check-in in the background and returns at once. It fails with
// ErrAlreadyRunning while the provider has one in progress, and with ErrLoginNeeded, without
// recording a run, when it has no credentials.
func (r *Runner) Start(p store.Provider, trigger store.Trigger) error {
	if !p.Valid() {
		return store.ErrUnknownProvider
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return ErrStopped
	}
	if r.running[p] {
		return ErrAlreadyRunning
	}
	if !r.Store.LoggedIn(p) {
		return ErrLoginNeeded
	}
	r.running[p] = true
	r.wg.Go(func() {
		defer r.release(p)
		r.run(p, trigger)
	})
	return nil
}

// Running reports whether the provider has a check-in in progress.
func (r *Runner) Running(p store.Provider) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[p]
}

// Wait blocks until the check-ins in progress end. Call it after the runner's context ended.
func (r *Runner) Wait() {
	// A Start that passed its context check has added to wg once the lock is free.
	r.mu.Lock()
	r.mu.Unlock() //nolint:staticcheck // the empty section orders Wait after any such Start
	r.wg.Wait()
}

func (r *Runner) release(p store.Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.running, p)
}

func (r *Runner) run(p store.Provider, trigger store.Trigger) {
	began := r.Now()
	// Read before the settings and credentials, so a change in between is not missed.
	dueResets := r.Store.DueResets(p)
	res := (*r.Checkers.For(p)).CheckIn(r.ctx, r.Store.Settings(p))
	ended := r.Now()
	// A run cut off by a shutdown says nothing about the provider; it stays due and runs after the restart.
	if r.ctx.Err() != nil && res.Outcome == store.OutcomeFailed {
		r.Log.Info("check-in interrupted by shutdown", "provider", p)
		return
	}
	run, rt, err := r.Store.RecordRun(store.Run{
		ID: rand.Text(), At: began, Provider: p, Trigger: trigger, Outcome: res.Outcome,
		DurationMS: ended.Sub(began).Milliseconds(), Message: res.Message, Output: res.Output,
	}, func(s store.Settings, rt *store.Runtime) {
		applyResult(rt, s, res, ended)
		if rt.DueResets != dueResets {
			// New credentials or re-enabling during the run asked for a check-in this run was not.
			rt.NextDueAt = nil
		}
	})
	if err != nil {
		r.Log.Error("could not save the check-in", "provider", p, "error", err)
	}
	r.Log.Info("check-in finished", "provider", p, "trigger", trigger, "outcome", run.Outcome,
		"duration_ms", run.DurationMS, "message", run.Message, "next_due_at", rt.NextDueAt)
	r.notify(run, rt, ended)
}

func applyResult(rt *store.Runtime, s store.Settings, res Result, now time.Time) {
	// A run that learned nothing about the window leaves the last known values.
	if res.Window.UsedPercent != nil {
		rt.UsedPercent = res.Window.UsedPercent
	}
	if res.Window.ResetAt != nil {
		rt.WindowResetAt = res.Window.ResetAt
	}
	next := NextDue(now, s, res)
	rt.NextDueAt = &next
	switch {
	case res.Outcome != store.OutcomeFailed:
		rt.FailingSince = nil
	case rt.FailingSince == nil:
		rt.FailingSince = &now
	}
}

func (r *Runner) notify(run store.Run, rt store.Runtime, now time.Time) {
	if !notify.Due(rt, now) {
		return
	}
	if !r.Notifier.Notify(r.ctx, notify.Failure{Provider: run.Provider, Message: run.Message, Output: run.Output, At: now}) {
		return
	}
	if err := r.Store.MarkNotified(run.Provider, now); err != nil {
		r.Log.Error("could not save the notification time", "provider", run.Provider, "error", err)
	}
}
