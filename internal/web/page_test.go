package web

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	pendingMark = "<body data-pending>"
	disabledRun = "<button disabled>Run now</button>"
	enabledRun  = "<button>Run now</button>"
)

func badge(s store.State) string { return ">" + string(s) + "</span>" }

func TestFreshPage(t *testing.T) {
	page := newFixture(t).get(t, "/")
	wantText(t, page, "agent-poke", "test-host", "server time", "unknown", "No check-ins yet.", `action="/openai/login"`, "claude setup-token")
	if strings.Count(page, badge(store.StateLoginNeeded)) != 2 || strings.Count(page, disabledRun) != 2 || strings.Contains(page, pendingMark) {
		t.Errorf("both providers must wait for a login:\n%s", page)
	}
}

func TestOutcomeStates(t *testing.T) {
	for _, outcome := range []store.Outcome{store.OutcomeOK, store.OutcomeFailed, store.OutcomeLimited} {
		f := newFixture(t)
		f.logIn(t)
		used, reset := 42.4, time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		for _, p := range store.Providers() {
			f.record(t, store.Run{ID: "1", At: time.Now(), Provider: p, Trigger: store.TriggerScheduled, Outcome: outcome, Message: "<b>note</b>"},
				func(rt *store.Runtime) { rt.UsedPercent, rt.WindowResetAt, rt.NextDueAt = &used, &reset, &reset })
		}
		page := f.get(t, "/")
		// Each provider shows its state in its card and in its history row.
		if strings.Count(page, badge(store.State(outcome))) != 4 || strings.Count(page, enabledRun) != 2 || strings.Contains(page, pendingMark) {
			t.Errorf("%s:\n%s", outcome, page)
		}
		wantText(t, page, `value="42"`, "42% used", "2030-01-02T03:04:05Z", "&lt;b&gt;note&lt;/b&gt;", "user@example.com (plus)", "Token set on")
	}
}

func TestDisabledRunningAndDueStates(t *testing.T) {
	f := newFixture(t)
	f.logIn(t)
	v := f.store.Settings(store.Claude)
	v.Enabled = false
	must(t, f.store.UpdateSettings(store.Claude, v))
	page := f.get(t, "/")
	wantText(t, page, badge(store.StateWaiting), badge(store.StateDisabled), "due now", "none while disabled", pendingMark)

	f.runner.busy[store.OpenAI] = true
	page = f.get(t, "/")
	wantText(t, page, badge(stateRunning), disabledRun, enabledRun, pendingMark)
}

func TestRunNow(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want flashKey
	}{
		{nil, flashStarted},
		{checkin.ErrAlreadyRunning, flashAlreadyRunning},
		{checkin.ErrLoginNeeded, flashLoginNeeded},
		{checkin.ErrStopped, flashStopping},
		{errors.New("private detail"), flashFailed},
	} {
		f := newFixture(t)
		f.runner.err = tt.err
		page := f.post(t, "/claude/run", nil)
		wantText(t, page, flashes[tt.want].Text)
		if started := len(f.runner.started) == 1 && f.runner.started[0] == store.Claude; started != (tt.err == nil) {
			t.Errorf("%v: started %v", tt.err, f.runner.started)
		}
		if strings.Contains(page, "private detail") {
			t.Error("an unexpected error reached the page")
		}
	}
}

func TestUnknownFlashIsNotReflected(t *testing.T) {
	if page := newFixture(t).get(t, "/?msg=reflected-text&runs=reflected-text"); strings.Contains(page, "reflected-text") || strings.Contains(page, `class="flash`) {
		t.Fatal("text from the URL reached the page")
	}
}

func TestSaveSettings(t *testing.T) {
	f := newFixture(t)
	page := f.post(t, "/openai/settings", url.Values{
		fieldEnabled: {"on"}, fieldInterval: {" 90 "}, fieldPrompt: {"Hi\r\nthere"}, fieldModel: {" other-model "},
	})
	wantText(t, page, flashes[flashSaved].Text)
	want := store.Settings{Enabled: true, IntervalMinutes: 90, Prompt: "Hi\nthere", Model: "other-model"}
	if got := f.store.Settings(store.OpenAI); got != want {
		t.Fatalf("got %+v", got)
	}
}

func TestInvalidSettingsAreShownWithTheirError(t *testing.T) {
	f := newFixture(t)
	before := f.store.Settings(store.OpenAI)
	for _, tt := range []struct{ interval, prompt, want string }{
		{"abc", "typed prompt", "interval must be 5 to 10080 minutes"},
		{"4", "typed prompt", "interval must be 5 to 10080 minutes"},
		{"60", " ", "prompt is required"},
	} {
		rec := f.do(t, newPost("/openai/settings", url.Values{fieldInterval: {tt.interval}, fieldPrompt: {tt.prompt}, fieldModel: {"m"}}))
		page := rec.Body.String()
		if rec.Code != http.StatusUnprocessableEntity || f.store.Settings(store.OpenAI) != before {
			t.Fatalf("%q: %d", tt.interval, rec.Code)
		}
		wantText(t, page, tt.want, `value="`+tt.interval+`"`, ">"+tt.prompt+"</textarea>", `<details class="settings" open>`)
		if strings.Count(page, `<details class="settings" open>`) != 1 {
			t.Error("the error must be shown on one card only")
		}
	}
}

func TestActiveHoursForm(t *testing.T) {
	f := newFixture(t)
	form := url.Values{
		fieldInterval: {"60"}, fieldPrompt: {"Hi"}, fieldModel: {"m"},
		fieldActiveStart: {"20:00"}, fieldActiveEnd: {"04:00"},
	}
	page := f.post(t, "/openai/settings", form)
	// The template escapes the plus sign of a numeric zone abbreviation such as +03.
	wantText(t, html.UnescapeString(page), flashes[flashSaved].Text, "Active from", "Active until", zoneName(time.Now()),
		`name="active_start" value="20:00"`, `name="active_end" value="04:00"`)
	if got := f.store.Settings(store.OpenAI); got.ActiveStart != "20:00" || got.ActiveEnd != "04:00" {
		t.Fatalf("got %+v", got)
	}

	form.Set(fieldActiveEnd, "")
	rec := f.do(t, newPost("/openai/settings", form))
	if rec.Code != http.StatusUnprocessableEntity || f.store.Settings(store.OpenAI).ActiveEnd != "04:00" {
		t.Fatalf("one-sided hours: %d", rec.Code)
	}
	wantText(t, rec.Body.String(), "set both active hours or neither", `name="active_start" value="20:00"`, `<details class="settings" open>`)
}

func TestDeviceLogin(t *testing.T) {
	f := newFixture(t)
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	f.login.next = openai.LoginStatus{
		State: openai.LoginPending, UserCode: "ABCD-EFGH", VerificationURL: openai.VerificationURL, ExpiresAt: &expires,
	}
	page := f.post(t, "/openai/login", nil)
	wantText(t, page, "ABCD-EFGH", `href="https://auth.openai.com/codex/device" target="_blank" rel="noopener noreferrer"`,
		"2030-01-02T03:04:05Z", "ChatGPT security settings", `action="/openai/login/cancel"`, pendingMark)

	page = f.post(t, "/openai/login/cancel", nil)
	if f.login.cancelled != 1 || strings.Contains(page, "ABCD-EFGH") {
		t.Fatal("the login was not cancelled")
	}
	wantText(t, page, flashes[flashLoginCancelled].Text, `action="/openai/login"`)

	f.login.status = openai.LoginStatus{State: openai.LoginFailed, Message: "the login <timed> out"}
	page = f.get(t, "/")
	wantText(t, page, "Sign-in failed: the login &lt;timed&gt; out", `action="/openai/login"`)
	if strings.Contains(page, pendingMark) {
		t.Fatal("a failed login must end the polling")
	}

	f.login.status = openai.LoginStatus{State: openai.LoginDone}
	f.logIn(t)
	wantText(t, f.get(t, "/"), "user@example.com (plus)", `action="/openai/usage"`, `action="/openai/logout"`)
}

func TestDeviceLoginDoesNotStart(t *testing.T) {
	f := newFixture(t)
	f.login.err = openai.ErrDeviceLoginDisabled
	f.login.next = openai.LoginStatus{State: openai.LoginFailed, Message: openai.ErrDeviceLoginDisabled.Error()}
	wantText(t, f.post(t, "/openai/login", nil), "device code login is not enabled")

	f.login.err = openai.ErrLoginInProgress
	f.login.next = openai.LoginStatus{State: openai.LoginPending}
	wantText(t, f.post(t, "/openai/login", nil), flashes[flashLoginActive].Text, "Requesting a code.")
}

func TestUsageAndSignOut(t *testing.T) {
	f := newFixture(t)
	f.logIn(t)
	wantText(t, f.post(t, "/openai/usage", nil), flashes[flashUsageRead].Text)
	f.usage.err = errors.New("private detail")
	wantText(t, f.post(t, "/openai/usage", nil), flashes[flashUsageFailed].Text)
	f.usage.err = fmt.Errorf("usage: %w", openai.ErrLoginRequired)
	wantText(t, f.post(t, "/openai/usage", nil), flashes[flashLoginNeeded].Text)
	if f.usage.calls != 3 {
		t.Fatalf("%d calls", f.usage.calls)
	}
	wantText(t, f.post(t, "/openai/logout", nil), flashes[flashSignedOut].Text, `action="/openai/login"`)
	if f.store.LoggedIn(store.OpenAI) || !f.store.LoggedIn(store.Claude) {
		t.Fatal("sign out must remove the OpenAI sign-in only")
	}
}

func TestClaudeToken(t *testing.T) {
	f := newFixture(t)
	wantText(t, f.post(t, "/claude/token", url.Values{fieldToken: {tokenMarker + " broken"}}), flashes[flashTokenInvalid].Text)
	if f.store.LoggedIn(store.Claude) {
		t.Fatal("an invalid token was saved")
	}
	wantText(t, f.post(t, "/claude/token", url.Values{fieldToken: {tokenMarker + "-new"}}), flashes[flashTokenSaved].Text, "Token set on")
	if f.store.ClaudeToken() != tokenMarker+"-new" {
		t.Fatal("the token was not saved")
	}
	wantText(t, f.post(t, "/claude/token/remove", nil), flashes[flashTokenRemoved].Text)
	if f.store.LoggedIn(store.Claude) {
		t.Fatal("the token was not removed")
	}
}

func TestHistoryPaging(t *testing.T) {
	f := newFixture(t)
	f.logIn(t)
	for i := range 120 {
		f.record(t, store.Run{
			ID: fmt.Sprint(i), At: time.Now(), Provider: store.OpenAI, Trigger: store.TriggerManual, Outcome: store.OutcomeOK, DurationMS: 1440,
			Output: fmt.Sprintf("<script>answer %d %s-access</script>", i, tokenMarker),
		}, func(*store.Runtime) {})
	}
	for target, want := range map[string]struct {
		rows int
		more string
	}{
		"/": {50, "/?runs=100#history"}, "/?runs=100": {100, "/?runs=150#history"}, "/?runs=150": {120, ""},
		"/?runs=-3": {50, "/?runs=100#history"}, "/?runs=99999999999999999999": {50, "/?runs=100#history"},
	} {
		page := f.get(t, target)
		if rows := strings.Count(page, `<details id="output-`); rows != want.rows {
			t.Errorf("%s: %d rows", target, rows)
		}
		if strings.Contains(page, "Show more") != (want.more != "") || !strings.Contains(page, want.more) {
			t.Errorf("%s: wrong link", target)
		}
	}
	page := f.get(t, "/")
	wantText(t, page, "&lt;script&gt;answer 119 [redacted]&lt;/script&gt;", "1.4 s", "manual")
	if strings.Index(page, "answer 119") > strings.Index(page, "answer 118") {
		t.Error("the newest run must come first")
	}
}
