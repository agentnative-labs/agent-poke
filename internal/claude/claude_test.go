package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
	"github.com/agentnative-labs/agent-poke/internal/store"
)

const fakeToken = "sk-fake-claude-token"

var (
	start    = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	reset    = start.Add(2 * time.Hour)
	weekly   = start.Add(70 * time.Hour)
	settings = store.Settings{Prompt: "Hey!"}
)

// newFake returns a client whose claude binary is a shell script with the given body.
func newFake(t *testing.T, script string) *Client {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := New(Options{Bin: bin, DataDir: t.TempDir(), Token: func() string { return fakeToken }})
	c.now = func() time.Time { return start }
	return c
}

func emit(lines ...string) string {
	return "cat <<'EOF'\n" + strings.Join(lines, "\n") + "\nEOF\n"
}

func rateLimitLine(info string) string {
	return `{"type":"rate_limit_event","rate_limit_info":` + info + `}`
}

func wantWindow(t *testing.T, w checkin.Window, used float64, at time.Time) {
	t.Helper()
	if w.UsedPercent == nil || *w.UsedPercent != used || w.ResetAt == nil || !w.ResetAt.Equal(at) {
		t.Errorf("window used %v, reset %v", w.UsedPercent, w.ResetAt)
	}
}

func TestSuccessArgvAndEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "must-not-pass")
	t.Setenv("ANTHROPIC_BASE_URL", "must-not-pass")
	t.Setenv("UNRELATED_VARIABLE", "must-not-pass")
	t.Setenv("TZ", "Europe/Istanbul")
	out := t.TempDir()
	c := newFake(t, fmt.Sprintf("for a in \"$@\"; do echo \"[$a]\"; done > %[1]s/argv\nenv > %[1]s/env\npwd -P > %[1]s/pwd\n", out)+emit(
		`{"type":"system","subtype":"init"}`, `not json`,
		rateLimitLine(fmt.Sprintf(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.25,"resetsAt":%d},"seven_day":{"utilization":0.9,"resetsAt":%d}}}`, reset.Unix(), weekly.Unix())),
		`{"type":"result","subtype":"success","is_error":false,"result":"Hello!"}`))
	s := settings
	s.Model = "haiku"
	res := c.CheckIn(context.Background(), s)
	if res.Outcome != store.OutcomeOK || res.Output != "Hello!" {
		t.Fatalf("result %+v", res)
	}
	wantWindow(t, res.Window, 25, reset)

	read := func(name string) []string {
		data, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	want := []string{
		"[-p]", "[Hey!]", "[--output-format]", "[stream-json]", "[--verbose]", "[--max-turns]", "[1]", "[--no-session-persistence]",
		"[--tools]", "[]", "[--setting-sources]", "[]", "[--strict-mcp-config]", "[--model]", "[haiku]",
	}
	if got := read("argv"); !reflect.DeepEqual(got, want) {
		t.Errorf("argv %q", got)
	}
	env := "\n" + strings.Join(read("env"), "\n") + "\n"
	for _, line := range []string{
		"CLAUDE_CODE_OAUTH_TOKEN=" + fakeToken, "CLAUDE_CONFIG_DIR=" + filepath.Join(c.DataDir, "claude"), "DISABLE_AUTOUPDATER=1", "TZ=Europe/Istanbul",
	} {
		if !strings.Contains(env, "\n"+line+"\n") {
			t.Errorf("env has no %s", line)
		}
	}
	if strings.Contains(env, "ANTHROPIC_") || strings.Contains(env, "must-not-pass") {
		t.Error("the env has a variable outside the allowlist")
	}
	work, _ := filepath.EvalSymlinks(filepath.Join(c.DataDir, "claude-work"))
	if got := read("pwd"); got[0] != work {
		t.Errorf("working directory %q", got)
	}
}

func TestNoModelFlagWithoutAModel(t *testing.T) {
	if args := arguments(settings); args[len(args)-1] != flagStrictMCPConfig {
		t.Fatalf("args %q", args)
	}
}

func TestOutcomes(t *testing.T) {
	limited := rateLimitLine(fmt.Sprintf(`{"status":"rejected","rateLimitType":"seven_day","utilization":1,"resetsAt":%d,"unifiedWindows":{"five_hour":{"utilization":0.5,"resetsAt":%d}}}`, weekly.Unix(), reset.Unix()))
	warning := strings.Replace(limited, `"rejected"`, `"allowed_warning"`, 1)
	errorResult := `{"type":"result","is_error":true,"result":"it broke"}`
	okResult := `{"type":"result","is_error":false,"result":"Hi"}`
	tests := []struct {
		name, script    string
		outcome         store.Outcome
		message, output string
	}{
		{"error result", emit(errorResult) + "exit 1", store.OutcomeFailed, "it broke", "it broke"},
		{"error list", emit(`{"type":"result","is_error":true,"errors":["a","b"]}`), store.OutcomeFailed, "a; b", "a; b"},
		{"not logged in", emit(`{"type":"result","is_error":true,"result":"Not Logged In · Please run /login"}`) + "exit 1", store.OutcomeFailed, messageLoginRequired, ""},
		{"limited", emit(limited, errorResult) + "exit 1", store.OutcomeLimited, "limit reached, resets at " + weekly.Local().Format(time.RFC3339), "it broke"},
		{"warning with an error result", emit(warning, errorResult) + "exit 1", store.OutcomeFailed, "it broke", "it broke"},
		{"limit status with a good result", emit(limited, okResult), store.OutcomeOK, messageOK, "Hi"},
		{"non-zero exit after a result", emit(okResult) + "exit 3", store.OutcomeFailed, "exit status 3", "Hi"},
		{"non-zero exit without a result", "echo 'boom " + fakeToken + "' >&2; exit 2", store.OutcomeFailed, "exit status 2", "boom [redacted]"},
		{"empty result", emit(`{"type":"result","is_error":false,"result":""}`), store.OutcomeFailed, "empty answer", ""},
		{"token in the result", emit(`{"type":"result","is_error":true,"result":"bad ` + fakeToken + `"}`), store.OutcomeFailed, "bad [redacted]", "bad [redacted]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := newFake(t, tt.script).CheckIn(context.Background(), settings)
			if res.Outcome != tt.outcome || !strings.Contains(res.Message, tt.message) || !strings.Contains(res.Output, tt.output) {
				t.Fatalf("result %+v", res)
			}
			if tt.outcome == store.OutcomeLimited {
				wantWindow(t, res.Window, 50, reset)
				if res.LimitResetAt == nil || !res.LimitResetAt.Equal(weekly) {
					t.Errorf("limit reset %v", res.LimitResetAt)
				}
			} else if res.LimitResetAt != nil {
				t.Errorf("limit reset %v without a limit", res.LimitResetAt)
			}
			if strings.Contains(res.Message+res.Output, fakeToken) {
				t.Fatal("the token leaked")
			}
		})
	}
}

func TestWarningWithAGoodResultKeepsTheWindow(t *testing.T) {
	res := newFake(t, emit(
		rateLimitLine(fmt.Sprintf(`{"status":"allowed_warning","rateLimitType":"five_hour","utilization":0.9,"resetsAt":%d}`, reset.Unix())),
		`{"type":"result","is_error":false,"result":"Hi"}`)).CheckIn(context.Background(), settings)
	if res.Outcome != store.OutcomeOK || res.LimitResetAt != nil {
		t.Fatalf("result %+v", res)
	}
	wantWindow(t, res.Window, 90, reset)
}

func TestRateLimitWindowForms(t *testing.T) {
	at := reset.Unix()
	tests := []struct {
		name, info string
		used       float64
		found      bool
	}{
		{"fallback fraction", fmt.Sprintf(`{"rateLimitType":"five_hour","utilization":0.08,"resetsAt":%d}`, at), 8, true},
		{"fallback percent", fmt.Sprintf(`{"rateLimitType":"five_hour","utilization":42,"resetsAt":%d,"unifiedWindows":[]}`, at), 42, true},
		{"other window", fmt.Sprintf(`{"rateLimitType":"seven_day","utilization":0.5,"resetsAt":%d}`, at), 0, false},
		{"not an object", `"x"`, 0, false},
	}
	for _, tt := range tests {
		p := parser{now: func() time.Time { return start }}
		p.rateLimit(json.RawMessage(tt.info))
		if !tt.found {
			if p.window != (checkin.Window{}) {
				t.Errorf("%s: window %+v", tt.name, p.window)
			}
			continue
		}
		wantWindow(t, p.window, tt.used, reset)
	}
}

func TestTimeoutKillsTheProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	c := newFake(t, "sleep 60 &\necho $! > "+pidFile+"\nwait\n")
	c.timeout = 500 * time.Millisecond
	began := time.Now()
	res := c.CheckIn(context.Background(), settings)
	if res.Outcome != store.OutcomeFailed || !strings.Contains(res.Message, "did not finish within 500ms") {
		t.Fatalf("result %+v", res)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
	wantGone(t, pidFile)
}

func TestChildrenDoNotSurviveTheRun(t *testing.T) {
	okResult := emit(`{"type":"result","is_error":false,"result":"Hi"}`)
	tests := []struct {
		name, redirect, end string
		outcome             store.Outcome
	}{
		{"non-zero exit", "", "exit 1", store.OutcomeFailed},
		{"non-zero exit, output redirected", ">/dev/null 2>&1", "exit 1", store.OutcomeFailed},
		{"clean exit, output redirected", ">/dev/null 2>&1", okResult, store.OutcomeOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			res := newFake(t, "sleep 60 "+tt.redirect+" &\necho $! > "+pidFile+"\n"+tt.end).CheckIn(context.Background(), settings)
			if res.Outcome != tt.outcome {
				t.Errorf("result %+v", res)
			}
			wantGone(t, pidFile)
		})
	}
}

// wantGone waits for the process whose id is in pidFile to disappear.
func wantGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the child process survived")
		}
	}
}

func TestLeftoverChildDoesNotFailTheRun(t *testing.T) {
	c := newFake(t, "sleep 60 &\n"+emit(`{"type":"result","is_error":false,"result":"Hi"}`))
	if res := c.CheckIn(context.Background(), settings); res.Outcome != store.OutcomeOK {
		t.Fatalf("result %+v", res)
	}
}

func TestMissingTokenAndBinary(t *testing.T) {
	c := newFake(t, "exit 1")
	c.Token = func() string { return "" }
	if res := c.CheckIn(context.Background(), settings); res.Message != messageLoginRequired {
		t.Errorf("missing token: %+v", res)
	}
	c = New(Options{Bin: "no-such-claude-binary", DataDir: t.TempDir(), Token: func() string { return fakeToken }})
	if res := c.CheckIn(context.Background(), settings); res.Outcome != store.OutcomeFailed || !strings.Contains(res.Message, "not found") {
		t.Errorf("missing binary: %+v", res)
	}
}

func TestLineWriterBoundsALine(t *testing.T) {
	var got []string
	w := &lineWriter{handle: func(line []byte) { got = append(got, string(line)) }}
	write := func(s string) {
		t.Helper()
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("wrote %d of %d: %v", n, len(s), err)
		}
	}
	write("on")
	write("e\ntwo\nthr")
	write("ee\n")
	chunk := strings.Repeat("x", 64<<10)
	for range 3 * maxLineBytes / len(chunk) {
		write(chunk)
		if cap(w.buf) > 2*maxLineBytes {
			t.Fatalf("the buffer grew to %d bytes", cap(w.buf))
		}
	}
	if !w.oversize || len(w.buf) != 0 {
		t.Fatalf("an oversized line was kept: %d bytes", len(w.buf))
	}
	write("rest\nfour\nlast")
	w.flush()
	if want := []string{"one", "two", "three", "four", "last"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%d lines, want %q", len(got), want)
	}
}

func TestTailBufferIsBounded(t *testing.T) {
	b := &tailBuffer{max: stderrKeep}
	for range 100 {
		_, _ = b.Write([]byte(strings.Repeat("x", 32<<10)))
	}
	_, _ = b.Write([]byte("end"))
	if len(b.buf) != stderrKeep || !strings.HasSuffix(string(b.buf), "end") {
		t.Fatalf("kept %d bytes", len(b.buf))
	}
}

func TestTailBufferDropsAPartialSecret(t *testing.T) {
	b := &tailBuffer{max: 10}
	_, _ = b.Write([]byte("SECRET"))
	_, _ = b.Write([]byte("12345678"))
	if got := b.whole(len("SECRET")); got != "5678" {
		t.Fatalf("got %q", got)
	}
}
