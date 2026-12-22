package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var at = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sampleAuth() OpenAIAuth {
	expiry := at.Add(time.Hour)
	return OpenAIAuth{
		IDToken: "SECRET-id", AccessToken: "SECRET-access", RefreshToken: "SECRET-refresh",
		AccountID: "acct", Email: "user@example.com", PlanType: "plus", AccessExpiry: &expiry, SignedInAt: at,
	}
}

func TestDefaults(t *testing.T) {
	snap := open(t, t.TempDir()).Snapshot()
	want := Settings{Enabled: true, IntervalMinutes: 60, FollowReset: true, Prompt: "Hey!", ActiveStart: "06:00", ActiveEnd: "22:00"}
	if snap.Settings.Claude != want {
		t.Errorf("claude: %+v", snap.Settings.Claude)
	}
	want.Model, want.ActiveStart, want.ActiveEnd = "gpt-6-luna", "07:30", "23:00"
	if snap.Settings.OpenAI != want {
		t.Errorf("openai: %+v", snap.Settings.OpenAI)
	}
	if snap.OpenAI.SignedIn || snap.Claude.TokenSet || len(snap.History) != 0 {
		t.Errorf("unexpected state: %+v", snap)
	}
}

func TestMissingFieldsKeepDefaults(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, fileName), []byte(`{"settings":{"openai":{"enabled":false}}}`), 0o600))
	got := open(t, dir).Settings(OpenAI)
	if got.Enabled || got.IntervalMinutes != 60 || got.Model != "gpt-6-luna" {
		t.Fatalf("got %+v", got)
	}
}

func TestRoundTripAndFileMode(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	must(t, s.UpdateSettings(Claude, Settings{IntervalMinutes: 5, Prompt: "Hi", Model: "haiku"}))
	must(t, s.SetOpenAIAuth(sampleAuth()))
	must(t, s.SetClaudeToken("  SECRET-claude\n"))
	used, reset := 12.5, at.Add(time.Hour)
	must(t, s.SetUsage(OpenAI, &used, &reset))
	_, _, err := s.RecordRun(Run{ID: "1", At: at, Provider: Claude, Outcome: OutcomeOK}, func(_ Settings, rt *Runtime) { rt.NextDueAt = &reset })
	must(t, err)

	fi, err := os.Stat(filepath.Join(dir, fileName))
	must(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("temp files left: %v", entries)
	}

	again := open(t, dir)
	before, _ := json.Marshal(s.Snapshot())
	after, _ := json.Marshal(again.Snapshot())
	if string(before) != string(after) {
		t.Errorf("snapshot changed:\n%s\n%s", before, after)
	}
	if auth, ok := again.OpenAIAuth(); !ok || !reflect.DeepEqual(auth, sampleAuth()) {
		t.Errorf("auth %+v", auth)
	}
	if again.ClaudeToken() != "SECRET-claude" {
		t.Error("claude token did not survive")
	}
}

func TestOpenRemovesStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	// The loose mode shows that the replacement does not inherit it.
	for _, name := range []string{fileName, "state-1.tmp", "state-abc.tmp", "state-1.tmp.bak", "other.tmp"} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o644))
	}
	must(t, os.Mkdir(filepath.Join(dir, "state-dir.tmp"), 0o700))
	s := open(t, dir)
	must(t, s.SetClaudeToken("SECRET-claude"))
	entries, err := os.ReadDir(dir)
	must(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"other.tmp", "state-1.tmp.bak", "state-dir.tmp", fileName}; !reflect.DeepEqual(names, want) {
		t.Errorf("files %q, want %q", names, want)
	}
	fi, err := os.Stat(filepath.Join(dir, fileName))
	must(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestSnapshotHasNoTokenValues(t *testing.T) {
	s := open(t, t.TempDir())
	must(t, s.SetOpenAIAuth(sampleAuth()))
	must(t, s.SetClaudeToken("SECRET-claude"))
	snap := s.Snapshot()
	data, _ := json.Marshal(snap)
	if strings.Contains(string(data), "SECRET") || !snap.OpenAI.SignedIn || !snap.Claude.TokenSet {
		t.Fatalf("snapshot: %s", data)
	}
}

func TestHistoryIsCappedNewestFirst(t *testing.T) {
	s := open(t, t.TempDir())
	for i := range maxHistory + 5 {
		_, _, err := s.RecordRun(Run{ID: fmt.Sprint(i), At: at, Provider: OpenAI}, func(Settings, *Runtime) {})
		must(t, err)
	}
	h := s.History()
	if len(h) != maxHistory || h[0].ID != "204" || h[maxHistory-1].ID != "5" {
		t.Fatalf("len %d, first %s, last %s", len(h), h[0].ID, h[len(h)-1].ID)
	}
}

func TestRecordRunRedactsAndCaps(t *testing.T) {
	s := open(t, t.TempDir())
	must(t, s.SetOpenAIAuth(sampleAuth()))
	run, rt, err := s.RecordRun(Run{
		ID: "1", At: at, Provider: OpenAI, Outcome: OutcomeFailed,
		Message: "bad SECRET-access", Output: strings.Repeat("ş", maxOutputBytes) + "SECRET-refresh",
	}, func(Settings, *Runtime) {})
	must(t, err)
	if run.Message != "bad [redacted]" || rt.LastMessage != run.Message || len(run.Output) != maxOutputBytes {
		t.Fatalf("message %q, output %d bytes", run.Message, len(run.Output))
	}
}

func TestCorruptFileIsAnErrorAndUntouched(t *testing.T) {
	for _, content := range []string{"", "{not json", `{"settings":{"openai":{"interval_minutes":0}}}`} {
		dir := t.TempDir()
		path := filepath.Join(dir, fileName)
		must(t, os.WriteFile(path, []byte(content), 0o600))
		if _, err := Open(dir); err == nil {
			t.Errorf("no error for %q", content)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Errorf("file was changed to %q", got)
		}
	}
}

func TestUpdateSettingsValidates(t *testing.T) {
	s := open(t, t.TempDir())
	base := s.Settings(OpenAI)
	for name, change := range map[string]func(*Settings){
		"interval too short": func(v *Settings) { v.IntervalMinutes = 4 },
		"interval too long":  func(v *Settings) { v.IntervalMinutes = MaxIntervalMinutes + 1 },
		"empty prompt":       func(v *Settings) { v.Prompt = " " },
		"prompt as option":   func(v *Settings) { v.Prompt = "--help" },
		"no openai model":    func(v *Settings) { v.Model = "" },
	} {
		v := base
		change(&v)
		if err := s.UpdateSettings(OpenAI, v); !errors.Is(err, ErrInvalidSettings) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.UpdateSettings("other", base); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("unknown provider: %v", err)
	}
}

func TestDueAndEnabling(t *testing.T) {
	s := alwaysActive(t, open(t, t.TempDir()))
	must(t, s.SetOpenAIAuth(sampleAuth()))
	if !s.Due(OpenAI, at) {
		t.Fatal("a provider that never ran must be due")
	}
	next := at.Add(time.Minute)
	_, _, err := s.RecordRun(Run{At: at, Provider: OpenAI}, func(_ Settings, rt *Runtime) { rt.NextDueAt = &next })
	must(t, err)
	if s.Due(OpenAI, at) || !s.Due(OpenAI, next) {
		t.Fatal("due must follow next_due_at")
	}

	v := s.Settings(OpenAI)
	v.IntervalMinutes = 30
	must(t, s.UpdateSettings(OpenAI, v))
	if s.Due(OpenAI, at) {
		t.Fatal("changing the interval must not reschedule")
	}
	v.Enabled = false
	must(t, s.UpdateSettings(OpenAI, v))
	if s.Due(OpenAI, next) {
		t.Fatal("a disabled provider is never due")
	}
	v.Enabled = true
	must(t, s.UpdateSettings(OpenAI, v))
	if !s.Due(OpenAI, at) {
		t.Fatal("enabling must make the provider due now")
	}
}

func TestCredentialsDecideWhetherAProviderIsDue(t *testing.T) {
	s := alwaysActive(t, open(t, t.TempDir()))
	logins := map[Provider]struct{ in, out func() error }{
		OpenAI: {func() error { return s.SetOpenAIAuth(sampleAuth()) }, s.ClearOpenAIAuth},
		Claude: {func() error { return s.SetClaudeToken("SECRET-claude") }, s.ClearClaudeToken},
	}
	expect := func(step string, p Provider, due bool, want State) {
		t.Helper()
		snap := s.Snapshot()
		if s.Due(p, at) != due || *snap.States.For(p) != want {
			t.Fatalf("%s %s: due %v, state %q", p, step, s.Due(p, at), *snap.States.For(p))
		}
	}
	for _, p := range Providers() {
		expect("fresh", p, false, StateLoginNeeded)
		must(t, logins[p].in())
		expect("logged in", p, true, StateWaiting)
		later := at.Add(time.Hour)
		_, _, err := s.RecordRun(Run{At: at, Provider: p, Outcome: OutcomeFailed}, func(_ Settings, rt *Runtime) { rt.NextDueAt = &later })
		must(t, err)
		expect("after a run", p, false, StateFailed)
		must(t, logins[p].in())
		expect("new login", p, true, StateFailed)
		must(t, logins[p].out())
		expect("logged out", p, false, StateLoginNeeded)
		v := s.Settings(p)
		v.Enabled = false
		must(t, s.UpdateSettings(p, v))
		expect("disabled", p, false, StateDisabled)
	}
}

func TestReplaceOpenAIAuthOnlyReplacesTheSameSignIn(t *testing.T) {
	s := open(t, t.TempDir())
	must(t, s.SetOpenAIAuth(sampleAuth()))
	next := sampleAuth()
	next.RefreshToken = "SECRET-refresh-2"
	if ok, err := s.ReplaceOpenAIAuth("other", &next); ok || err != nil {
		t.Fatalf("replaced a different sign-in: %v %v", ok, err)
	}
	if ok, err := s.ReplaceOpenAIAuth("SECRET-refresh", &next); !ok || err != nil {
		t.Fatalf("not replaced: %v %v", ok, err)
	}
	must(t, s.ClearOpenAIAuth())
	if ok, _ := s.ReplaceOpenAIAuth("SECRET-refresh-2", &next); ok {
		t.Fatal("a refresh must not undo a sign-out")
	}
}

func TestFailedWriteKeepsOnlyWhatMustNotBeLost(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	must(t, os.Mkdir(dir, 0o700))
	s := alwaysActive(t, open(t, dir))
	must(t, s.SetClaudeToken("SECRET-claude"))
	must(t, os.RemoveAll(dir))

	if err := s.SetClaudeToken("SECRET-other"); err == nil || s.ClaudeToken() != "SECRET-claude" {
		t.Fatalf("a setting that was not saved must not apply: %v", err)
	}
	next := at.Add(time.Hour)
	_, _, err := s.RecordRun(Run{At: at, Provider: Claude}, func(_ Settings, rt *Runtime) { rt.NextDueAt = &next })
	if err == nil || s.Due(Claude, at) {
		t.Fatalf("the due time must survive a failed write: %v", err)
	}
}
