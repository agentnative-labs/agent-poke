package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const okStream = "event: response.created\ndata: {\"type\":\"response.created\",\"delta\":{}}\n\n" +
	"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n" +
	"data: {\"type\":\"response.output_text.delta\",\"delta\":\"lo\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{}}\n\n"

var (
	reset     = start.Add(3 * time.Hour)
	usageBody = fmt.Sprintf(`{"rate_limit":{
		"primary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_after_seconds":1,"reset_at":%d},
		"secondary_window":{"used_percent":7,"limit_window_seconds":18000,"reset_after_seconds":1,"reset_at":%d}}}`,
		start.Add(48*time.Hour).Unix(), reset.Unix())
	settings = store.Settings{Prompt: "Hey!", Model: "gpt-test"}
)

type limitWindow struct {
	used    string
	minutes int
	reset   time.Time
}

var weeklyWindow = limitWindow{"80", 10080, start.Add(48 * time.Hour)}

func setWindow(h http.Header, group string, w limitWindow) {
	h.Set(group+"-used-percent", w.used)
	h.Set(group+"-window-minutes", fmt.Sprint(w.minutes))
	h.Set(group+"-reset-at", fmt.Sprint(w.reset.Unix()))
}

// stream answers with the events and the 5-hour window in the secondary headers.
func stream(events string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setWindow(w.Header(), "x-codex-primary", weeklyWindow)
		setWindow(w.Header(), "x-codex-secondary", limitWindow{"12.5", 300, reset})
		respond(http.StatusOK, events)(w, r)
	}
}

func checkIn(t *testing.T, routes map[string]http.HandlerFunc) (checkin.Result, *backend, *store.Store) {
	t.Helper()
	b := newBackend(t, routes)
	c, st, _ := newTestClient(t, b)
	signIn(t, st, time.Hour)
	return c.CheckIn(context.Background(), settings), b, st
}

func wantWindow(t *testing.T, w checkin.Window, used float64, at time.Time) {
	t.Helper()
	if w.UsedPercent == nil || *w.UsedPercent != used || w.ResetAt == nil || !w.ResetAt.Equal(at) {
		t.Errorf("window used %v, reset %v", w.UsedPercent, w.ResetAt)
	}
}

func TestCheckInSuccess(t *testing.T) {
	res, b, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: stream(okStream)})
	if res.Outcome != store.OutcomeOK || res.Output != "Hello" {
		t.Fatalf("result %+v", res)
	}
	wantWindow(t, res.Window, 12.5, reset)
	if len(b.calls) != 1 {
		t.Fatalf("calls %+v", b.calls)
	}
	got := b.to("/codex/responses")[0]
	for name, want := range map[string]string{
		"Authorization": "Bearer access-1", "chatgpt-account-id": "acct-1", "originator": "agent-poke",
		"User-Agent":  "agent-poke/1.2.3 (" + runtime.GOOS + "; " + runtime.GOARCH + ")",
		"OpenAI-Beta": "responses=experimental", "Accept": "text/event-stream", "Content-Type": "application/json",
	} {
		if v := got.header.Get(name); v != want {
			t.Errorf("header %s = %q", name, v)
		}
	}
	if id := got.header.Get("session-id"); !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Errorf("session id %q", id)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"model":"gpt-test","instructions":"You are a helpful assistant. Reply briefly.",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Hey!"}]}],"tool_choice":"auto",
		"parallel_tool_calls":false,"reasoning":null,"store":false,"stream":true,"include":[]}`), &want); err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || !reflect.DeepEqual(got.json(t), want) {
		t.Errorf("%s body %s", got.method, got.body)
	}
}

func TestCheckInStreamFailures(t *testing.T) {
	delta := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}\n"
	tests := []struct{ name, events, message, output string }{
		{"failed", delta + `data: {"type":"response.failed","response":{"error":{"code":"x","message":"model broke"}}}` + "\n", "model broke", "Hi"},
		{"incomplete", `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}` + "\n", "max_output_tokens", ""},
		{"error event", `data: {"type":"error","message":"bad thing"}` + "\n", "bad thing", ""},
		{"cut off", delta, "before the response was completed", "Hi"},
		{"empty answer", `data: {"type":"response.completed"}`, "empty answer", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, _, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: stream(tt.events)})
			if res.Outcome != store.OutcomeFailed || !strings.Contains(res.Message, tt.message) || res.Output != tt.output {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

func TestCheckInRefreshesOnceAfter401(t *testing.T) {
	access := jwt(t, map[string]any{"exp": start.Add(time.Hour).Unix()})
	routes := map[string]http.HandlerFunc{
		responsesPath: inTurn(respond(http.StatusUnauthorized, ""), stream(okStream)),
		tokenPath:     respondJSON(t, tokenReply{AccessToken: access}),
	}
	res, b, st := checkIn(t, routes)
	if res.Outcome != store.OutcomeOK {
		t.Fatalf("result %+v", res)
	}
	if got := b.to(tokenPath)[0].json(t)["refresh_reason"]; got != "unauthorized_recovery" {
		t.Errorf("reason %v", got)
	}
	if calls := b.to(responsesPath); len(calls) != 2 || calls[1].header.Get("Authorization") != "Bearer "+access || calls[0].body != calls[1].body {
		t.Errorf("%d calls", len(calls))
	}
	if auth, _ := st.OpenAIAuth(); auth.AccessToken != access || auth.RefreshToken != "refresh-1" {
		t.Error("the new access token was not stored next to the old refresh token")
	}

	routes[responsesPath] = respond(http.StatusUnauthorized, "")
	res, b, _ = checkIn(t, routes)
	if res.Outcome != store.OutcomeFailed || len(b.to(responsesPath)) != 2 || len(b.to(tokenPath)) != 1 {
		t.Errorf("a second 401 must end the run: %+v", res)
	}
}

func TestCheckInUsageLimit(t *testing.T) {
	at := start.Add(50 * time.Hour)
	res, _, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: func(w http.ResponseWriter, r *http.Request) {
		setWindow(w.Header(), "x-codex-primary", limitWindow{"100", 300, reset})
		respond(http.StatusTooManyRequests, fmt.Sprintf(
			`{"error":{"type":"usage_limit_reached","plan_type":"plus","resets_at":%d,"limit_window_minutes":10080}}`, at.Unix()))(w, r)
	}})
	if res.Outcome != store.OutcomeLimited || !strings.Contains(res.Message, "plus") {
		t.Fatalf("result %+v", res)
	}
	wantWindow(t, res.Window, 100, reset)
	if res.LimitResetAt == nil || !res.LimitResetAt.Equal(at) || !strings.Contains(res.Message, "resets at "+at.Local().Format(time.RFC3339)) {
		t.Errorf("limit reset %v, message %q", res.LimitResetAt, res.Message)
	}
}

func TestCheckInHTTPFailures(t *testing.T) {
	html := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		respond(http.StatusForbidden, "<html>Just a moment...</html>")(w, r)
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		message string
	}{
		{"cloudflare page", html, "Cloudflare"},
		{"other 429", respond(http.StatusTooManyRequests, `{"error":{"type":"rate_limit"}}`), "HTTP 429"},
		{"server error echoing the token", respond(http.StatusBadGateway, "access-1 "+strings.Repeat("x", 5000)), "HTTP 502"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, b, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: tt.handler})
			if res.Outcome != store.OutcomeFailed || !strings.Contains(res.Message, tt.message) {
				t.Fatalf("result %+v", res)
			}
			if strings.Contains(res.Output, "access-1") || len(res.Output) > maxErrorBody+len("HTTP 502\n") || len(b.calls) != 1 {
				t.Errorf("output of %d bytes, %d calls", len(res.Output), len(b.calls))
			}
		})
	}
}

func TestCheckInTimeout(t *testing.T) {
	b := newBackend(t, map[string]http.HandlerFunc{responsesPath: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}})
	c, st, _ := newTestClient(t, b)
	signIn(t, st, time.Hour)
	c.checkInTimeout = 50 * time.Millisecond
	if res := c.CheckIn(context.Background(), settings); res.Outcome != store.OutcomeFailed || !strings.Contains(res.Message, "within 50ms") {
		t.Fatalf("result %+v", res)
	}
}

func TestSignedOutCheckInSendsNothing(t *testing.T) {
	b := newBackend(t, nil)
	c, _, _ := newTestClient(t, b)
	res := c.CheckIn(context.Background(), settings)
	if res.Outcome != store.OutcomeFailed || res.Message != ErrLoginRequired.Error() || len(b.calls) != 0 {
		t.Fatalf("result %+v", res)
	}
}

func TestRedirectToAnotherHostIsRefused(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	res, _, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}})
	if res.Outcome != store.OutcomeFailed || reached || !strings.Contains(res.Message, "another host") {
		t.Fatalf("reached %v, result %+v", reached, res)
	}
}

func TestUsageEndpointFallback(t *testing.T) {
	onlyWeekly := func(w http.ResponseWriter, r *http.Request) {
		setWindow(w.Header(), "x-codex-primary", weeklyWindow)
		respond(http.StatusOK, okStream)(w, r)
	}
	res, b, _ := checkIn(t, map[string]http.HandlerFunc{responsesPath: onlyWeekly, usagePath: respond(http.StatusOK, usageBody)})
	if res.Outcome != store.OutcomeOK {
		t.Fatalf("result %+v", res)
	}
	wantWindow(t, res.Window, 7, reset)
	got := b.to("/wham/usage")
	if len(got) != 1 || got[0].method != http.MethodGet || got[0].header.Get("Authorization") != "Bearer access-1" ||
		got[0].header.Get("chatgpt-account-id") != "acct-1" || !strings.HasPrefix(got[0].header.Get("User-Agent"), "agent-poke/1.2.3 ") {
		t.Fatalf("usage calls %+v", got)
	}

	res, _, _ = checkIn(t, map[string]http.HandlerFunc{responsesPath: onlyWeekly, usagePath: respond(http.StatusInternalServerError, "")})
	if res.Outcome != store.OutcomeOK || res.Window != (checkin.Window{}) {
		t.Fatalf("a failed usage request must not fail the run: %+v", res)
	}
}

func TestUsageReplyIsBounded(t *testing.T) {
	padded := strings.Replace(usageBody, "{", `{"padding":"`+strings.Repeat("x", maxReplyBytes)+`",`, 1)
	b := newBackend(t, map[string]http.HandlerFunc{usagePath: respond(http.StatusOK, padded)})
	c, st, _ := newTestClient(t, b)
	signIn(t, st, time.Hour)
	if _, err := c.RefreshUsage(context.Background()); err == nil || !strings.Contains(err.Error(), "unreadable usage reply") {
		t.Fatalf("err %v", err)
	}
}

func TestRefreshUsageSavesTheWindow(t *testing.T) {
	b := newBackend(t, map[string]http.HandlerFunc{usagePath: respond(http.StatusOK, usageBody)})
	c, st, _ := newTestClient(t, b)
	signIn(t, st, time.Hour)
	w, err := c.RefreshUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantWindow(t, w, 7, reset)
	rt := st.Snapshot().Runtime.OpenAI
	wantWindow(t, checkin.Window{UsedPercent: rt.UsedPercent, ResetAt: rt.WindowResetAt}, 7, reset)
	if len(b.to(responsesPath)) != 0 {
		t.Fatal("refreshing the usage must not send a model request")
	}
}
