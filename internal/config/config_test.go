package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != "127.0.0.1:8080" || c.ClaudeBin != "claude" || c.OpenAIOriginator != "agent-poke" || c.TelegramNotifyURL != "" {
		t.Fatalf("defaults: %+v", c)
	}
	if !filepath.IsAbs(c.DataDir) || filepath.Base(c.DataDir) != "data" {
		t.Fatalf("data dir %q", c.DataDir)
	}
}

func TestLoadRejectsBadValuesWithoutLeakingTheURL(t *testing.T) {
	if _, err := Load(env(map[string]string{envListenAddr: "nope"})); err == nil {
		t.Fatal("want an error for a listen address without a port")
	}
	for _, raw := range []string{"https://host/botSECRET\x7f/sendMessage", "ftp://host/botSECRET", "botSECRET"} {
		_, err := Load(env(map[string]string{envNotifyURL: raw}))
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("error for %q: %v", raw, err)
		}
	}
}

func TestPrepareDataDir(t *testing.T) {
	c := Config{DataDir: filepath.Join(t.TempDir(), "a", "data")}
	if err := c.PrepareDataDir(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(c.DataDir)
	if err != nil || fi.Mode().Perm() != dataDirMode {
		t.Fatalf("mode %v, err %v", fi.Mode(), err)
	}
	if left, _ := os.ReadDir(c.DataDir); len(left) != 0 {
		t.Fatalf("probe file left behind: %v", left)
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (Config{DataDir: file}).PrepareDataDir(); err == nil {
		t.Fatal("want an error when the data dir is a file")
	}
}

func TestHealthURLUsesLoopback(t *testing.T) {
	got, err := Config{ListenAddr: ":9090"}.HealthURL("/healthz")
	if err != nil || got != "http://127.0.0.1:9090/healthz" {
		t.Fatalf("got %q, %v", got, err)
	}
}
