package openai

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/store"
)

var start = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// clock is a time source tests move by hand.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// call is one request a fake server received.
type call struct {
	method, path string
	header       http.Header
	body         string
}

func (c call) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(c.body), &out); err != nil {
		t.Fatalf("body %q: %v", c.body, err)
	}
	return out
}

// backend plays both the issuer and the API, one handler per path.
type backend struct {
	*httptest.Server
	mu    sync.Mutex
	calls []call
}

func newBackend(t *testing.T, routes map[string]http.HandlerFunc) *backend {
	t.Helper()
	b := &backend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.calls = append(b.calls, call{r.Method, r.URL.Path, r.Header.Clone(), string(body)})
		b.mu.Unlock()
		if h := routes[r.URL.Path]; h != nil {
			h(w, r)
			return
		}
		http.Error(w, "unexpected path", http.StatusTeapot)
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *backend) to(path string) []call {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []call
	for _, c := range b.calls {
		if c.path == path {
			out = append(out, c)
		}
	}
	return out
}

func newTestClient(t *testing.T, b *backend) (*Client, *store.Store, *clock) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Issuer: b.URL, APIBase: b.URL, Originator: "agent-poke", Version: "1.2.3",
		Store: st, Log: slog.New(slog.DiscardHandler),
	})
	clk := &clock{at: start}
	c.now = clk.now
	return c, st, clk
}

func signIn(t *testing.T, st *store.Store, expiresIn time.Duration) {
	t.Helper()
	expiry := start.Add(expiresIn)
	if err := st.SetOpenAIAuth(store.OpenAIAuth{
		IDToken: "id-1", AccessToken: "access-1", RefreshToken: "refresh-1", AccountID: "acct-1", AccessExpiry: &expiry, SignedInAt: start,
	}); err != nil {
		t.Fatal(err)
	}
}

func jwt(t *testing.T, claims map[string]any) string {
	t.Helper()
	data, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(data) + ".sig"
}

func idToken(t *testing.T, account string) string {
	t.Helper()
	return jwt(t, map[string]any{
		"email":                       "user@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account, "chatgpt_plan_type": "plus"},
	})
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func respondJSON(t *testing.T, v any) http.HandlerFunc {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return respond(http.StatusOK, string(data))
}

// inTurn answers each request with the next handler and repeats the last one.
func inTurn(handlers ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	next := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := handlers[min(next, len(handlers)-1)]
		next++
		mu.Unlock()
		h(w, r)
	}
}
