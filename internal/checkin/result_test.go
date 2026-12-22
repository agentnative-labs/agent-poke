package checkin

import (
	"math"
	"testing"
	"time"

	"github.com/semiherdogan/agent-poke-go/internal/store"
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
