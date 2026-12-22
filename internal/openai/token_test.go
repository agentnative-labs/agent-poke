package openai

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProactiveRefreshIsSavedBeforeUse(t *testing.T) {
	access := jwt(t, map[string]any{"exp": start.Add(time.Hour).Unix()})
	routes := map[string]http.HandlerFunc{
		tokenPath: respondJSON(t, tokenReply{AccessToken: access, RefreshToken: "refresh-2"}),
	}
	b := newBackend(t, routes)
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 4*time.Minute)
	savedFirst := false
	routes[usagePath] = func(w http.ResponseWriter, r *http.Request) {
		auth, _ := st.OpenAIAuth()
		savedFirst = auth.RefreshToken == "refresh-2" && r.Header.Get("Authorization") == "Bearer "+auth.AccessToken
		respond(http.StatusOK, usageBody)(w, r)
	}
	if _, err := c.RefreshUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !savedFirst {
		t.Fatal("the rotated tokens were not stored before the new access token was used")
	}
	refreshes := b.to("/oauth/token")
	want := map[string]any{
		"grant_type": "refresh_token", "client_id": "app_EMoamEEZ73f0CkXaXp7hrann",
		"refresh_token": "refresh-1", "refresh_reason": "proactive_expiry",
	}
	if len(refreshes) != 1 || !reflect.DeepEqual(refreshes[0].json(t), want) || refreshes[0].header.Get("Content-Type") != "application/json" {
		t.Fatalf("refreshes %+v", refreshes)
	}
	auth, _ := st.OpenAIAuth()
	if auth.IDToken != "id-1" || auth.AccountID != "acct-1" || !auth.AccessExpiry.Equal(start.Add(time.Hour)) {
		t.Fatal("fields the reply did not return must be kept")
	}
}

func TestNoRefreshWhileTheTokenIsFresh(t *testing.T) {
	b := newBackend(t, nil)
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 6*time.Minute)
	if auth, err := c.validAuth(context.Background()); err != nil || auth.AccessToken != "access-1" || len(b.to(tokenPath)) != 0 {
		t.Fatalf("err %v, refreshes %d", err, len(b.to(tokenPath)))
	}
}

func TestConcurrentRefreshesUseTheTokenOnce(t *testing.T) {
	access := jwt(t, map[string]any{"exp": start.Add(time.Hour).Unix()})
	b := newBackend(t, map[string]http.HandlerFunc{tokenPath: respondJSON(t, tokenReply{AccessToken: access, RefreshToken: "refresh-2"})})
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 0)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if auth, err := c.validAuth(context.Background()); err != nil || auth.AccessToken != access {
				t.Errorf("err %v", err)
			}
		})
	}
	wg.Wait()
	if n := len(b.to(tokenPath)); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

func TestFinishRefreshesWaitsForTheRotatedToken(t *testing.T) {
	sent, release := make(chan struct{}), make(chan struct{})
	b := newBackend(t, map[string]http.HandlerFunc{tokenPath: func(w http.ResponseWriter, r *http.Request) {
		close(sent)
		<-release
		respondJSON(t, tokenReply{AccessToken: "access-2", RefreshToken: "refresh-2"})(w, r)
	}})
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 0)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = c.validAuth(ctx) })
	<-sent
	cancel()
	finished := make(chan struct{})
	go func() {
		c.FinishRefreshes()
		close(finished)
	}()
	select {
	case <-finished:
		t.Error("did not wait for the refresh in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-finished
	if auth, _ := st.OpenAIAuth(); auth.RefreshToken != "refresh-2" {
		t.Error("the rotated token was not saved")
	}
	wg.Wait()
	if _, err := c.refresh(context.Background(), "access-2", reasonUnauthorized); !errors.Is(err, errStopping) || len(b.to(tokenPath)) != 1 {
		t.Errorf("a refresh started after the wait: %v", err)
	}
}

func TestCancelledCallerStartsNoRefresh(t *testing.T) {
	b := newBackend(t, nil)
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.validAuth(ctx); !errors.Is(err, context.Canceled) || len(b.to(tokenPath)) != 0 {
		t.Fatalf("err %v, %d refreshes", err, len(b.to(tokenPath)))
	}
}

func TestLoginGone(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"401", http.StatusUnauthorized, ""},
		{"400 invalid_grant", http.StatusBadRequest, `{"error":"invalid_grant"}`},
		{"error string", http.StatusBadRequest, `{"error":"refresh_token_expired"}`},
		{"error.code", http.StatusForbidden, `{"error":{"code":"refresh_token_reused"}}`},
		{"top level code", http.StatusBadRequest, `{"code":"refresh_token_invalidated"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBackend(t, map[string]http.HandlerFunc{tokenPath: respond(tt.status, tt.body)})
			c, st, _ := newTestClient(t, b)
			signIn(t, st, 0)
			if _, err := c.validAuth(context.Background()); !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("err %v", err)
			}
			if _, ok := st.OpenAIAuth(); ok {
				t.Fatal("the sign-in must be cleared")
			}
		})
	}
}

func TestInterruptedRefreshKeepsTheSignIn(t *testing.T) {
	tests := []struct {
		name      string
		interrupt func(*Client, context.CancelFunc)
		kept      bool
	}{
		{"caller cancelled", func(_ *Client, cancel context.CancelFunc) { cancel() }, true},
		{"shutting down", func(c *Client, _ context.CancelFunc) { c.stopping.Store(true) }, true},
		{"live", func(*Client, context.CancelFunc) {}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := map[string]http.HandlerFunc{}
			b := newBackend(t, routes)
			c, st, _ := newTestClient(t, b)
			signIn(t, st, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			routes[tokenPath] = func(w http.ResponseWriter, r *http.Request) {
				tt.interrupt(c, cancel)
				respond(http.StatusBadRequest, `{"error":"invalid_grant"}`)(w, r)
			}
			_, err := c.validAuth(ctx)
			if err == nil || errors.Is(err, ErrLoginRequired) == tt.kept {
				t.Fatalf("err %v", err)
			}
			if _, ok := st.OpenAIAuth(); ok != tt.kept {
				t.Fatalf("sign-in stored: %v, want %v", ok, tt.kept)
			}
		})
	}
}

func TestTransientRefreshFailureKeepsTheTokens(t *testing.T) {
	for _, h := range []http.HandlerFunc{
		respond(http.StatusInternalServerError, "refresh-1 broke"),
		respond(http.StatusBadRequest, `{"error":"temporarily_unavailable"}`),
		respond(http.StatusForbidden, `{"error":"invalid_grant"}`),
		respond(http.StatusOK, "not json"),
	} {
		b := newBackend(t, map[string]http.HandlerFunc{tokenPath: h})
		c, st, _ := newTestClient(t, b)
		signIn(t, st, 0)
		_, err := c.validAuth(context.Background())
		if err == nil || errors.Is(err, ErrLoginRequired) || strings.Contains(err.Error(), "refresh-1") {
			t.Errorf("err %v", err)
		}
		if auth, ok := st.OpenAIAuth(); !ok || auth.RefreshToken != "refresh-1" {
			t.Error("the tokens must be kept")
		}
	}
}

func TestRefreshDoesNotUndoASignOut(t *testing.T) {
	routes := map[string]http.HandlerFunc{}
	b := newBackend(t, routes)
	c, st, _ := newTestClient(t, b)
	signIn(t, st, 0)
	routes[tokenPath] = func(w http.ResponseWriter, r *http.Request) {
		if err := st.ClearOpenAIAuth(); err != nil {
			t.Error(err)
		}
		respondJSON(t, tokenReply{AccessToken: "access-2", RefreshToken: "refresh-2"})(w, r)
	}
	if _, err := c.validAuth(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if _, ok := st.OpenAIAuth(); ok {
		t.Fatal("signed in again")
	}
}

func TestJWTParsing(t *testing.T) {
	claims, err := parseIDToken(idToken(t, "acct"))
	if err != nil || claims.Email != "user@example.com" || claims.Auth.AccountID != "acct" || claims.Auth.PlanType != "plus" {
		t.Fatalf("claims %+v, err %v", claims, err)
	}
	for _, token := range []string{"", "a.b", "a.%%%.c", "a.bm90IGpzb24.c"} {
		if _, err := parseIDToken(token); err == nil {
			t.Errorf("no error for %q", token)
		}
		if tokenExpiry(token) != nil {
			t.Errorf("expiry for %q", token)
		}
	}
	if tokenExpiry(jwt(t, map[string]any{"exp": 1e18})) != nil {
		t.Error("an absurd expiry must be unknown")
	}
}
