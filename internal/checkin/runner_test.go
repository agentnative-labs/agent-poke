package checkin

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/notify"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

type checkerFunc func(context.Context, store.Settings) Result

func (f checkerFunc) CheckIn(ctx context.Context, s store.Settings) Result { return f(ctx, s) }

type fakeNotifier struct {
	mu     sync.Mutex
	refuse bool
	sent   []notify.Failure
}

func (n *fakeNotifier) Notify(_ context.Context, f notify.Failure) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.refuse {
		return false
	}
	n.sent = append(n.sent, f)
	return true
}

type fixture struct {
	runner   *Runner
	store    *store.Store
	notifier *fakeNotifier
	now      time.Time
	cancel   context.CancelFunc
}

func newFixture(t *testing.T, checkers store.PerProvider[Checker]) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fixture{notifier: &fakeNotifier{}, now: start, cancel: cancel}
	now := func() time.Time { return f.now }
	st, err := store.OpenWithClock(t.TempDir(), now)
	if err != nil {
		t.Fatal(err)
	}
	f.store = st
	alwaysActive(t, st)
	if err := errors.Join(st.SetOpenAIAuth(store.OpenAIAuth{RefreshToken: "r"}), st.SetClaudeToken("c")); err != nil {
		t.Fatal(err)
	}
	f.runner = NewRunner(ctx, Options{
		Store: st, Checkers: checkers, Notifier: f.notifier, Log: slog.New(slog.DiscardHandler),
		Now: now,
	})
	return f
}

// alwaysActive keeps tests independent of the time zone. Call it before logging in: start can lie
// outside the default hours in local time, and clearing them then would postpone the first check-in.
func alwaysActive(t *testing.T, st *store.Store) {
	t.Helper()
	for _, p := range store.Providers() {
		s := st.Settings(p)
		s.ActiveStart, s.ActiveEnd = "", ""
		if err := st.UpdateSettings(p, s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManualRunOutsideTheActivePeriod(t *testing.T) {
	f := newFixture(t, store.PerProvider[Checker]{Claude: checkerFunc(func(context.Context, store.Settings) Result {
		return Result{Outcome: store.OutcomeOK}
	})})
	s := f.store.Settings(store.Claude)
	s.ActiveStart, s.ActiveEnd = "06:00", "22:00"
	if err := f.store.UpdateSettings(store.Claude, s); err != nil {
		t.Fatal(err)
	}
	f.now = time.Date(2026, 12, 1, 23, 0, 0, 0, time.Local)
	rt := f.runOnce(t, store.Claude, store.TriggerManual)
	if want := time.Date(2026, 12, 2, 6, 0, 0, 0, time.Local); len(f.store.History()) != 1 || !rt.NextDueAt.Equal(want) {
		t.Fatalf("next due %v, want %v", rt.NextDueAt, want)
	}
}

// runOnce runs one check-in to its end.
func (f *fixture) runOnce(t *testing.T, p store.Provider, trigger store.Trigger) store.Runtime {
	t.Helper()
	if err := f.runner.Start(p, trigger); err != nil {
		t.Fatal(err)
	}
	f.runner.Wait()
	snap := f.store.Snapshot()
	return *snap.Runtime.For(p)
}

func TestRunIsRecorded(t *testing.T) {
	reset := start.Add(2 * time.Hour)
	f := newFixture(t, store.PerProvider[Checker]{OpenAI: checkerFunc(func(_ context.Context, s store.Settings) Result {
		return Result{Outcome: store.OutcomeOK, Message: "fine", Output: s.Model, Window: Window{UsedPercent: Percent(3), ResetAt: &reset}}
	})})
	rt := f.runOnce(t, store.OpenAI, store.TriggerManual)
	if !rt.NextDueAt.Equal(reset.Add(time.Minute)) || *rt.UsedPercent != 3 || !rt.WindowResetAt.Equal(reset) ||
		rt.LastOutcome != store.OutcomeOK || rt.LastMessage != "fine" || !rt.LastRunAt.Equal(start) {
		t.Fatalf("runtime %+v", rt)
	}
	h := f.store.History()
	if len(h) != 1 || h[0].ID == "" || h[0].Trigger != store.TriggerManual || h[0].Output != "gpt-6-luna" || h[0].Provider != store.OpenAI {
		t.Fatalf("history %+v", h)
	}
}

func TestLimitResetIsNotTheWindowReset(t *testing.T) {
	window, limit := start.Add(2*time.Hour), start.Add(70*time.Hour)
	f := newFixture(t, store.PerProvider[Checker]{Claude: checkerFunc(func(context.Context, store.Settings) Result {
		return Result{Outcome: store.OutcomeLimited, Window: Window{UsedPercent: Percent(50), ResetAt: &window}, LimitResetAt: &limit}
	})})
	rt := f.runOnce(t, store.Claude, store.TriggerScheduled)
	if !rt.WindowResetAt.Equal(window) || *rt.UsedPercent != 50 || !rt.NextDueAt.Equal(limit.Add(resetMargin)) {
		t.Fatalf("runtime %+v", rt)
	}
}

func TestChangeDuringARunKeepsTheProviderDue(t *testing.T) {
	setEnabled := func(st *store.Store, enabled bool) error {
		s := st.Settings(store.Claude)
		s.Enabled = enabled
		return st.UpdateSettings(store.Claude, s)
	}
	tests := []struct {
		name   string
		change func(*store.Store) error
		due    bool
	}{
		{"no change", func(*store.Store) error { return nil }, false},
		{"other settings", func(st *store.Store) error {
			s := st.Settings(store.Claude)
			s.IntervalMinutes = 30
			return st.UpdateSettings(store.Claude, s)
		}, false},
		{"new token", func(st *store.Store) error { return st.SetClaudeToken("c2") }, true},
		{"enabled again", func(st *store.Store) error { return errors.Join(setEnabled(st, false), setEnabled(st, true)) }, true},
		{"the other provider's login", func(st *store.Store) error { return st.SetOpenAIAuth(store.OpenAIAuth{RefreshToken: "r2"}) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var f *fixture
			change := tt.change
			f = newFixture(t, store.PerProvider[Checker]{Claude: checkerFunc(func(context.Context, store.Settings) Result {
				if err := change(f.store); err != nil {
					t.Error(err)
				}
				return Result{Outcome: store.OutcomeOK}
			})})
			f.runOnce(t, store.Claude, store.TriggerScheduled)
			if got := f.store.Due(store.Claude, start); got != tt.due {
				t.Fatalf("due %v, want %v", got, tt.due)
			}
			change = func(*store.Store) error { return nil }
			f.runOnce(t, store.Claude, store.TriggerScheduled)
			if f.store.Due(store.Claude, start) {
				t.Fatal("a later run without a change must schedule the next one")
			}
		})
	}
}

func TestOneRunPerProvider(t *testing.T) {
	release := make(chan struct{})
	blocked := checkerFunc(func(context.Context, store.Settings) Result {
		<-release
		return Result{Outcome: store.OutcomeOK}
	})
	quick := checkerFunc(func(context.Context, store.Settings) Result { return Result{Outcome: store.OutcomeOK} })
	f := newFixture(t, store.PerProvider[Checker]{OpenAI: blocked, Claude: quick})
	if err := f.runner.Start(store.OpenAI, store.TriggerManual); err != nil {
		t.Fatal(err)
	}
	if err := f.runner.Start(store.OpenAI, store.TriggerScheduled); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second start: %v", err)
	}
	if err := f.runner.Start(store.Claude, store.TriggerManual); err != nil || !f.runner.Running(store.OpenAI) {
		t.Fatalf("the other provider must be able to run: %v", err)
	}
	close(release)
	f.runner.Wait()
	if f.runner.Running(store.OpenAI) || len(f.store.History()) != 2 {
		t.Fatalf("history %+v", f.store.History())
	}
	if err := f.runner.Start("other", store.TriggerManual); !errors.Is(err, store.ErrUnknownProvider) {
		t.Fatalf("unknown provider: %v", err)
	}
}

func TestNotificationTransitions(t *testing.T) {
	res := Failed("boom", "out")
	f := newFixture(t, store.PerProvider[Checker]{Claude: checkerFunc(func(context.Context, store.Settings) Result { return res })})
	step := func(name string, after time.Duration, r Result, wantSent int, wantFailing bool) {
		t.Helper()
		f.now = f.now.Add(after)
		res = r
		rt := f.runOnce(t, store.Claude, store.TriggerScheduled)
		if len(f.notifier.sent) != wantSent || (rt.FailingSince != nil) != wantFailing {
			t.Fatalf("%s: %d sent, failing since %v", name, len(f.notifier.sent), rt.FailingSince)
		}
	}
	failed, ok, limited := res, Result{Outcome: store.OutcomeOK}, Result{Outcome: store.OutcomeLimited}
	step("limited", 0, limited, 0, false)
	f.notifier.refuse = true
	step("not delivered", time.Minute, failed, 0, true)
	f.notifier.refuse = false
	step("delivered on the next failure", time.Minute, failed, 1, true)
	step("still failing", 5*time.Hour, failed, 1, true)
	step("6 hours after the last message", time.Hour, failed, 2, true)
	step("recovery", time.Minute, ok, 2, false)
	step("failing again", time.Minute, failed, 3, true)
	if got := f.notifier.sent[0]; got.Provider != store.Claude || got.Message != "boom" || got.Output != "out" {
		t.Fatalf("sent %+v", got)
	}
}

func TestShutdownIsNotAFailure(t *testing.T) {
	f := newFixture(t, store.PerProvider[Checker]{OpenAI: checkerFunc(func(ctx context.Context, _ store.Settings) Result {
		<-ctx.Done()
		return Failed("cancelled", "")
	})})
	if err := f.runner.Start(store.OpenAI, store.TriggerScheduled); err != nil {
		t.Fatal(err)
	}
	f.cancel()
	f.runner.Wait()
	if len(f.store.History()) != 0 || len(f.notifier.sent) != 0 || !f.store.Due(store.OpenAI, start) {
		t.Fatal("an interrupted run must leave no trace and stay due")
	}
	if err := f.runner.Start(store.OpenAI, store.TriggerManual); !errors.Is(err, ErrStopped) {
		t.Fatalf("start after shutdown: %v", err)
	}
}
