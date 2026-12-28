package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/config"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

func TestServerLimits(t *testing.T) {
	s := newServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout != 10*time.Second || s.ReadTimeout != 15*time.Second || s.WriteTimeout != 90*time.Second ||
		s.IdleTimeout != time.Minute || s.MaxHeaderBytes != 64<<10 {
		t.Fatalf("timeouts %v %v %v %v, header bytes %d", s.ReadHeaderTimeout, s.ReadTimeout, s.WriteTimeout, s.IdleTimeout, s.MaxHeaderBytes)
	}
}

// newSignedInApp returns an app whose OpenAI access token has expired and whose backend is a
// fake. The provider is disabled, so only the UI action uses the token.
func newSignedInApp(t *testing.T, dir string, backend http.HandlerFunc) app {
	t.Helper()
	fake := httptest.NewServer(backend)
	t.Cleanup(fake.Close)
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	settings := st.Settings(store.OpenAI)
	settings.Enabled = false
	if err := st.UpdateSettings(store.OpenAI, settings); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-time.Hour)
	if err := st.SetOpenAIAuth(store.OpenAIAuth{AccessToken: "access-1", RefreshToken: "refresh-1", AccessExpiry: &expired}); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	a := newApp(config.Config{DataDir: dir}, st, log)
	a.openai = openai.New(openai.Options{Issuer: fake.URL, APIBase: fake.URL, Store: st, Log: log})
	a.shutdownTimeout = 20 * time.Millisecond
	return a
}

func TestShutdownWaitsForATokenRefresh(t *testing.T) {
	dir := t.TempDir()
	sent, release := make(chan struct{}), make(chan struct{})
	a := newSignedInApp(t, dir, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		close(sent)
		<-release
		_, _ = io.WriteString(w, `{"access_token":"access-2","refresh_token":"refresh-2"}`)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.serve(ctx, listener) }()
	var request sync.WaitGroup
	request.Go(func() {
		resp, err := http.Post("http://"+listener.Addr().String()+"/openai/usage", "application/x-www-form-urlencoded", nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	})
	select {
	case <-sent:
	case <-time.After(10 * time.Second):
		t.Fatal("no token refresh was started")
	}
	cancel()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("the service stopped during a token refresh: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	saved, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if auth, _ := saved.OpenAIAuth(); auth.RefreshToken != "refresh-2" {
		t.Error("the rotated refresh token is not on disk")
	}
	request.Wait()
}
