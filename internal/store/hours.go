package store

import (
	"fmt"
	"time"
)

const (
	clockTimeLayout = "15:04"
	minutesPerHour  = 60

	defaultOpenAIActiveStart = "07:30"
	defaultOpenAIActiveEnd   = "23:00"
	defaultClaudeActiveStart = "06:00"
	defaultClaudeActiveEnd   = "22:00"
)

// NextActive returns t when it lies inside the daily active period [ActiveStart, ActiveEnd) in
// loc, and otherwise the next start after t. Without active hours every time is inside.
func (s Settings) NextActive(t time.Time, loc *time.Location) time.Time {
	start, startOK := minuteOfDay(s.ActiveStart)
	end, endOK := minuteOfDay(s.ActiveEnd)
	if !startOK || !endOK {
		return t
	}
	inside := func(at time.Time) bool {
		minute := wallMinute(at.In(loc))
		if start > end {
			return minute >= start || minute < end
		}
		return minute >= start && minute < end
	}
	if inside(t) {
		return t
	}
	return nextOpening(t.In(loc), start, inside)
}

// nextOpening returns the first instant after t, in t's location, at which the period opens: at
// the wall clock start, or at a clock change that jumps into the period.
func nextOpening(t time.Time, start int, inside func(time.Time) bool) time.Time {
	var first time.Time
	consider := func(at time.Time) {
		if at.After(t) && inside(at) && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	_, offset := t.Zone()
	offsets := [2]int{offset, offset}
	if _, change := t.ZoneBounds(); !change.IsZero() {
		_, offsets[1] = change.Zone()
		consider(change)
	}
	year, month, day := t.Date()
	// Two days ahead, because a clock change can skip tomorrow's whole period.
	for ahead := range 3 {
		wall := time.Date(year, month, day+ahead, 0, start, 0, 0, time.UTC)
		// time.Date picks only one instant for a repeated or skipped time, so try both offsets.
		for _, off := range offsets {
			at := wall.Add(-time.Duration(off) * time.Second).In(t.Location())
			if wallMinute(at) == start {
				consider(at)
			}
		}
	}
	return first
}

func wallMinute(t time.Time) int {
	return t.Hour()*minutesPerHour + t.Minute()
}

func (s Settings) validateHours() error {
	if s.ActiveStart == "" && s.ActiveEnd == "" {
		return nil
	}
	if s.ActiveStart == "" || s.ActiveEnd == "" {
		return fmt.Errorf("%w: set both active hours or neither", ErrInvalidSettings)
	}
	_, startOK := minuteOfDay(s.ActiveStart)
	_, endOK := minuteOfDay(s.ActiveEnd)
	if !startOK || !endOK {
		return fmt.Errorf("%w: active hours must be HH:MM from 00:00 to 23:59", ErrInvalidSettings)
	}
	if s.ActiveStart == s.ActiveEnd {
		return fmt.Errorf("%w: active hours must differ", ErrInvalidSettings)
	}
	return nil
}

func minuteOfDay(value string) (int, bool) {
	// The layout alone would also accept a one-digit hour.
	if len(value) != len(clockTimeLayout) {
		return 0, false
	}
	t, err := time.Parse(clockTimeLayout, value)
	if err != nil {
		return 0, false
	}
	return wallMinute(t), true
}

// setFreshHours is only for a new state: an existing file without active hours stays always active.
func (s *state) setFreshHours() {
	openAI, claude := &s.Settings.OpenAI, &s.Settings.Claude
	openAI.ActiveStart, openAI.ActiveEnd = defaultOpenAIActiveStart, defaultOpenAIActiveEnd
	claude.ActiveStart, claude.ActiveEnd = defaultClaudeActiveStart, defaultClaudeActiveEnd
}

// shownDue is the provider's next check-in for display. A check-in that waits for the active
// period shows the next start; the stored value is left as it is.
func (s *state) shownDue(p Provider, now time.Time) *time.Time {
	settings, rt := s.Settings.For(p), s.Runtime.For(p)
	if !settings.Enabled || !s.loggedIn(p) {
		return rt.NextDueAt
	}
	pending := now
	if rt.NextDueAt != nil && rt.NextDueAt.After(now) {
		pending = *rt.NextDueAt
	}
	next := settings.NextActive(pending, time.Local)
	if next.Equal(pending) {
		return rt.NextDueAt
	}
	return &next
}
