package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const issuedCode = `{"device_auth_id":"dev-1","user_code":"ABCD-EFGH","interval":"7"}`

// newTestLogin returns a login whose waits move the clock instead of sleeping.
func newTestLogin(t *testing.T, b *backend) (*Login, *store.Store, *[]time.Duration) {
	t.Helper()
	c, st, clk := newTestClient(t, b)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	l := NewLogin(ctx, c)
	waits := &[]time.Duration{}
	l.wait = func(ctx context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		clk.advance(d)
		return ctx.Err()
	}
	return l, st, waits
}

func waitForEnd(t *testing.T, l *Login) LoginStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s := l.Status(); s.State != LoginPending {
			return s
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the login did not end")
	return LoginStatus{}
}

func TestDeviceLogin(t *testing.T) {
	access := jwt(t, map[string]any{"exp": start.Add(time.Hour).Unix()})
	b := newBackend(t, map[string]http.HandlerFunc{
		userCodePath: respond(http.StatusOK, issuedCode),
		devicePollPath: inTurn(
			respond(http.StatusForbidden, ""), respond(http.StatusNotFound, ""),
			respond(http.StatusOK, `{"authorization_code":"code-1","code_challenge":"ch","code_verifier":"ver-1"}`),
		),
		tokenPath: respondJSON(t, tokenReply{IDToken: idToken(t, "acct-9"), AccessToken: access, RefreshToken: "refresh-9"}),
	})
	l, st, waits := newTestLogin(t, b)
	if l.Status().State != LoginIdle {
		t.Fatalf("initial state %+v", l.Status())
	}
	status, err := l.Start()
	if err != nil {
		t.Fatal(err)
	}
	if status.State != LoginPending || status.UserCode != "ABCD-EFGH" || status.VerificationURL != "https://auth.openai.com/codex/device" ||
		!status.ExpiresAt.Equal(start.Add(15*time.Minute)) {
		t.Fatalf("status %+v", status)
	}
	if end := waitForEnd(t, l); end.State != LoginDone {
		t.Fatalf("end %+v", end)
	}
	if want := []time.Duration{7 * time.Second, 7 * time.Second}; !reflect.DeepEqual(*waits, want) {
		t.Errorf("waits %v", *waits)
	}

	if got := b.to("/api/accounts/deviceauth/usercode"); len(got) != 1 || got[0].method != http.MethodPost ||
		!reflect.DeepEqual(got[0].json(t), map[string]any{"client_id": "app_EMoamEEZ73f0CkXaXp7hrann"}) {
		t.Errorf("user code calls %+v", got)
	}
	polls := b.to("/api/accounts/deviceauth/token")
	if len(polls) != 3 || !reflect.DeepEqual(polls[0].json(t), map[string]any{"device_auth_id": "dev-1", "user_code": "ABCD-EFGH"}) {
		t.Errorf("polls %+v", polls)
	}
	exchange := b.to("/oauth/token")[0]
	form, _ := url.ParseQuery(exchange.body)
	want := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {"app_EMoamEEZ73f0CkXaXp7hrann"}, "code": {"code-1"},
		"redirect_uri": {"https://auth.openai.com/deviceauth/callback"}, "code_verifier": {"ver-1"},
	}
	if !reflect.DeepEqual(form, want) || exchange.header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Errorf("exchange %+v", exchange)
	}

	auth, ok := st.OpenAIAuth()
	if !ok || auth.AccountID != "acct-9" || auth.Email != "user@example.com" || auth.PlanType != "plus" ||
		auth.AccessToken != access || auth.RefreshToken != "refresh-9" || !auth.AccessExpiry.Equal(start.Add(time.Hour)) || !auth.SignedInAt.After(start) {
		t.Errorf("stored auth is wrong: ok %v, account %q, expiry %v", ok, auth.AccountID, auth.AccessExpiry)
	}
}

func TestLoginNotEnabled(t *testing.T) {
	b := newBackend(t, map[string]http.HandlerFunc{userCodePath: respond(http.StatusNotFound, "")})
	l, _, _ := newTestLogin(t, b)
	if _, err := l.Start(); !errors.Is(err, ErrDeviceLoginDisabled) {
		t.Fatalf("err %v", err)
	}
	if s := l.Status(); s.State != LoginFailed || !strings.Contains(s.Message, "ChatGPT security settings") {
		t.Fatalf("status %+v", s)
	}
}

func TestLoginFailures(t *testing.T) {
	granted := respond(http.StatusOK, `{"authorization_code":"code-1","code_verifier":"ver-1"}`)
	tests := []struct {
		name           string
		poll, exchange http.HandlerFunc
		want           string
	}{
		{"timeout", respond(http.StatusForbidden, ""), nil, "timed out"},
		{"fatal poll status", respond(http.StatusInternalServerError, "oops"), nil, "HTTP 500: oops"},
		{"exchange refused", granted, respond(http.StatusBadRequest, "bad code-1 ver-1"), "HTTP 400: bad [redacted] [redacted]"},
		{"no account id", granted, respondJSON(t, tokenReply{IDToken: idToken(t, ""), AccessToken: "a", RefreshToken: "r"}), "account id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBackend(t, map[string]http.HandlerFunc{
				userCodePath: respond(http.StatusOK, issuedCode), devicePollPath: tt.poll, tokenPath: tt.exchange,
			})
			l, st, _ := newTestLogin(t, b)
			if _, err := l.Start(); err != nil {
				t.Fatal(err)
			}
			if s := waitForEnd(t, l); s.State != LoginFailed || !strings.Contains(s.Message, tt.want) {
				t.Fatalf("status %+v", s)
			}
			if _, ok := st.OpenAIAuth(); ok {
				t.Fatal("a failed login must not sign in")
			}
		})
	}
}

func TestOneLoginAtATimeAndCancel(t *testing.T) {
	b := newBackend(t, map[string]http.HandlerFunc{
		userCodePath: respond(http.StatusOK, issuedCode), devicePollPath: respond(http.StatusForbidden, ""),
	})
	l, st, _ := newTestLogin(t, b)
	stopped := make(chan struct{})
	l.wait = func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}
	if _, err := l.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(); !errors.Is(err, ErrLoginInProgress) {
		t.Fatalf("second start: %v", err)
	}
	attempt := l.attempt
	l.Cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop the polling")
	}
	if l.finish(attempt, &store.OpenAIAuth{AccessToken: "late"}, nil) {
		t.Fatal("a cancelled login must not finish")
	}
	if _, ok := st.OpenAIAuth(); ok || l.Status().State != LoginIdle {
		t.Fatalf("status %+v, signed in %v", l.Status(), ok)
	}
	l.Cancel()
}

func TestDeviceCodeReplyForms(t *testing.T) {
	b := newBackend(t, map[string]http.HandlerFunc{
		userCodePath: respond(http.StatusOK, `{"device_auth_id":"d","usercode":"ALT","interval":9}`),
	})
	c, _, _ := newTestClient(t, b)
	code, err := c.requestDeviceCode(context.Background())
	if err != nil || code.UserCode != "ALT" || code.Interval != 9*time.Second {
		t.Fatalf("code %+v, err %v", code, err)
	}
	for raw, want := range map[string]time.Duration{`"6"`: 6 * time.Second, `2`: minPollInterval, `"x"`: minPollInterval, ``: minPollInterval} {
		if got := pollInterval(json.RawMessage(raw)); got != want {
			t.Errorf("pollInterval(%s) = %v", raw, got)
		}
	}
}
