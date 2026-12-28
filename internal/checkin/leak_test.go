package checkin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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

// TestTokensDoNotLeak runs the real provider clients against backends that echo every
// credential they receive, and searches everything the service writes or sends for them.
func TestTokensDoNotLeak(t *testing.T) {
	const marker = "FAKESECRET"
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, r.Header.Get("Authorization")+" "+string(body))
	}))
	defer echo.Close()
	var messages []string
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		messages = append(messages, r.PostFormValue("text"))
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer telegram.Close()

	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-claude")
	script := "#!/bin/sh\necho \"env $CLAUDE_CODE_OAUTH_TOKEN\" >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetClaudeToken(marker + "-claude"); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := checkin.NewRunner(ctx, checkin.Options{
		Store: st,
		Checkers: store.PerProvider[checkin.Checker]{
			OpenAI: openai.New(openai.Options{Issuer: echo.URL, APIBase: echo.URL, Originator: "x", Version: "1", Store: st, Log: logger}),
			Claude: claude.New(claude.Options{Bin: bin, DataDir: dir, Token: st.ClaudeToken}),
		},
		Notifier: notify.NewTelegram(telegram.URL+"/bot"+marker+"-bot/sendMessage?chat_id=1", "host", logger),
		Log:      logger,
	})
	run := func(p store.Provider) {
		t.Helper()
		if err := runner.Start(p, store.TriggerManual); err != nil {
			t.Fatal(err)
		}
		runner.Wait()
	}
	// The first sign-in fails in the check-in request, the second one in the token refresh.
	for _, expiry := range []time.Time{time.Now().Add(time.Hour), time.Now()} {
		auth := store.OpenAIAuth{IDToken: marker + "-id", AccessToken: marker + "-access", RefreshToken: marker + "-refresh", AccountID: "a", AccessExpiry: &expiry}
		if err := st.SetOpenAIAuth(auth); err != nil {
			t.Fatal(err)
		}
		run(store.OpenAI)
	}
	run(store.Claude)

	history, _ := json.Marshal(st.History())
	snapshot, _ := json.Marshal(st.Snapshot())
	if n := strings.Count(string(history), "[redacted]"); n < 3 || len(messages) != 3 || !strings.Contains(log.String(), "telegram notification failed") {
		t.Fatalf("the backends did not echo the tokens as planned: %d redactions, %d messages\n%s", n, len(messages), history)
	}
	for name, content := range map[string]string{
		"history": string(history), "snapshot": string(snapshot), "log": log.String(), "messages": strings.Join(messages, "\n"),
	} {
		if strings.Contains(content, marker) {
			t.Errorf("a token leaked into the %s:\n%s", name, content)
		}
	}
}
