package checkin

import (
	"math"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

var start = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestNextDue(t *testing.T) {
	in := func(d time.Duration) *time.Time { at := start.Add(d); return &at }
	tests := []struct {
		name     string
		outcome  store.Outcome
		follow   bool
		interval int
		reset    *time.Time
		want     time.Duration
	}{
		{"ok follows the reset", store.OutcomeOK, true, 60, in(3 * time.Hour), 3*time.Hour + time.Minute},
		{"ok follows a reset at the cap", store.OutcomeOK, true, 60, in(5*time.Hour + 30*time.Minute), 5*time.Hour + 31*time.Minute},
		{"ok ignores a reset past the cap", store.OutcomeOK, true, 60, in(5*time.Hour + 31*time.Minute), time.Hour},
		{"ok ignores a past reset", store.OutcomeOK, true, 60, in(-time.Minute), time.Hour},
		{"ok ignores a reset that is now", store.OutcomeOK, true, 60, in(0), time.Hour},
		{"ok without a reset", store.OutcomeOK, true, 60, nil, time.Hour},
		{"ok with follow off", store.OutcomeOK, false, 60, in(3 * time.Hour), time.Hour},
		{"limited waits for the reset without a cap", store.OutcomeLimited, false, 60, in(72 * time.Hour), 72*time.Hour + time.Minute},
		{"limited without a reset", store.OutcomeLimited, true, 60, nil, time.Hour},
		{"limited with a past reset", store.OutcomeLimited, true, 60, in(-time.Hour), time.Hour},
		{"failed retries in 15 minutes", store.OutcomeFailed, true, 60, in(3 * time.Hour), 15 * time.Minute},
		{"failed with a shorter interval", store.OutcomeFailed, true, 5, nil, 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := store.Settings{IntervalMinutes: tt.interval, FollowReset: tt.follow}
			res := Result{Outcome: tt.outcome, Window: Window{ResetAt: tt.reset}}
			if tt.outcome == store.OutcomeLimited {
				// The 5-hour window's reset must not schedule a limited run.
				res.Window.ResetAt, res.LimitResetAt = in(2*time.Hour), tt.reset
			}
			got := NextDue(start, s, res)
			if want := start.Add(tt.want); !got.Equal(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}

func TestNextDueStaysInTheActivePeriod(t *testing.T) {
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, time.Local) }
	ptr := func(v time.Time) *time.Time { return &v }
	tests := []struct {
		name   string
		now    time.Time
		follow bool
		result Result
		want   time.Time
	}{
		{"ok follows a reset inside", at(1, 12, 0), true, Result{Outcome: store.OutcomeOK, Window: Window{ResetAt: ptr(at(1, 17, 0))}}, at(1, 17, 1)},
		{"ok follows a reset outside", at(1, 18, 0), true, Result{Outcome: store.OutcomeOK, Window: Window{ResetAt: ptr(at(1, 23, 0))}}, at(2, 6, 0)},
		// A window opened at night is still open at the first check-in of the day.
		{"ok at the start with an open window", at(2, 6, 0), true, Result{Outcome: store.OutcomeOK, Window: Window{ResetAt: ptr(at(2, 8, 0))}}, at(2, 8, 1)},
		{"ok with the interval", at(1, 21, 30), false, Result{Outcome: store.OutcomeOK}, at(2, 6, 0)},
		{"failed", at(1, 21, 50), true, Result{Outcome: store.OutcomeFailed}, at(2, 6, 0)},
		{"limited", at(1, 12, 0), true, Result{Outcome: store.OutcomeLimited, LimitResetAt: ptr(at(4, 2, 0))}, at(4, 6, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := store.Settings{IntervalMinutes: 60, FollowReset: tt.follow, ActiveStart: "06:00", ActiveEnd: "22:00"}
			if got := NextDue(tt.now, s, tt.result); !got.Equal(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReportedValuesAreBounded(t *testing.T) {
	if Percent(math.NaN()) != nil || *Percent(-1) != 0 || *Percent(130) != 100 || *Percent(42.5) != 42.5 {
		t.Error("percent is not bounded")
	}
	seconds := float64(start.Add(time.Hour).Unix())
	if got := ResetTime(seconds, start); got == nil || !got.Equal(start.Add(time.Hour)) {
		t.Errorf("reset %v", got)
	}
	for _, v := range []float64{0, -5, math.NaN(), seconds * 1000} {
		if got := ResetTime(v, start); got != nil {
			t.Errorf("ResetTime(%v) = %v, want unknown", v, got)
		}
	}
}
