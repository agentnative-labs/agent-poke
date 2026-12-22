package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func local(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.Local)
}

func alwaysActive(t *testing.T, s *Store) *Store {
	t.Helper()
	for _, p := range Providers() {
		v := s.Settings(p)
		v.ActiveStart, v.ActiveEnd = "", ""
		must(t, s.UpdateSettings(p, v))
	}
	return s
}

func TestNextActive(t *testing.T) {
	zone := time.FixedZone("test", 3*60*60)
	in := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, zone)
	}
	day := Settings{ActiveStart: "06:00", ActiveEnd: "22:00"}
	night := Settings{ActiveStart: "20:00", ActiveEnd: "04:00"}
	tests := []struct {
		name     string
		settings Settings
		at, want time.Time
	}{
		{"inside", day, in(12, 1, 12, 0), in(12, 1, 12, 0)},
		{"before the start", day, in(12, 1, 5, 59), in(12, 1, 6, 0)},
		{"after the end", day, in(12, 1, 23, 0), in(12, 2, 6, 0)},
		{"at the start", day, in(12, 1, 6, 0), in(12, 1, 6, 0)},
		{"at the end", day, in(12, 1, 22, 0), in(12, 2, 6, 0)},
		{"wrapping before midnight", night, in(12, 1, 23, 0), in(12, 1, 23, 0)},
		{"wrapping after midnight", night, in(12, 2, 3, 59), in(12, 2, 3, 59)},
		{"wrapping at the end", night, in(12, 2, 4, 0), in(12, 2, 20, 0)},
		{"wrapping outside", night, in(12, 2, 19, 59), in(12, 2, 20, 0)},
		{"always active", Settings{}, in(12, 1, 3, 0), in(12, 1, 3, 0)},
		{"month rollover", day, in(11, 30, 22, 30), in(12, 1, 6, 0)},
		{"the location decides, not the time's zone", day, time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC), in(12, 2, 6, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.settings.NextActive(tt.at, zone); !got.Equal(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNextActiveAcrossClockChanges(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	must(t, err)
	// UTC inputs and results tell the two passes of a repeated hour apart.
	utc := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, time.UTC)
	}
	tests := []struct {
		name, start, end string
		at, want         time.Time
	}{
		{"skipped start opens at the change", "02:30", "22:00", utc(3, 8, 6, 45), utc(3, 8, 7, 0)},
		{"skipped period waits a day", "02:15", "02:45", utc(3, 8, 6, 45), utc(3, 9, 6, 15)},
		{"the day before a skipped period", "02:15", "02:45", utc(3, 7, 12, 0), utc(3, 9, 6, 15)},
		{"repeated start, before the first pass", "01:30", "22:00", utc(11, 1, 5, 10), utc(11, 1, 5, 30)},
		{"repeated start, second pass", "01:30", "22:00", utc(11, 1, 6, 10), utc(11, 1, 6, 30)},
		{"the change falls back into the period", "00:00", "01:30", utc(11, 1, 5, 40), utc(11, 1, 6, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Settings{ActiveStart: tt.start, ActiveEnd: tt.end}
			if got := v.NextActive(tt.at, zone); !got.Equal(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want.In(zone))
			}
		})
	}
}

func TestActiveHoursValidation(t *testing.T) {
	s := open(t, t.TempDir())
	base := s.Settings(Claude)
	for _, hours := range [][2]string{
		{"06:00", ""}, {"", "22:00"}, {"06:00", "06:00"}, {"6:00", "22:00"}, {"24:00", "22:00"},
		{"06:60", "22:00"}, {"06:00", "22:00:00"}, {"06.00", "22:00"}, {"06:00", "noon!"}, {"-1:00", "22:00"},
	} {
		v := base
		v.ActiveStart, v.ActiveEnd = hours[0], hours[1]
		if err := s.UpdateSettings(Claude, v); !errors.Is(err, ErrInvalidSettings) {
			t.Errorf("%q: %v", hours, err)
		}
	}
	for _, hours := range [][2]string{{"", ""}, {"00:00", "23:59"}, {"20:00", "04:00"}} {
		v := base
		v.ActiveStart, v.ActiveEnd = hours[0], hours[1]
		must(t, s.UpdateSettings(Claude, v))
	}
}

func TestFileWithoutActiveHoursStaysAlwaysActive(t *testing.T) {
	dir := t.TempDir()
	content := `{"settings":{"openai":{"enabled":true,"interval_minutes":60,"prompt":"Hi","model":"m"},` +
		`"claude":{"enabled":true,"interval_minutes":60,"prompt":"Hi"}}}`
	must(t, os.WriteFile(filepath.Join(dir, fileName), []byte(content), 0o600))
	s := open(t, dir)
	for _, p := range Providers() {
		if v := s.Settings(p); v.ActiveStart != "" || v.ActiveEnd != "" {
			t.Errorf("%s: %+v", p, v)
		}
	}
}

func TestDueWaitsForTheActivePeriod(t *testing.T) {
	s := open(t, t.TempDir())
	must(t, s.SetClaudeToken("SECRET-claude"))
	now := local(1, 23, 0)
	s.now = func() time.Time { return now }
	nextStart := local(2, 6, 0)

	snap := s.Snapshot()
	shown := snap.Runtime.Claude.NextDueAt
	if !snap.At.Equal(now) {
		t.Fatalf("snapshot time %v, want %v", snap.At, now)
	}
	if s.Due(Claude, now) || shown == nil || !shown.Equal(nextStart) || !s.Due(Claude, nextStart) {
		t.Fatalf("a new login at night must wait for the start: %v", shown)
	}
	now = local(2, 12, 0)
	if !s.Due(Claude, now) || s.Snapshot().Runtime.Claude.NextDueAt != nil {
		t.Fatal("inside the period the provider is due now")
	}
}

func TestChangedHoursKeepAWaitingCheckInWaiting(t *testing.T) {
	now, overdue := local(1, 23, 0), local(1, 21, 0)
	for name, due := range map[string]*time.Time{"never ran": nil, "overdue": &overdue} {
		for change, hours := range map[string][2]string{"cleared": {"", ""}, "widened": {"06:00", "23:59"}} {
			t.Run(name+", "+change, func(t *testing.T) {
				s := open(t, t.TempDir())
				s.now = func() time.Time { return now }
				must(t, s.SetClaudeToken("SECRET-claude"))
				if due != nil {
					_, _, err := s.RecordRun(Run{At: *due, Provider: Claude}, func(_ Settings, rt *Runtime) { rt.NextDueAt = due })
					must(t, err)
				}
				v := s.Settings(Claude)
				v.ActiveStart, v.ActiveEnd = hours[0], hours[1]
				must(t, s.UpdateSettings(Claude, v))
				got := s.Snapshot().Runtime.Claude.NextDueAt
				if s.Due(Claude, now) || got == nil || !got.Equal(local(2, 6, 0)) {
					t.Fatalf("got %v, want %v", got, local(2, 6, 0))
				}
			})
		}
	}
}

func TestChangedHoursOnlyPostponeAPendingCheckIn(t *testing.T) {
	s := open(t, t.TempDir())
	must(t, s.SetClaudeToken("SECRET-claude"))
	s.now = func() time.Time { return local(1, 12, 0) }
	pending := local(1, 21, 0)
	_, _, err := s.RecordRun(Run{At: local(1, 12, 0), Provider: Claude}, func(_ Settings, rt *Runtime) { rt.NextDueAt = &pending })
	must(t, err)

	for _, step := range []struct {
		start, end string
		want       time.Time
	}{
		{"06:00", "20:00", local(2, 6, 0)},
		{"05:00", "23:00", local(2, 6, 0)},
		{"", "", local(2, 6, 0)},
		{"07:00", "20:00", local(2, 7, 0)},
	} {
		v := s.Settings(Claude)
		v.ActiveStart, v.ActiveEnd = step.start, step.end
		must(t, s.UpdateSettings(Claude, v))
		if got := s.Snapshot().Runtime.Claude.NextDueAt; got == nil || !got.Equal(step.want) {
			t.Fatalf("%s to %s: %v, want %v", step.start, step.end, got, step.want)
		}
	}

	v := s.Settings(Claude)
	v.Enabled = false
	must(t, s.UpdateSettings(Claude, v))
	v.Enabled = true
	must(t, s.UpdateSettings(Claude, v))
	if !s.Due(Claude, local(1, 12, 0)) {
		t.Fatal("enabling must still make the provider due now")
	}
}
