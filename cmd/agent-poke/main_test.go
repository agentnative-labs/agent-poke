package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestServeAndHealthcheck starts the wired service without credentials, so it contacts nobody.
func TestServeAndHealthcheck(t *testing.T) {
	dir := t.TempDir()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	env := map[string]string{"DATA_DIR": dir, "LISTEN_ADDR": address}
	getenv := func(name string) string { return env[name] }

	if err := run(context.Background(), []string{"healthcheck"}, getenv, io.Discard); err == nil {
		t.Fatal("the health check must fail while nothing listens")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, nil, getenv, io.Discard) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err = run(context.Background(), []string{"healthcheck"}, getenv, io.Discard); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never healthy: %v", err)
		}
	}
	page := get(t, "http://"+address+"/")
	if strings.Count(page, ">login needed<") != 2 || !strings.Contains(page, "No check-ins yet.") {
		t.Errorf("a fresh service must wait for logins:\n%s", page)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not stop")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("a service without logins must not write state: %v %v", entries, err)
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d, %v", resp.StatusCode, err)
	}
	return string(body)
}

func TestUnknownCommand(t *testing.T) {
	if err := run(context.Background(), []string{"nope"}, func(string) string { return "" }, io.Discard); err == nil {
		t.Fatal("want an error")
	}
}
