package notify

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const fakeToken = "123:FAKE-BOT-TOKEN"

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func ago(d time.Duration) *time.Time { t := now.Add(-d); return &t }

func TestDue(t *testing.T) {
	tests := []struct {
		name string
		rt   store.Runtime
		want bool
	}{
		{"not failing", store.Runtime{LastNotifiedAt: ago(24 * time.Hour)}, false},
		{"first failure", store.Runtime{FailingSince: &now}, true},
		{"failing again after a recovery", store.Runtime{FailingSince: ago(0), LastNotifiedAt: ago(time.Hour)}, true},
		{"already notified", store.Runtime{FailingSince: ago(5 * time.Hour), LastNotifiedAt: ago(5 * time.Hour)}, false},
		{"6 hours later", store.Runtime{FailingSince: ago(6 * time.Hour), LastNotifiedAt: ago(6 * time.Hour)}, true},
		{"earlier message was not delivered", store.Runtime{FailingSince: ago(time.Hour)}, true},
	}
	for _, tt := range tests {
		if got := Due(tt.rt, now); got != tt.want {
			t.Errorf("%s: got %v", tt.name, got)
		}
	}
}

func TestNotifySendsTheFormField(t *testing.T) {
	var got, path, chat string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, path, chat = r.PostFormValue("text"), r.URL.Path, r.URL.Query().Get("chat_id")
	}))
	defer srv.Close()
	tg := NewTelegram(srv.URL+"/bot"+fakeToken+"/sendMessage?chat_id=@c", "host1", slog.New(slog.DiscardHandler))
	f := Failure{Provider: store.Claude, Message: "boom", Output: strings.Repeat("a", 700) + "END", At: now}
	if !tg.Notify(context.Background(), f) {
		t.Fatal("not sent")
	}
	want := "agent-poke: claude check-in failed on host1\nboom\n\n" + strings.Repeat("a", 597) + "END\n\n2026-12-01T10:00:00Z"
	if got != want || path != "/bot"+fakeToken+"/sendMessage" || chat != "@c" {
		t.Fatalf("path %q, chat %q, text %q", path, chat, got)
	}
}

func TestFormatIsCappedAndValidUTF8(t *testing.T) {
	tg := NewTelegram("", "h", slog.New(slog.DiscardHandler))
	got := tg.format(Failure{Provider: store.OpenAI, Message: strings.Repeat("ş", 5000) + "\xff", At: now})
	if n := utf8.RuneCountInString(got); n != maxMessageRunes || !utf8.ValidString(got) || !strings.HasSuffix(got, "2026-12-01T10:00:00Z") {
		t.Fatalf("%d characters, valid %v", n, utf8.ValidString(got))
	}
}

func TestErrorsAreRedacted(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "bad path "+r.URL.Path)
	}))
	notifyURL := srv.URL + "/bot" + fakeToken + "/sendMessage?chat_id=@c"
	tg := NewTelegram(notifyURL, "h", logger)
	if tg.Notify(context.Background(), Failure{}) {
		t.Fatal("an HTTP error must not count as sent")
	}
	srv.Close()
	if tg.Notify(context.Background(), Failure{}) {
		t.Fatal("a connection error must not count as sent")
	}
	if s := log.String(); strings.Contains(s, "FAKE-BOT-TOKEN") || strings.Contains(s, "@c") || strings.Count(s, "telegram notification failed") != 2 {
		t.Fatalf("log: %s", s)
	}
}

func TestUnsetURLLogsOnceAndSendsNothing(t *testing.T) {
	var log bytes.Buffer
	tg := NewTelegram("", "h", slog.New(slog.NewTextHandler(&log, nil)))
	for range 2 {
		if tg.Notify(context.Background(), Failure{}) {
			t.Fatal("sent without a URL")
		}
	}
	if strings.Count(log.String(), "\n") != 1 {
		t.Fatalf("log: %q", log.String())
	}
}
