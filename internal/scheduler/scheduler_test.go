package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/semiherdogan/agent-poke-go/internal/checkin"
	"github.com/semiherdogan/agent-poke-go/internal/notify"
	"github.com/semiherdogan/agent-poke-go/internal/store"
)

var start = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakeRunner struct {
	busy    map[store.Provider]bool
	started []store.Provider
}

func (r *fakeRunner) Running(p store.Provider) bool { return r.busy[p] }

func (r *fakeRunner) Start(p store.Provider, trigger store.Trigger) error {
	if trigger != store.TriggerScheduled {
		panic("wrong trigger")
	}
	r.started = append(r.started, p)
	return nil
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func logIn(t *testing.T, st *store.Store) {
	t.Helper()
	if err := errors.Join(st.SetOpenAIAuth(store.OpenAIAuth{RefreshToken: "r"}), st.SetClaudeToken("c")); err != nil {
		t.Fatal(err)
	}
}

func TestTickStartsDueProviders(t *testing.T) {
	st := openStore(t)
	runner := &fakeRunner{busy: map[store.Provider]bool{}}
	s := New(st, runner, slog.New(slog.DiscardHandler))
	now := start
	s.now = func() time.Time { return now }
	expect := func(name string, want ...store.Provider) {
		t.Helper()
		runner.started = nil
		s.tick()
		if !reflect.DeepEqual(runner.started, want) {
			t.Fatalf("%s: started %v, want %v", name, runner.started, want)
		}
	}
	expect("nobody logged in")
	logIn(t, st)
	expect("nothing ran yet", store.OpenAI, store.Claude)

	due := start.Add(time.Hour)
	if _, _, err := st.RecordRun(store.Run{At: start, Provider: store.OpenAI}, func(_ store.Settings, rt *store.Runtime) { rt.NextDueAt = &due }); err != nil {
		t.Fatal(err)
	}
	expect("openai is not due", store.Claude)

	disabled := st.Settings(store.Claude)
	disabled.Enabled = false
	if err := st.UpdateSettings(store.Claude, disabled); err != nil {
		t.Fatal(err)
	}
	expect("claude is disabled")

	now = due
	expect("openai is due again", store.OpenAI)
	runner.busy[store.OpenAI] = true
	expect("openai is running")
}

type checkerFunc func(context.Context) checkin.Result

func (f checkerFunc) CheckIn(ctx context.Context, _ store.Settings) checkin.Result { return f(ctx) }

func TestSlowProviderDoesNotDelayTheOther(t *testing.T) {
	st := openStore(t)
	logIn(t, st)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	claudeRan := make(chan struct{})
	log := slog.New(slog.DiscardHandler)
	runner := checkin.NewRunner(ctx, checkin.Options{
		Store: st, Log: log, Notifier: notify.NewTelegram("", "h", log),
		Checkers: store.PerProvider[checkin.Checker]{
			OpenAI: checkerFunc(func(ctx context.Context) checkin.Result {
				<-ctx.Done()
				return checkin.Failed("cancelled", "")
			}),
			Claude: checkerFunc(func(context.Context) checkin.Result {
				once.Do(func() { close(claudeRan) })
				return checkin.Result{Outcome: store.OutcomeOK}
			}),
		},
	})
	s := New(st, runner, log)
	s.every = time.Millisecond
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.Run(ctx)
	}()
	select {
	case <-claudeRan:
	case <-time.After(10 * time.Second):
		t.Fatal("claude waited for openai")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduler did not stop")
	}
	runner.Wait()
	if h := st.History(); len(h) != 1 || h[0].Provider != store.Claude {
		t.Fatalf("history %+v", h)
	}
}
