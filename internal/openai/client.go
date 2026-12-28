// Package openai signs in with a ChatGPT plan and sends requests to the backend the Codex CLI uses.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	DefaultIssuer  = "https://auth.openai.com"
	DefaultAPIBase = "https://chatgpt.com/backend-api"

	clientID = "app_EMoamEEZ73f0CkXaXp7hrann"

	headerAuthorization = "Authorization"
	headerAccountID     = "chatgpt-account-id"
	headerUserAgent     = "User-Agent"
	headerContentType   = "Content-Type"
	bearerPrefix        = "Bearer "
	contentJSON         = "application/json"
	contentForm         = "application/x-www-form-urlencoded"

	requestTimeout = 30 * time.Second
	maxReplyBytes  = 1 << 20
	maxErrorBody   = 1 << 10
	maxRedirects   = 5
)

// ErrLoginRequired means there is no usable ChatGPT sign-in.
var ErrLoginRequired = errors.New("OpenAI login required: sign in with ChatGPT again")

type Options struct {
	// Issuer and APIBase default to the production URLs.
	Issuer, APIBase     string
	Originator, Version string
	Store               *store.Store
	Log                 *slog.Logger
}

// Client is safe for concurrent use.
type Client struct {
	issuer, apiBase string
	originator      string
	userAgent       string
	store           *store.Store
	log             *slog.Logger
	http            *http.Client
	now             func() time.Time
	checkInTimeout  time.Duration
	// refreshMu serializes token refreshes, because a refresh token works only once.
	refreshMu sync.Mutex
	// stopping refuses new refreshes, so the one FinishRefreshes waits for is the last.
	stopping atomic.Bool
}

func New(o Options) *Client {
	if o.Issuer == "" {
		o.Issuer = DefaultIssuer
	}
	if o.APIBase == "" {
		o.APIBase = DefaultAPIBase
	}
	return &Client{
		issuer: o.Issuer, apiBase: o.APIBase, originator: o.Originator,
		userAgent: fmt.Sprintf("%s/%s (%s; %s)", o.Originator, o.Version, runtime.GOOS, runtime.GOARCH),
		store:     o.Store, log: o.Log, now: time.Now, checkInTimeout: checkInTimeout,
		http: &http.Client{CheckRedirect: sameHostOnly},
	}
}

// sameHostOnly keeps tokens, which are in headers and in request bodies, on the host they were meant for.
func sameHostOnly(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if req.URL.Host != first.Host || req.URL.Scheme != first.Scheme {
		return errors.New("refused a redirect to another host")
	}
	if len(via) >= maxRedirects {
		return errors.New("too many redirects")
	}
	return nil
}

// reply is a fully read response.
type reply struct {
	status int
	body   []byte
}

func (r reply) ok() bool { return r.status >= 200 && r.status < 300 }

// describe renders an error reply without the given secrets.
func (r reply) describe(secrets ...string) string {
	return fmt.Sprintf("HTTP %d: %s", r.status, text.Head(text.Redact(string(r.body), secrets...), maxErrorBody))
}

func (c *Client) postJSON(ctx context.Context, url string, payload any) (reply, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return reply{}, err
	}
	return c.post(ctx, url, contentJSON, data)
}

func (c *Client) postForm(ctx context.Context, url string, form url.Values) (reply, error) {
	return c.post(ctx, url, contentForm, []byte(form.Encode()))
}

func (c *Client) post(ctx context.Context, url, contentType string, body []byte) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set(headerContentType, contentType)
	req.Header.Set(headerUserAgent, c.userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	return reply{status: resp.StatusCode, body: data}, err
}

// authedResponse is an API response together with the tokens that were sent to get it.
type authedResponse struct {
	*http.Response
	secrets []string
}

// errorBody reads the start of an error response, with the tokens removed.
func (r *authedResponse) errorBody() string {
	data, _ := io.ReadAll(io.LimitReader(r.Body, maxReplyBytes))
	return strings.TrimSpace(text.Redact(string(data), r.secrets...))
}

// doAuthed sends the request build returns with a valid access token. After a 401 it
// refreshes the token and sends the request once more.
func (c *Client) doAuthed(ctx context.Context, build func() (*http.Request, error)) (*authedResponse, error) {
	auth, err := c.validAuth(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.sendAuthed(ctx, auth, build)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_ = resp.Body.Close()
	if auth, err = c.refresh(ctx, auth.AccessToken, reasonUnauthorized); err != nil {
		return nil, err
	}
	return c.sendAuthed(ctx, auth, build)
}

func (c *Client) sendAuthed(ctx context.Context, auth store.OpenAIAuth, build func() (*http.Request, error)) (*authedResponse, error) {
	req, err := build()
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set(headerAuthorization, bearerPrefix+auth.AccessToken)
	req.Header.Set(headerAccountID, auth.AccountID)
	req.Header.Set(headerUserAgent, c.userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	return &authedResponse{Response: resp, secrets: []string{auth.AccessToken, auth.RefreshToken, auth.IDToken}}, nil
}
