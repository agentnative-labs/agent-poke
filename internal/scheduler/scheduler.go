// Package scheduler starts check-ins when they are due.
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const tickInterval = 30 * time.Second

// Runner starts a check-in without waiting for it, so one slow provider cannot delay another.
type Runner interface {
	Start(p store.Provider, trigger store.Trigger) error
	Running(p store.Provider) bool
}

type Scheduler struct {
	store  *store.Store
	runner Runner
	log    *slog.Logger
	now    func() time.Time
	every  time.Duration
}

func New(s *store.Store, r Runner, log *slog.Logger) *Scheduler {
	return &Scheduler{store: s, runner: r, log: log, now: time.Now, every: tickInterval}
}

// Run checks for due providers at once and then on every tick, until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(s.every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.tick()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (s *Scheduler) tick() {
	for _, p := range store.Providers() {
		// Running comes first: a run saves its next due time before it stops counting as running.
		if s.runner.Running(p) || !s.store.Due(p, s.now()) {
			continue
		}
		if err := s.runner.Start(p, store.TriggerScheduled); err != nil && !expected(err) {
			s.log.Error("could not start a scheduled check-in", "provider", p, "error", err)
		}
	}
}

// expected reports whether the provider's state changed between the due check and the start.
func expected(err error) bool {
	return errors.Is(err, checkin.ErrAlreadyRunning) || errors.Is(err, checkin.ErrLoginNeeded) || errors.Is(err, checkin.ErrStopped)
}
