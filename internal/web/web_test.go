package web

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const tokenMarker = "FAKESECRET"

type fakeRunner struct {
	err     error
	busy    map[store.Provider]bool
	started []store.Provider
}

func (r *fakeRunner) Running(p store.Provider) bool { return r.busy[p] }

func (r *fakeRunner) Start(p store.Provider, trigger store.Trigger) error {
	if trigger != store.TriggerManual {
		panic("wrong trigger")
	}
	if r.err == nil {
		r.started = append(r.started, p)
	}
	return r.err
}

type fakeLogin struct {
	status    openai.LoginStatus
	next      openai.LoginStatus
	err       error
	cancelled int
}

func (l *fakeLogin) Start() (openai.LoginStatus, error) {
	l.status = l.next
	return l.status, l.err
}

func (l *fakeLogin) Status() openai.LoginStatus { return l.status }

func (l *fakeLogin) Cancel() {
	l.cancelled++
	l.status = openai.LoginStatus{State: openai.LoginIdle}
}

type fakeUsage struct {
	err   error
	calls int
}

func (u *fakeUsage) RefreshUsage(context.Context) (checkin.Window, error) {
	u.calls++
	return checkin.Window{}, u.err
}

type fixture struct {
	handler http.Handler
	store   *store.Store
	runner  *fakeRunner
	login   *fakeLogin
	usage   *fakeUsage
	log     *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// No active hours, so that "due now" does not depend on the wall clock.
	for _, p := range store.Providers() {
		s := st.Settings(p)
		s.ActiveStart, s.ActiveEnd = "", ""
		must(t, st.UpdateSettings(p, s))
	}
	f := &fixture{
		store: st, runner: &fakeRunner{busy: map[store.Provider]bool{}}, usage: &fakeUsage{}, log: &bytes.Buffer{},
		login: &fakeLogin{status: openai.LoginStatus{State: openai.LoginIdle}},
	}
	f.handler = NewHandler(Options{
		Store: st, Runner: f.runner, Login: f.login, Usage: f.usage,
		Log: slog.New(slog.NewTextHandler(f.log, nil)), Hostname: "test-host",
	})
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) logIn(t *testing.T) {
	t.Helper()
	must(t, f.store.SetOpenAIAuth(store.OpenAIAuth{
		IDToken: tokenMarker + "-id", AccessToken: tokenMarker + "-access", RefreshToken: tokenMarker + "-refresh",
		AccountID: "acct", Email: "user@example.com", PlanType: "plus", SignedInAt: time.Now(),
	}))
	must(t, f.store.SetClaudeToken(tokenMarker+"-claude"))
}

func (f *fixture) record(t *testing.T, run store.Run, update func(*store.Runtime)) {
	t.Helper()
	_, _, err := f.store.RecordRun(run, func(_ store.Settings, rt *store.Runtime) { update(rt) })
	must(t, err)
}

// do serves one request and checks what holds for every response.
func (f *fixture) do(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	for name, want := range map[string]string{
		"Cache-Control": "no-store", "X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s %s: %s is %q", r.Method, r.URL, name, got)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("%s %s: policy %q", r.Method, r.URL, csp)
	}
	if strings.Contains(rec.Body.String()+rec.Header().Get("Location")+f.log.String(), tokenMarker) {
		t.Errorf("%s %s leaked a token", r.Method, r.URL)
	}
	return rec
}

func (f *fixture) get(t *testing.T, target string) string {
	t.Helper()
	rec := f.do(t, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", target, rec.Code)
	}
	return rec.Body.String()
}

func newPost(path string, form url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// post expects a redirect and returns the page it leads to.
func (f *fixture) post(t *testing.T, path string, form url.Values) string {
	t.Helper()
	rec := f.do(t, newPost(path, form))
	target := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || (target != "/" && !strings.HasPrefix(target, "/?msg=")) {
		t.Fatalf("POST %s: %d to %q", path, rec.Code, target)
	}
	return f.get(t, target)
}

func wantText(t *testing.T, page string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(page, part) {
			t.Errorf("the page lacks %q:\n%s", part, page)
		}
	}
}

func TestHealthz(t *testing.T) {
	if body := newFixture(t).get(t, HealthPath); body != "ok" {
		t.Fatalf("body %q", body)
	}
}

func TestStaticFiles(t *testing.T) {
	f := newFixture(t)
	for path, want := range map[string]string{cssPath: "text/css; charset=utf-8", scriptPath: "text/javascript; charset=utf-8"} {
		rec := f.do(t, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != want || rec.Body.Len() == 0 {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestCrossOriginPostIsRejected(t *testing.T) {
	f := newFixture(t)
	for name, value := range map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"} {
		r := newPost("/openai/run", nil)
		r.Header.Del("Sec-Fetch-Site")
		r.Header.Set(name, value)
		if rec := f.do(t, r); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if len(f.runner.started) != 0 {
		t.Fatal("a cross-origin request started a check-in")
	}
}

func TestOversizedBodyIsRejected(t *testing.T) {
	f := newFixture(t)
	big := url.Values{fieldToken: {strings.Repeat("x", maxBodyBytes)}}
	for _, path := range []string{"/claude/token", "/openai/settings", "/openai/run"} {
		if rec := f.do(t, newPost(path, big)); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if f.store.ClaudeToken() != "" || len(f.runner.started) != 0 {
		t.Fatal("an oversized request was carried out")
	}
}

func TestStateChangesNeedPost(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/openai/run", "/claude/settings", "/openai/logout", "/claude/token/remove"} {
		if rec := f.do(t, httptest.NewRequest(http.MethodGet, path, nil)); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", path, rec.Code)
		}
	}
	if rec := f.do(t, newPost("/other/run", nil)); rec.Code != http.StatusNotFound {
		t.Errorf("unknown provider: %d", rec.Code)
	}
}
