// Package claude runs one check-in through the official claude CLI.
package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
	"github.com/agentnative-labs/agent-poke/internal/text"
)

const (
	flagPrint            = "-p"
	flagOutputFormat     = "--output-format"
	formatStreamJSON     = "stream-json"
	flagVerbose          = "--verbose"
	flagMaxTurns         = "--max-turns"
	oneTurn              = "1"
	flagNoSessionPersist = "--no-session-persistence"
	flagTools            = "--tools"
	flagSettingSources   = "--setting-sources"
	flagStrictMCPConfig  = "--strict-mcp-config"
	flagModel            = "--model"

	envSep         = "="
	envToken       = "CLAUDE_CODE_OAUTH_TOKEN"
	envConfigDir   = "CLAUDE_CONFIG_DIR"
	envNoUpdates   = "DISABLE_AUTOUPDATER"
	envEnabled     = "1"
	configDirName  = "claude"
	workDirName    = "claude-work"
	privateDirMode = 0o700

	runTimeout = 90 * time.Second
	// pipeGrace bounds the wait for output pipes a stray child keeps open after claude itself has exited.
	pipeGrace = 2 * time.Second

	maxLineBytes = 1 << 20

	stderrTail = 2 << 10
	// stderrKeep is larger than the tail, so redaction sees whole tokens.
	stderrKeep = 16 << 10

	messageOK            = "reply received"
	messageLoginRequired = "Claude login required: paste a token from `claude setup-token`"
)

// inheritedEnv is forwarded when set; nothing named ANTHROPIC_* ever is.
var inheritedEnv = []string{
	"PATH", "HOME", "LANG", "TZ",
	"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy",
}

type Options struct {
	// Bin is the claude binary: a path, or a name looked up on PATH.
	Bin string
	// DataDir must be absolute, since the process runs in a directory below it.
	DataDir string
	// Token returns the current OAuth token, or an empty string.
	Token func() string
}

type Client struct {
	Options
	timeout time.Duration
	now     func() time.Time
}

func New(o Options) *Client {
	return &Client{Options: o, timeout: runTimeout, now: time.Now}
}

// CheckIn runs claude once with the prompt.
func (c *Client) CheckIn(ctx context.Context, s store.Settings) checkin.Result {
	token := c.Token()
	if token == "" {
		return checkin.Failed(messageLoginRequired, "")
	}
	bin, err := exec.LookPath(c.Bin)
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		return checkin.Failed(fmt.Sprintf("claude binary %q not found or not executable", c.Bin), "")
	}
	for _, dir := range []string{c.path(workDirName), c.path(configDirName)} {
		if err := os.MkdirAll(dir, privateDirMode); err != nil {
			return checkin.Failed(err.Error(), "")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res := c.evaluate(ctx, c.execute(ctx, bin, arguments(s), token))
	res.Message = text.Redact(res.Message, token)
	res.Output = text.Redact(res.Output, token)
	return res
}

func (c *Client) path(name string) string { return filepath.Join(c.DataDir, name) }

// execution is what one claude process left behind.
type execution struct {
	events parser
	stderr string
	err    error
}

func (c *Client) execute(ctx context.Context, bin string, args []string, token string) execution {
	run := execution{events: parser{now: c.now}}
	stdout := &lineWriter{handle: run.events.handle}
	stderr := &tailBuffer{max: stderrKeep}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = c.path(workDirName)
	cmd.Env = c.environment(token)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Setsid gives the process its own group, so its children can be killed with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	killGroup := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = killGroup
	cmd.WaitDelay = pipeGrace
	run.err = cmd.Run()
	if cmd.Process != nil {
		// Children can outlive claude however it ended. The usual result is ESRCH: none did.
		_ = killGroup()
	}
	if errors.Is(run.err, exec.ErrWaitDelay) {
		// claude exited cleanly and only a leftover child held the pipes.
		run.err = nil
	}
	stdout.flush()
	run.stderr = text.Tail(text.Redact(stderr.whole(len(token)), token), stderrTail)
	return run
}

func (c *Client) evaluate(ctx context.Context, run execution) checkin.Result {
	res := checkin.Result{Outcome: store.OutcomeFailed, Output: run.stderr, Window: run.events.window}
	final, limit := run.events.final, run.events.limit
	answer := ""
	if final != nil {
		answer = final.text()
	}
	if answer != "" {
		res.Output = answer
	}
	switch {
	case ctx.Err() != nil:
		res.Message = fmt.Sprintf("claude did not finish within %s", c.timeout)
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Message = "the claude run was cancelled"
		}
	case notLoggedIn(answer) || (final == nil && notLoggedIn(run.stderr)):
		res.Message = messageLoginRequired
	case final == nil:
		res.Message = fmt.Sprintf("claude ended without a result (%s)", exitText(run.err))
	case final.IsError && limit != nil:
		res.Outcome = store.OutcomeLimited
		res.Message = limit.message()
		res.LimitResetAt = limit.resetAt
	case final.IsError:
		res.Message = "claude reported an error: " + final.reason()
	case run.err != nil:
		res.Message = fmt.Sprintf("claude failed (%s)", exitText(run.err))
	case strings.TrimSpace(final.Result) == "":
		res.Message = "claude sent an empty answer"
	default:
		res.Outcome, res.Message = store.OutcomeOK, messageOK
	}
	return res
}

func exitText(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

func arguments(s store.Settings) []string {
	args := []string{
		flagPrint, s.Prompt, flagOutputFormat, formatStreamJSON, flagVerbose, flagMaxTurns, oneTurn,
		flagNoSessionPersist, flagTools, "", flagSettingSources, "", flagStrictMCPConfig,
	}
	if s.Model != "" {
		args = append(args, flagModel, s.Model)
	}
	return args
}

// environment is built from an allowlist: another variable could switch claude to a different account or API.
func (c *Client) environment(token string) []string {
	var env []string
	for _, name := range inheritedEnv {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+envSep+v)
		}
	}
	return append(env, envToken+envSep+token, envConfigDir+envSep+c.path(configDirName), envNoUpdates+envSep+envEnabled)
}

// lineWriter passes each complete line written to it to handle, which must not keep the line.
// A line longer than maxLineBytes is dropped as a whole, since cut JSON cannot be read anyway.
type lineWriter struct {
	// buf is the start of the current line and never contains a line break.
	buf      []byte
	oversize bool
	handle   func([]byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		part, rest, found := bytes.Cut(p, []byte{'\n'})
		w.add(part)
		if !found {
			return n, nil
		}
		w.flush()
		p = rest
	}
}

func (w *lineWriter) add(part []byte) {
	if w.oversize || len(w.buf)+len(part) > maxLineBytes {
		w.buf, w.oversize = nil, true
		return
	}
	w.buf = append(w.buf, part...)
}

// flush ends the current line; after the last write it handles a line without a line break.
func (w *lineWriter) flush() {
	if !w.oversize {
		w.handle(w.buf)
	}
	w.buf, w.oversize = w.buf[:0], false
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	buf     []byte
	max     int
	dropped bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.dropped = true
	}
	return len(p), nil
}

// whole returns the kept text without its first secretLen bytes when older text was
// dropped: they could be the end of a secret that redaction would not recognize.
func (t *tailBuffer) whole(secretLen int) string {
	if t.dropped {
		return string(t.buf[min(secretLen, len(t.buf)):])
	}
	return string(t.buf)
}
