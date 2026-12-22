// Package config reads the service configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
)

const (
	envListenAddr = "LISTEN_ADDR"
	envDataDir    = "DATA_DIR"
	envNotifyURL  = "TELEGRAM_NOTIFY_URL"
	envClaudeBin  = "CLAUDE_BIN"
	envOriginator = "OPENAI_ORIGINATOR"

	defaultListenAddr = "127.0.0.1:8080"
	defaultDataDir    = "./data"
	defaultClaudeBin  = "claude"
	defaultOriginator = "agent-poke"

	dataDirMode  = 0o700
	probePattern = "write-test-*.tmp"

	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

type Config struct {
	ListenAddr string
	// DataDir is absolute, because the claude subprocess runs in another directory.
	DataDir string
	// TelegramNotifyURL embeds the bot token and must not be logged.
	TelegramNotifyURL string
	ClaudeBin         string
	OpenAIOriginator  string
}

// Load reads the configuration through getenv, usually os.Getenv.
func Load(getenv func(string) string) (Config, error) {
	or := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		ListenAddr:        or(envListenAddr, defaultListenAddr),
		TelegramNotifyURL: getenv(envNotifyURL),
		ClaudeBin:         or(envClaudeBin, defaultClaudeBin),
		OpenAIOriginator:  or(envOriginator, defaultOriginator),
	}
	if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
		return Config{}, fmt.Errorf("%s: %w", envListenAddr, err)
	}
	if err := checkNotifyURL(c.TelegramNotifyURL); err != nil {
		return Config{}, err
	}
	dir, err := filepath.Abs(or(envDataDir, defaultDataDir))
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", envDataDir, err)
	}
	c.DataDir = dir
	return c, nil
}

// checkNotifyURL never includes the value or the parse error, which quotes it: the URL holds the bot token.
func checkNotifyURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != schemeHTTPS && u.Scheme != schemeHTTP) {
		return errors.New(envNotifyURL + " is not a valid http or https URL")
	}
	return nil
}

// PrepareDataDir creates the data directory and checks that it is writable.
func (c Config) PrepareDataDir() error {
	if err := os.MkdirAll(c.DataDir, dataDirMode); err != nil {
		return fmt.Errorf("create %s: %w", envDataDir, err)
	}
	f, err := os.CreateTemp(c.DataDir, probePattern)
	if err != nil {
		return fmt.Errorf("%s %s is not writable: %w", envDataDir, c.DataDir, err)
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

// HealthURL is the loopback address of the service's health endpoint.
func (c Config) HealthURL(path string) (string, error) {
	_, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return "", fmt.Errorf("%s: %w", envListenAddr, err)
	}
	return schemeHTTP + "://" + net.JoinHostPort("127.0.0.1", port) + path, nil
}
