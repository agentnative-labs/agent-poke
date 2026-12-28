package checkin_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/claude"
	"github.com/agentnative-labs/agent-poke/internal/notify"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

type countingNotifier struct{ sent int }

func (n *countingNotifier) Notify(context.Context, notify.Failure) bool {
	n.sent++
	return true
}

// TestLoginLifecycle covers a provider before its first login and after its login is rejected.
func TestLoginLifecycle(t *testing.T) {
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer rejecting.Close()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'Not logged in' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The due checks below must not depend on the wall clock.
	for _, p := range store.Providers() {
		s := st.Settings(p)
		s.ActiveStart, s.ActiveEnd = "", ""
		if err := st.UpdateSettings(p, s); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.DiscardHandler)
	notifier := &countingNotifier{}
	runner := checkin.NewRunner(t.Context(), checkin.Options{
		Store: st, Log: log, Notifier: notifier,
		Checkers: store.PerProvider[checkin.Checker]{
			OpenAI: openai.New(openai.Options{Issuer: rejecting.URL, APIBase: rejecting.URL, Store: st, Log: log}),
			Claude: claude.New(claude.Options{Bin: bin, DataDir: dir, Token: st.ClaudeToken}),
		},
	})
	for _, p := range store.Providers() {
		if err := runner.Start(p, store.TriggerManual); !errors.Is(err, checkin.ErrLoginNeeded) {
			t.Fatalf("%s without credentials: %v", p, err)
		}
	}
	runner.Wait()
	if len(st.History()) != 0 || notifier.sent != 0 {
		t.Fatalf("a run before the first login left %d runs and %d messages", len(st.History()), notifier.sent)
	}

	if err := errors.Join(st.SetOpenAIAuth(store.OpenAIAuth{AccessToken: "a", RefreshToken: "r"}), st.SetClaudeToken("c")); err != nil {
		t.Fatal(err)
	}
	for i, p := range store.Providers() {
		if err := runner.Start(p, store.TriggerScheduled); err != nil {
			t.Fatal(err)
		}
		runner.Wait()
		run := st.History()[0]
		if len(st.History()) != i+1 || notifier.sent != i+1 || run.Outcome != store.OutcomeFailed || !strings.Contains(run.Message, "login required") {
			t.Fatalf("%s rejected: %d messages, run %+v", p, notifier.sent, run)
		}
	}
	later := time.Now().Add(time.Hour)
	if st.Due(store.OpenAI, later) || st.Snapshot().States.OpenAI != store.StateLoginNeeded {
		t.Fatal("a cleared OpenAI sign-in must not be retried")
	}
	// Claude's token stays stored: the failure can be temporary.
	if !st.Due(store.Claude, later) {
		t.Fatal("a rejected Claude token must be retried")
	}
}
