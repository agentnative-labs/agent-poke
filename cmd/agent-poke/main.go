// Command agent-poke sends small scheduled check-ins to AI subscriptions so their usage windows open early.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	// Without a zone database TZ silently falls back to UTC, which shifts the active hours.
	_ "time/tzdata"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/claude"
	"github.com/agentnative-labs/agent-poke/internal/config"
	"github.com/agentnative-labs/agent-poke/internal/notify"
	"github.com/agentnative-labs/agent-poke/internal/openai"
	"github.com/agentnative-labs/agent-poke/internal/scheduler"
	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/web"
)

const (
	version = "0.1.0"

	commandServe       = "serve"
	commandHealthcheck = "healthcheck"

	readHeaderTimeout = 10 * time.Second
	readTimeout       = 15 * time.Second
	idleTimeout       = 60 * time.Second
	// writeTimeout is longer than the slowest handler: a usage refresh that also refreshes the token.
	writeTimeout   = 90 * time.Second
	maxHeaderBytes = 64 << 10

	// shutdownTimeout plus the 45 s token refresh timeout must stay below stop_grace_period in compose.yml.
	shutdownTimeout    = 5 * time.Second
	healthcheckTimeout = 5 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-poke:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	command := commandServe
	if len(args) > 0 {
		command = args[0]
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	switch command {
	case commandServe:
		return serve(ctx, cfg, slog.New(slog.NewTextHandler(stdout, nil)))
	case commandHealthcheck:
		return healthcheck(ctx, cfg)
	}
	return fmt.Errorf("unknown command %q, use %s or %s", command, commandServe, commandHealthcheck)
}

func serve(parent context.Context, cfg config.Config, log *slog.Logger) error {
	if err := cfg.PrepareDataDir(); err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	return newApp(cfg, st, log).serve(parent, listener)
}

// serve runs the scheduler and the UI until parent ends or the listener fails.
func (a app) serve(parent context.Context, listener net.Listener) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	runner := a.newRunner(ctx)
	var background sync.WaitGroup
	background.Go(func() { scheduler.New(a.store, runner, a.log).Run(ctx) })

	server := newServer(a.newHandler(ctx, runner))
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	a.log.Info("agent-poke started", "version", version, "address", listener.Addr().String())

	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
		err = shutdown(server, a.shutdownTimeout)
	}
	cancel()
	background.Wait()
	// A UI request can outlive the server's shutdown with a token refresh in progress.
	a.openai.FinishRefreshes()
	runner.Wait()
	a.log.Info("agent-poke stopped")
	return err
}

func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler: h, ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout,
		WriteTimeout: writeTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
	}
}

// app holds what the runner and the UI share.
type app struct {
	cfg      config.Config
	store    *store.Store
	log      *slog.Logger
	hostname string
	// openai must be a single client, since it serializes the token refreshes.
	openai *openai.Client
	// shutdownTimeout is how long open UI requests may take to finish on shutdown.
	shutdownTimeout time.Duration
}

func newApp(cfg config.Config, st *store.Store, log *slog.Logger) app {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown host"
	}
	return app{
		cfg: cfg, store: st, log: log, hostname: hostname, shutdownTimeout: shutdownTimeout,
		openai: openai.New(openai.Options{Originator: cfg.OpenAIOriginator, Version: version, Store: st, Log: log}),
	}
}

func (a app) newRunner(ctx context.Context) *checkin.Runner {
	return checkin.NewRunner(ctx, checkin.Options{
		Store: a.store,
		Checkers: store.PerProvider[checkin.Checker]{
			OpenAI: a.openai,
			Claude: claude.New(claude.Options{Bin: a.cfg.ClaudeBin, DataDir: a.cfg.DataDir, Token: a.store.ClaudeToken}),
		},
		Notifier: notify.NewTelegram(a.cfg.TelegramNotifyURL, a.hostname, a.log),
		Log:      a.log,
	})
}

// newHandler takes the service's context, because a login outlives the request that starts it.
func (a app) newHandler(ctx context.Context, runner *checkin.Runner) http.Handler {
	return web.NewHandler(web.Options{
		Store: a.store, Runner: runner, Login: openai.NewLogin(ctx, a.openai), Usage: a.openai,
		Log: a.log, Hostname: a.hostname,
	})
}

func shutdown(server *http.Server, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func healthcheck(ctx context.Context, cfg config.Config) error {
	url, err := cfg.HealthURL(web.HealthPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check returned HTTP %d", resp.StatusCode)
	}
	return nil
}
