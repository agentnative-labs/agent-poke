package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	responsesPath  = "/codex/responses"
	checkInTimeout = 90 * time.Second

	instructions  = "You are a helpful assistant. Reply briefly."
	typeMessage   = "message"
	roleUser      = "user"
	typeInputText = "input_text"
	toolAuto      = "auto"

	errorUsageLimit = "usage_limit_reached"
	contentHTML     = "text/html"
	contentSSE      = "text/event-stream"
	betaResponses   = "responses=experimental"

	messageOK = "reply received"
)

type responsesRequest struct {
	Model             string         `json:"model"`
	Instructions      string         `json:"instructions"`
	Input             []inputMessage `json:"input"`
	ToolChoice        string         `json:"tool_choice"`
	ParallelToolCalls bool           `json:"parallel_tool_calls"`
	// Reasoning is always null: the backend expects the field.
	Reasoning *struct{} `json:"reasoning"`
	Store     bool      `json:"store"`
	Stream    bool      `json:"stream"`
	Include   []string  `json:"include"`
}

type inputMessage struct {
	Type    string      `json:"type"`
	Role    string      `json:"role"`
	Content []inputText `json:"content"`
}

type inputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CheckIn sends the prompt as one model request and reads the answer to its end.
func (c *Client) CheckIn(parent context.Context, s store.Settings) checkin.Result {
	ctx, cancel := context.WithTimeout(parent, c.checkInTimeout)
	defer cancel()
	body, err := json.Marshal(responsesRequest{
		Model: s.Model, Instructions: instructions, ToolChoice: toolAuto, Stream: true, Include: []string{},
		Input: []inputMessage{{Type: typeMessage, Role: roleUser, Content: []inputText{{Type: typeInputText, Text: s.Prompt}}}},
	})
	if err != nil {
		return checkin.Failed(err.Error(), "")
	}
	resp, err := c.doAuthed(ctx, func() (*http.Request, error) { return c.responsesRequest(body) })
	if err != nil {
		return checkin.Failed(c.explain(ctx, err), "")
	}
	defer func() { _ = resp.Body.Close() }()
	res := c.evaluate(ctx, resp)
	w, found := headerWindow(resp.Header, c.now())
	// A failed run is not worth a second request that would most likely fail too.
	if !found && res.Outcome != store.OutcomeFailed {
		w = c.fallbackWindow(parent)
	}
	res.Window = w
	return res
}

func (c *Client) responsesRequest(body []byte) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, c.apiBase+responsesPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("originator", c.originator)
	req.Header.Set("OpenAI-Beta", betaResponses)
	req.Header.Set("Accept", contentSSE)
	req.Header.Set(headerContentType, contentJSON)
	req.Header.Set("session-id", uuid.NewV4().String())
	return req, nil
}

func (c *Client) explain(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("no complete answer within %s", c.checkInTimeout)
	}
	return err.Error()
}

func (c *Client) evaluate(ctx context.Context, resp *authedResponse) checkin.Result {
	if resp.StatusCode != http.StatusOK {
		return c.httpFailure(resp)
	}
	answer, err := readStream(resp.Body)
	answer = text.Redact(answer, resp.secrets...)
	if err != nil {
		return checkin.Failed(text.Redact(c.explain(ctx, err), resp.secrets...), answer)
	}
	if strings.TrimSpace(answer) == "" {
		return checkin.Failed("the model sent an empty answer", "")
	}
	return checkin.Result{Outcome: store.OutcomeOK, Message: messageOK, Output: answer}
}

func (c *Client) httpFailure(resp *authedResponse) checkin.Result {
	body := resp.errorBody()
	if resp.StatusCode == http.StatusTooManyRequests {
		if res, ok := c.usageLimit(body); ok {
			return res
		}
	}
	message := fmt.Sprintf("the request failed with HTTP %d", resp.StatusCode)
	html := strings.HasPrefix(resp.Header.Get(headerContentType), contentHTML) || strings.HasPrefix(body, "<")
	if resp.StatusCode == http.StatusForbidden && html {
		message += " and an HTML page, probably a Cloudflare challenge"
	}
	return checkin.Failed(message, fmt.Sprintf("HTTP %d\n%s", resp.StatusCode, text.Head(body, maxErrorBody)))
}

// usageLimit reads a 429 body; ok is false when it is not about the plan's usage limit.
func (c *Client) usageLimit(body string) (res checkin.Result, ok bool) {
	var limit struct {
		Error struct {
			Type          string  `json:"type"`
			PlanType      string  `json:"plan_type"`
			ResetsAt      float64 `json:"resets_at"`
			WindowMinutes float64 `json:"limit_window_minutes"`
		} `json:"error"`
	}
	// A field of an unexpected type leaves the others readable.
	_ = json.Unmarshal([]byte(body), &limit)
	if limit.Error.Type != errorUsageLimit {
		return checkin.Result{}, false
	}
	message := "usage limit reached"
	if limit.Error.PlanType != "" {
		message += " on plan " + limit.Error.PlanType
	}
	if limit.Error.WindowMinutes > 0 {
		message += fmt.Sprintf(", %g minute window", limit.Error.WindowMinutes)
	}
	reset := checkin.ResetTime(limit.Error.ResetsAt, c.now())
	if reset != nil {
		message += ", resets at " + reset.Format(time.RFC3339)
	}
	return checkin.Result{
		Outcome: store.OutcomeLimited, Message: message, Output: text.Head(body, maxErrorBody),
		LimitResetAt: reset,
	}, true
}
