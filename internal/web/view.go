package web

import (
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	queryFlash = "msg"
	queryRuns  = "runs"

	runsPerPage = 50

	stateRunning store.State = "running"

	clockLayout = "2006-01-02 15:04 MST"

	// unnamedZone is what time.Local calls itself when TZ is not set.
	unnamedZone = "Local"
	abbrLayout  = "MST"
)

var providerNames = store.PerProvider[string]{OpenAI: "OpenAI", Claude: "Claude"}

var templateFuncs = template.FuncMap{
	"name":     func(p store.Provider) string { return *providerNames.For(p) },
	"clock":    func(t time.Time) string { return t.Local().Format(clockLayout) },
	"machine":  func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"percent":  func(v *float64) string { return strconv.FormatFloat(*v, 'f', 0, 64) },
	"duration": func(ms int64) string { return fmt.Sprintf("%.1f s", (time.Duration(ms) * time.Millisecond).Seconds()) },
	"class":    func(s string) string { return strings.ReplaceAll(s, " ", "-") },
}

// viewRequest is what one request changes about the page.
type viewRequest struct {
	flash flash
	// runs is the unchecked number of history rows from the URL.
	runs string
	// rejected holds submitted settings that did not validate.
	rejected map[store.Provider]settingsForm
}

type pageView struct {
	Hostname string
	Now      time.Time
	Flash    flash
	// Pending asks the page to poll: a run or a login is in progress or about to start.
	Pending bool
	Cards   []cardView
	OpenAI  openAIView
	Claude  store.ClaudeStatus
	History historyView
}

type cardView struct {
	Provider    store.Provider
	State       store.State
	Runtime     store.Runtime
	Enabled     bool
	LoginNeeded bool
	Running     bool
	Due         bool
	Form        settingsForm
	// Zone names the time zone of the active hours.
	Zone string
}

// settingsForm holds the values as typed.
type settingsForm struct {
	Enabled, FollowReset    bool
	Interval, Prompt, Model string
	ActiveStart, ActiveEnd  string
	Error                   string
}

type openAIView struct {
	Account store.OpenAIStatus
	// Pending has no code while the code is still being requested.
	Pending bool
	Login   openai.LoginStatus
	// Failure is why the last login failed.
	Failure string
}

type historyView struct {
	Runs []store.Run
	// More is the row count the "show more" link asks for, or 0 when all rows are shown.
	More int
}

func (h *handler) view(req viewRequest) pageView {
	now := time.Now()
	// Runs and logins save their result before they end, so the snapshot has to be taken last.
	running := map[store.Provider]bool{}
	for _, p := range store.Providers() {
		running[p] = h.Runner.Running(p)
	}
	login := h.Login.Status()
	snap := h.Store.Snapshot()

	v := pageView{
		Hostname: h.Hostname, Now: now, Flash: req.flash,
		OpenAI: newOpenAIView(snap.OpenAI, login), Claude: snap.Claude, History: newHistoryView(snap.History, req.runs),
	}
	v.Pending = v.OpenAI.Pending
	loggedIn := store.PerProvider[bool]{OpenAI: snap.OpenAI.SignedIn, Claude: snap.Claude.TokenSet}
	for _, p := range store.Providers() {
		settings := *snap.Settings.For(p)
		card := cardView{
			Provider: p, State: *snap.States.For(p), Runtime: *snap.Runtime.For(p), Enabled: settings.Enabled,
			LoginNeeded: !*loggedIn.For(p), Running: running[p], Due: h.Store.Due(p, snap.At), Form: newSettingsForm(settings),
			Zone: zoneName(now),
		}
		if card.Running {
			card.State = stateRunning
		}
		if form, ok := req.rejected[p]; ok {
			card.Form = form
		}
		v.Pending = v.Pending || card.Running || card.Due
		v.Cards = append(v.Cards, card)
	}
	return v
}

func newSettingsForm(s store.Settings) settingsForm {
	return settingsForm{
		Enabled: s.Enabled, FollowReset: s.FollowReset, Interval: strconv.Itoa(s.IntervalMinutes), Prompt: s.Prompt, Model: s.Model,
		ActiveStart: s.ActiveStart, ActiveEnd: s.ActiveEnd,
	}
}

func zoneName(now time.Time) string {
	if name := time.Local.String(); name != unnamedZone {
		return name
	}
	return now.Local().Format(abbrLayout)
}

func newOpenAIView(account store.OpenAIStatus, login openai.LoginStatus) openAIView {
	v := openAIView{Account: account, Login: login, Pending: login.State == openai.LoginPending}
	if login.State == openai.LoginFailed {
		v.Failure = login.Message
	}
	return v
}

func newHistoryView(runs []store.Run, requested string) historyView {
	count, err := strconv.Atoi(requested)
	if err != nil || count < runsPerPage {
		count = runsPerPage
	}
	if count >= len(runs) {
		return historyView{Runs: runs}
	}
	return historyView{Runs: runs[:count], More: count + runsPerPage}
}
