package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const (
	// VerificationURL is the page where the user enters the device code.
	VerificationURL = "https://auth.openai.com/codex/device"

	userCodePath    = "/api/accounts/deviceauth/usercode"
	devicePollPath  = "/api/accounts/deviceauth/token"
	redirectURI     = "https://auth.openai.com/deviceauth/callback"
	grantAuthCode   = "authorization_code"
	minPollInterval = 5 * time.Second
)

var (
	// ErrDeviceLoginDisabled means the account does not allow device code login.
	ErrDeviceLoginDisabled = errors.New("device code login is not enabled: turn it on in the ChatGPT security settings and try again")

	errPending = errors.New("the user has not entered the code yet")
)

// deviceCode is one issued code and how often to ask about it.
type deviceCode struct {
	DeviceAuthID string
	UserCode     string
	Interval     time.Duration
}

type deviceGrant struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeChallenge     string `json:"code_challenge"`
	CodeVerifier      string `json:"code_verifier"`
}

func (c *Client) requestDeviceCode(ctx context.Context) (deviceCode, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	rep, err := c.postJSON(ctx, c.issuer+userCodePath, map[string]string{"client_id": clientID})
	if err != nil {
		return deviceCode{}, fmt.Errorf("device code request failed: %w", err)
	}
	if rep.status == http.StatusNotFound {
		return deviceCode{}, ErrDeviceLoginDisabled
	}
	if !rep.ok() {
		return deviceCode{}, fmt.Errorf("device code request failed: %s", rep.describe())
	}
	var body struct {
		DeviceAuthID string          `json:"device_auth_id"`
		UserCode     string          `json:"user_code"`
		UserCodeAlt  string          `json:"usercode"`
		Interval     json.RawMessage `json:"interval"`
	}
	if err := json.Unmarshal(rep.body, &body); err != nil {
		return deviceCode{}, fmt.Errorf("unreadable device code reply: %w", err)
	}
	code := deviceCode{DeviceAuthID: body.DeviceAuthID, UserCode: body.UserCode, Interval: pollInterval(body.Interval)}
	if code.UserCode == "" {
		code.UserCode = body.UserCodeAlt
	}
	if code.DeviceAuthID == "" || code.UserCode == "" {
		return deviceCode{}, errors.New("the device code reply has no code")
	}
	return code, nil
}

// pollInterval reads whole seconds sent as a string or as a number.
func pollInterval(raw json.RawMessage) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(strings.Trim(string(raw), `"`)))
	if err != nil {
		return minPollInterval
	}
	return max(time.Duration(seconds)*time.Second, minPollInterval)
}

// pollDevice asks once whether the user has entered the code; errPending means not yet.
func (c *Client) pollDevice(ctx context.Context, code deviceCode) (deviceGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	rep, err := c.postJSON(ctx, c.issuer+devicePollPath, map[string]string{
		"device_auth_id": code.DeviceAuthID, "user_code": code.UserCode,
	})
	if err != nil {
		// The login has its own deadline, so a network blip does not have to end it.
		return deviceGrant{}, fmt.Errorf("%w: %w", errPending, err)
	}
	if rep.status == http.StatusForbidden || rep.status == http.StatusNotFound {
		return deviceGrant{}, errPending
	}
	if !rep.ok() {
		return deviceGrant{}, fmt.Errorf("device login failed: %s", rep.describe(code.DeviceAuthID))
	}
	var grant deviceGrant
	if err := json.Unmarshal(rep.body, &grant); err != nil {
		return deviceGrant{}, fmt.Errorf("unreadable device login reply: %w", err)
	}
	if grant.AuthorizationCode == "" || grant.CodeVerifier == "" {
		return deviceGrant{}, errors.New("the device login reply has no authorization code")
	}
	return grant, nil
}

// exchange turns the authorization code into tokens.
func (c *Client) exchange(ctx context.Context, grant deviceGrant) (store.OpenAIAuth, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	rep, err := c.postForm(ctx, c.issuer+tokenPath, url.Values{
		"grant_type":    {grantAuthCode},
		"client_id":     {clientID},
		"code":          {grant.AuthorizationCode},
		"redirect_uri":  {redirectURI},
		"code_verifier": {grant.CodeVerifier},
	})
	if err != nil {
		return store.OpenAIAuth{}, fmt.Errorf("token exchange failed: %w", err)
	}
	if !rep.ok() {
		return store.OpenAIAuth{}, fmt.Errorf("token exchange failed: %s", rep.describe(grant.AuthorizationCode, grant.CodeVerifier))
	}
	var tokens tokenReply
	if err := json.Unmarshal(rep.body, &tokens); err != nil {
		return store.OpenAIAuth{}, fmt.Errorf("unreadable token reply: %w", err)
	}
	return c.newAuth(tokens)
}

func (c *Client) newAuth(tokens tokenReply) (store.OpenAIAuth, error) {
	if tokens.AccessToken == "" || tokens.RefreshToken == "" {
		return store.OpenAIAuth{}, errors.New("the token reply has no access or refresh token")
	}
	claims, err := parseIDToken(tokens.IDToken)
	if err != nil {
		return store.OpenAIAuth{}, fmt.Errorf("id token: %w", err)
	}
	if claims.Auth.AccountID == "" {
		return store.OpenAIAuth{}, errors.New("the sign-in has no ChatGPT account id")
	}
	return store.OpenAIAuth{
		IDToken: tokens.IDToken, AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken,
		AccountID: claims.Auth.AccountID, Email: claims.Email, PlanType: claims.Auth.PlanType,
		AccessExpiry: tokenExpiry(tokens.AccessToken), SignedInAt: c.now(),
	}, nil
}
