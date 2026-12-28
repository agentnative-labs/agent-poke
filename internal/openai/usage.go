package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	usagePath = "/wham/usage"

	headerUsedPercent   = "-used-percent"
	headerWindowMinutes = "-window-minutes"
	headerResetAt       = "-reset-at"

	windowMinutes = int(checkin.WindowLength / time.Minute)
	windowSeconds = int(checkin.WindowLength / time.Second)
)

// Which of the two is the 5-hour window is not fixed; its length tells.
var headerGroups = []string{"x-codex-primary", "x-codex-secondary"}

// headerWindow reads the 5-hour window from the rate limit headers of any response.
func headerWindow(h http.Header, now time.Time) (checkin.Window, bool) {
	for _, group := range headerGroups {
		minutes, err := strconv.Atoi(h.Get(group + headerWindowMinutes))
		if err != nil || minutes != windowMinutes {
			continue
		}
		var w checkin.Window
		if used, err := strconv.ParseFloat(h.Get(group+headerUsedPercent), 64); err == nil {
			w.UsedPercent = checkin.Percent(used)
		}
		if reset, err := strconv.ParseInt(h.Get(group+headerResetAt), 10, 64); err == nil {
			w.ResetAt = checkin.ResetTime(float64(reset), now)
		}
		return w, true
	}
	return checkin.Window{}, false
}

type usageWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowSeconds int     `json:"limit_window_seconds"`
	ResetAt       float64 `json:"reset_at"`
}

// RefreshUsage reads the 5-hour window from the usage endpoint and saves it. It sends no model request.
func (c *Client) RefreshUsage(ctx context.Context) (checkin.Window, error) {
	w, err := c.fetchUsage(ctx)
	if err != nil {
		return checkin.Window{}, err
	}
	return w, c.store.SetUsage(store.OpenAI, w.UsedPercent, w.ResetAt)
}

func (c *Client) fetchUsage(ctx context.Context) (checkin.Window, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := c.doAuthed(ctx, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, c.apiBase+usagePath, nil)
	})
	if err != nil {
		return checkin.Window{}, fmt.Errorf("usage request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return checkin.Window{}, fmt.Errorf("usage request failed with HTTP %d: %s", resp.StatusCode, text.Head(resp.errorBody(), maxErrorBody))
	}
	var body struct {
		RateLimit struct {
			Primary   *usageWindow `json:"primary_window"`
			Secondary *usageWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReplyBytes)).Decode(&body); err != nil {
		return checkin.Window{}, fmt.Errorf("unreadable usage reply: %w", err)
	}
	for _, w := range []*usageWindow{body.RateLimit.Primary, body.RateLimit.Secondary} {
		if w != nil && w.WindowSeconds == windowSeconds {
			return checkin.Window{UsedPercent: checkin.Percent(w.UsedPercent), ResetAt: checkin.ResetTime(w.ResetAt, c.now())}, nil
		}
	}
	return checkin.Window{}, errors.New("the usage reply has no 5-hour window")
}

// fallbackWindow is used when a response had no headers for the 5-hour window. The
// check-in itself already succeeded or was limited, so an error only costs the window.
func (c *Client) fallbackWindow(ctx context.Context) checkin.Window {
	w, err := c.fetchUsage(ctx)
	if err != nil {
		c.log.Warn("could not read the usage window", "provider", store.OpenAI, "error", err)
		return checkin.Window{}
	}
	return w
}
