// Package notify sends check-in failures to Telegram.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	sendTimeout    = 15 * time.Second
	repeatInterval = 6 * time.Hour

	// maxMessageRunes stays under Telegram's limit of 4096 characters.
	maxMessageRunes = 3500
	maxOutputRunes  = 600
	maxErrorBytes   = 200

	formText        = "text"
	formContentType = "application/x-www-form-urlencoded"
	botSegment      = "bot"
	pathSeparator   = "/"
)

// Failure describes one failed check-in.
type Failure struct {
	Provider store.Provider
	Message  string
	Output   string
	At       time.Time
}

// Due reports whether a message should go out for a provider's state after a run: when it
// started failing, then every 6 hours while it stays failed. A message that could not be
// delivered is not counted, so the next failed run tries again.
func Due(rt store.Runtime, now time.Time) bool {
	if rt.FailingSince == nil {
		return false
	}
	last := rt.LastNotifiedAt
	return last == nil || last.Before(*rt.FailingSince) || now.Sub(*last) >= repeatInterval
}

// Telegram sends messages through a Bot API sendMessage URL.
type Telegram struct {
	url      string
	secrets  []string
	hostname string
	client   *http.Client
	log      *slog.Logger
}

// NewTelegram returns a notifier; with an empty URL it logs that once and sends nothing.
func NewTelegram(notifyURL, hostname string, log *slog.Logger) *Telegram {
	if notifyURL == "" {
		log.Info("telegram not configured, failure messages are off")
	}
	return &Telegram{
		url: notifyURL, secrets: urlSecrets(notifyURL), hostname: hostname,
		client: &http.Client{Timeout: sendTimeout}, log: log,
	}
}

// Notify sends the failure and reports whether Telegram accepted it. Errors are only logged.
func (t *Telegram) Notify(ctx context.Context, f Failure) bool {
	if t.url == "" {
		return false
	}
	if err := t.send(ctx, t.format(f)); err != nil {
		t.log.Error("telegram notification failed", "provider", f.Provider, "error", text.Redact(err.Error(), t.secrets...))
		return false
	}
	return true
}

func (t *Telegram) format(f Failure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "agent-poke: %s check-in failed on %s\n%s\n", f.Provider, t.hostname, f.Message)
	if out := strings.TrimSpace(text.TailRunes(f.Output, maxOutputRunes)); out != "" {
		fmt.Fprintf(&b, "\n%s\n", out)
	}
	stamp := "\n" + f.At.Format(time.RFC3339)
	body := strings.ToValidUTF8(b.String(), "")
	return text.HeadRunes(body, maxMessageRunes-len(stamp)) + stamp
}

func (t *Telegram) send(ctx context.Context, message string) error {
	form := url.Values{formText: {message}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, strings.NewReader(form))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", formContentType)
	resp, err := t.client.Do(req)
	if err != nil {
		// url.Error quotes the URL; its cause is all that is needed.
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			return uerr.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		return fmt.Errorf("telegram returned HTTP %d: %s", resp.StatusCode, strings.ToValidUTF8(string(body), ""))
	}
	return nil
}

// urlSecrets returns the strings that must not reach a log: the URL and the token in its /bot<token> segment.
func urlSecrets(raw string) []string {
	secrets := []string{raw}
	u, err := url.Parse(raw)
	if err != nil {
		return secrets
	}
	for _, path := range []string{u.Path, u.EscapedPath()} {
		for segment := range strings.SplitSeq(path, pathSeparator) {
			if token, ok := strings.CutPrefix(segment, botSegment); ok {
				secrets = append(secrets, token)
			}
		}
	}
	return secrets
}
