package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	tokenPath = "/oauth/token"

	grantRefresh       = "refresh_token"
	reasonExpiry       = "proactive_expiry"
	reasonUnauthorized = "unauthorized_recovery"

	refreshTimeout = 45 * time.Second
	// refreshAhead is how long before its expiry an access token is replaced.
	refreshAhead = 5 * time.Minute

	codeInvalidGrant = "invalid_grant"

	jwtParts = 3
	// maxUnix is the end of year 9999, the last time JSON can hold.
	maxUnix = 253402300799
)

var errStopping = errors.New("no token refresh was started: the service is shutting down")

// goneCodes are the refresh errors that mean the sign-in can no longer be used.
var goneCodes = []string{"refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated"}

type refreshRequest struct {
	GrantType     string `json:"grant_type"`
	ClientID      string `json:"client_id"`
	RefreshToken  string `json:"refresh_token"`
	RefreshReason string `json:"refresh_reason"`
}

type tokenReply struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// validAuth returns the stored sign-in, refreshed first when its access token is about to expire.
func (c *Client) validAuth(ctx context.Context) (store.OpenAIAuth, error) {
	auth, ok := c.store.OpenAIAuth()
	if !ok {
		return store.OpenAIAuth{}, ErrLoginRequired
	}
	// Without a known expiry the token is used until the API answers 401.
	if auth.AccessExpiry == nil || auth.AccessExpiry.Sub(c.now()) > refreshAhead {
		return auth, nil
	}
	return c.refresh(ctx, auth.AccessToken, reasonExpiry)
}

// refresh replaces the tokens of the stored sign-in and saves them before returning them.
// stale is the access token the caller wants replaced: when another caller already did that,
// the stored sign-in is returned as it is.
func (c *Client) refresh(ctx context.Context, stale, reason string) (store.OpenAIAuth, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	auth, ok := c.store.OpenAIAuth()
	if !ok {
		return store.OpenAIAuth{}, ErrLoginRequired
	}
	if auth.AccessToken != stale {
		return auth, nil
	}
	if c.stopping.Load() {
		return store.OpenAIAuth{}, errStopping
	}
	// The caller may have given up while it waited for the lock.
	if err := ctx.Err(); err != nil {
		return store.OpenAIAuth{}, err
	}
	// Aborting a refresh could lose the rotated token, so it outlives the caller's cancellation.
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	rep, err := c.postJSON(detached, c.issuer+tokenPath, refreshRequest{
		GrantType: grantRefresh, ClientID: clientID, RefreshToken: auth.RefreshToken, RefreshReason: reason,
	})
	if err != nil {
		return store.OpenAIAuth{}, fmt.Errorf("token refresh failed: %w", err)
	}
	if !rep.ok() {
		// An interrupted run is not recorded, so clearing the sign-in now would never be reported.
		interrupted := ctx.Err() != nil || c.stopping.Load()
		return store.OpenAIAuth{}, c.refreshFailure(rep, auth, interrupted)
	}
	var tokens tokenReply
	if err := json.Unmarshal(rep.body, &tokens); err != nil {
		return store.OpenAIAuth{}, fmt.Errorf("token refresh failed: unreadable reply: %w", err)
	}
	next := mergeTokens(auth, tokens)
	return next, c.replaceAuth(auth.RefreshToken, &next)
}

// FinishRefreshes refuses new token refreshes and blocks until the one in progress has saved
// its tokens. refreshTimeout bounds the wait. Call it before the process exits.
func (c *Client) FinishRefreshes() {
	c.stopping.Store(true)
	c.refreshMu.Lock()
	c.refreshMu.Unlock() //nolint:staticcheck // holding the lock once means no refresh is in progress
}

// refreshFailure clears the sign-in when the reply says it is gone, unless keep is set; any other
// failure keeps it.
func (c *Client) refreshFailure(rep reply, auth store.OpenAIAuth, keep bool) error {
	if keep || !loginGone(rep) {
		return fmt.Errorf("token refresh failed: %s", rep.describe(auth.RefreshToken, auth.AccessToken, auth.IDToken))
	}
	if err := c.replaceAuth(auth.RefreshToken, nil); err != nil {
		return err
	}
	return ErrLoginRequired
}

func (c *Client) replaceAuth(refreshToken string, next *store.OpenAIAuth) error {
	replaced, err := c.store.ReplaceOpenAIAuth(refreshToken, next)
	if err != nil {
		return err
	}
	if !replaced {
		return errors.New("the OpenAI sign-in changed during a token refresh")
	}
	return nil
}

func loginGone(rep reply) bool {
	if rep.status == http.StatusUnauthorized {
		return true
	}
	codes := errorCodes(rep.body)
	if rep.status == http.StatusBadRequest && slices.Contains(codes, codeInvalidGrant) {
		return true
	}
	return slices.ContainsFunc(codes, func(code string) bool { return slices.Contains(goneCodes, code) })
}

// errorCodes collects the places an OAuth error reply can carry its code: error as a string, error.code and code.
func errorCodes(body []byte) []string {
	var top struct {
		Error json.RawMessage `json:"error"`
		Code  json.RawMessage `json:"code"`
	}
	if json.Unmarshal(body, &top) != nil {
		return nil
	}
	var nested struct {
		Code json.RawMessage `json:"code"`
	}
	_ = json.Unmarshal(top.Error, &nested)
	var codes []string
	for _, raw := range []json.RawMessage{top.Error, top.Code, nested.Code} {
		var code string
		if json.Unmarshal(raw, &code) == nil && code != "" {
			codes = append(codes, code)
		}
	}
	return codes
}

// mergeTokens overwrites only what the reply returned.
func mergeTokens(auth store.OpenAIAuth, tokens tokenReply) store.OpenAIAuth {
	if tokens.RefreshToken != "" {
		auth.RefreshToken = tokens.RefreshToken
	}
	if tokens.AccessToken != "" {
		auth.AccessToken, auth.AccessExpiry = tokens.AccessToken, tokenExpiry(tokens.AccessToken)
	}
	if tokens.IDToken == "" {
		return auth
	}
	auth.IDToken = tokens.IDToken
	claims, err := parseIDToken(tokens.IDToken)
	if err != nil {
		return auth
	}
	if claims.Auth.AccountID != "" {
		auth.AccountID = claims.Auth.AccountID
	}
	if claims.Email != "" {
		auth.Email = claims.Email
	}
	if claims.Auth.PlanType != "" {
		auth.PlanType = claims.Auth.PlanType
	}
	return auth
}

type idClaims struct {
	Email string `json:"email"`
	Auth  struct {
		AccountID string `json:"chatgpt_account_id"`
		PlanType  string `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
}

func parseIDToken(token string) (idClaims, error) {
	var claims idClaims
	err := jwtPayload(token, &claims)
	return claims, err
}

// tokenExpiry returns the token's exp claim, or nil when it has no usable one.
func tokenExpiry(token string) *time.Time {
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if jwtPayload(token, &claims) != nil || claims.Exp <= 0 || claims.Exp > maxUnix {
		return nil
	}
	at := time.Unix(int64(claims.Exp), 0)
	return &at
}

// jwtPayload decodes a JWT's claims. The signature is not checked: the token came from the issuer over TLS.
func jwtPayload(token string, claims any) error {
	parts := strings.Split(token, ".")
	if len(parts) != jwtParts {
		return errors.New("the token is not a JWT")
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return errors.New("the token payload is not base64")
	}
	if json.Unmarshal(data, claims) != nil {
		return errors.New("the token payload is not the expected JSON")
	}
	return nil
}
