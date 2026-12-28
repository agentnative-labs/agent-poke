package openai

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

const loginLifetime = 15 * time.Minute

type LoginState string

const (
	// LoginIdle means no login was started, or the last one was cancelled.
	LoginIdle    LoginState = "idle"
	LoginPending LoginState = "pending"
	LoginDone    LoginState = "done"
	LoginFailed  LoginState = "failed"
)

var (
	ErrLoginInProgress = errors.New("an OpenAI login is already in progress")
	ErrLoginCancelled  = errors.New("the OpenAI login was cancelled")
	errLoginTimedOut   = errors.New("the login timed out: the code was not entered within 15 minutes")
)

// LoginStatus is what the user needs to follow a device login. The code, URL and expiry
// are set while the login is pending; Message is set when it failed.
type LoginStatus struct {
	State           LoginState `json:"state"`
	UserCode        string     `json:"user_code"`
	VerificationURL string     `json:"verification_url"`
	ExpiresAt       *time.Time `json:"expires_at"`
	Message         string     `json:"message"`
}

// Login drives one device code login at a time in the background.
type Login struct {
	// ctx is the service's: a login must outlive the web request that started it.
	ctx    context.Context
	client *Client
	wait   func(context.Context, time.Duration) error

	mu     sync.Mutex
	status LoginStatus
	// cancel is set while an attempt is active.
	cancel context.CancelFunc
	// attempt numbers the logins, so a cancelled one cannot change the state of a later one.
	attempt int
}

func NewLogin(ctx context.Context, c *Client) *Login {
	return &Login{ctx: ctx, client: c, wait: sleep, status: LoginStatus{State: LoginIdle}}
}

// Start requests a device code and returns it; polling then goes on in the background until
// Status reports the end. It blocks for one HTTP request.
func (l *Login) Start() (LoginStatus, error) {
	ctx, attempt, err := l.begin()
	if err != nil {
		return LoginStatus{}, err
	}
	code, err := l.client.requestDeviceCode(ctx)
	if err != nil {
		if !l.finish(attempt, nil, err) {
			return LoginStatus{}, ErrLoginCancelled
		}
		return LoginStatus{}, err
	}
	expires := l.client.now().Add(loginLifetime)
	status := LoginStatus{State: LoginPending, UserCode: code.UserCode, VerificationURL: VerificationURL, ExpiresAt: &expires}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempt != attempt {
		return LoginStatus{}, ErrLoginCancelled
	}
	l.status = status
	go func() {
		auth, err := l.complete(ctx, code, expires)
		l.finish(attempt, &auth, err)
	}()
	return status, nil
}

func (l *Login) Status() LoginStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

// Cancel ends a login in progress; without one it does nothing.
func (l *Login) Cancel() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel == nil {
		return
	}
	l.end(LoginStatus{State: LoginIdle})
}

func (l *Login) begin() (context.Context, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		return nil, 0, ErrLoginInProgress
	}
	ctx, cancel := context.WithCancel(l.ctx)
	l.cancel = cancel
	l.attempt++
	l.status = LoginStatus{State: LoginPending}
	return ctx, l.attempt, nil
}

// finish records the attempt's end and saves its sign-in. It reports false, and changes
// nothing, when the attempt was cancelled. The lock is held while saving, so a cancelled
// login never signs in.
func (l *Login) finish(attempt int, auth *store.OpenAIAuth, err error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempt != attempt {
		return false
	}
	if err == nil {
		err = l.client.store.SetOpenAIAuth(*auth)
	}
	if err != nil {
		l.end(LoginStatus{State: LoginFailed, Message: err.Error()})
		return true
	}
	l.end(LoginStatus{State: LoginDone})
	return true
}

// end closes the active attempt; the caller holds the lock.
func (l *Login) end(status LoginStatus) {
	l.cancel()
	l.cancel = nil
	l.attempt++
	l.status = status
}

// complete waits for the user to enter the code and exchanges the result for tokens.
func (l *Login) complete(ctx context.Context, code deviceCode, expires time.Time) (store.OpenAIAuth, error) {
	for l.client.now().Before(expires) {
		grant, err := l.client.pollDevice(ctx, code)
		if err == nil {
			return l.client.exchange(ctx, grant)
		}
		if !errors.Is(err, errPending) {
			return store.OpenAIAuth{}, err
		}
		if err := l.wait(ctx, code.Interval); err != nil {
			return store.OpenAIAuth{}, err
		}
	}
	return store.OpenAIAuth{}, errLoginTimedOut
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
