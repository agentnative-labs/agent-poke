// Package checkin defines the result of a provider check-in and runs and records check-ins.
package checkin

import (
	"math"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	// WindowLength is the usage window the service opens.
	WindowLength = 5 * time.Hour

	maxPercent = 100
	// maxResetAhead bounds a believable reset time; milliseconds read as seconds land far beyond it.
	maxResetAhead = 400 * 24 * time.Hour

	// resetMargin keeps the next check-in clear of the window's last second.
	resetMargin = time.Minute
	// maxFollowAhead is the window length plus tolerance; a later reset belongs to another window.
	maxFollowAhead = WindowLength + 30*time.Minute
	failureRetry   = 15 * time.Minute
)

// Window is what a provider reported about its 5-hour usage window; nil means unknown.
type Window struct {
	UsedPercent *float64
	ResetAt     *time.Time
}

// Result is the outcome of one check-in.
type Result struct {
	Outcome store.Outcome
	Message string
	Output  string
	Window  Window
	// LimitResetAt is when the limit behind OutcomeLimited resets; nil means unknown. The limit
	// can belong to a longer window than the 5-hour one, so it only schedules the next check-in.
	LimitResetAt *time.Time
}

// Failed builds a failed result.
func Failed(message, output string) Result {
	return Result{Outcome: store.OutcomeFailed, Message: message, Output: output}
}

// Percent clamps a reported percentage; a value that is not finite is unknown.
func Percent(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	v = min(max(v, 0), maxPercent)
	return &v
}

// ResetTime converts Unix seconds to a time; a value that cannot be a reset time is unknown.
func ResetTime(unix float64, now time.Time) *time.Time {
	if !(unix > 0 && unix <= float64(now.Add(maxResetAhead).Unix())) {
		return nil
	}
	t := time.Unix(int64(unix), 0)
	return &t
}

// NextDue returns when the provider should be checked again after a run that ended at now.
func NextDue(now time.Time, s store.Settings, r Result) time.Time {
	return s.NextActive(unboundedNextDue(now, s, r), time.Local)
}

// unboundedNextDue ignores the active hours.
func unboundedNextDue(now time.Time, s store.Settings, r Result) time.Time {
	switch r.Outcome {
	case store.OutcomeOK:
		if reset := r.Window.ResetAt; s.FollowReset && ahead(reset, now) && reset.Sub(now) <= maxFollowAhead {
			return reset.Add(resetMargin)
		}
	case store.OutcomeLimited:
		if ahead(r.LimitResetAt, now) {
			return r.LimitResetAt.Add(resetMargin)
		}
	case store.OutcomeFailed:
		return now.Add(min(failureRetry, s.Interval()))
	}
	return now.Add(s.Interval())
}

func ahead(reset *time.Time, now time.Time) bool { return reset != nil && reset.After(now) }
