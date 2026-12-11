package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/testutil"
)

func TestParseFlags(t *testing.T) {
	cfg, err := parseFlags([]string{"-addr", ":0", "-sync", "never", "-log-level", "debug"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.addr != ":0" || cfg.syncMode != "never" {
		t.Fatalf("cfg = %+v", cfg)
	}
	for _, args := range [][]string{
		{"-sync", "sometimes"},
		{"-log-level", "loud"},
		{"-request-timeout", "0s"},
		{"-no-such-flag"},
	} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("parseFlags(%v) succeeded", args)
		}
	}
	if _, err := parseFlags([]string{"-version"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-version: %v", err)
	}
}

// TestRunServesAndShutsDownCleanly starts the real binary entry point on an
// ephemeral port, makes a write, cancels the context as a SIGTERM would,
// and checks that run returns nil without leaking goroutines.
func TestRunServesAndShutsDownCleanly(t *testing.T) {
	testutil.CheckGoroutineLeaks(t)
	cfg := config{
		addr: "127.0.0.1:0", dataDir: t.TempDir(), syncMode: "never", logLevel: "error",
		requestTimeout: 2 * time.Second, shutdownTimeout: 2 * time.Second, maxBodyBytes: 1 << 20,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	var logs bytes.Buffer
	go func() { done <- run(ctx, cfg, &logs, ready) }()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}

	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Post("http://"+addr+"/v1/accounts", "application/json",
		strings.NewReader(`{"id":"a","currency":"USD"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after cancel")
	}

	// Restart on the same data directory and confirm the write survived.
	ctx2, cancel2 := context.WithCancel(context.Background())
	ready2 := make(chan string, 1)
	done2 := make(chan error, 1)
	go func() { done2 <- run(ctx2, cfg, io.Discard, ready2) }()
	addr = <-ready2
	resp, err = client.Get("http://" + addr + "/v1/accounts/a")
	if err != nil {
		cancel2()
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	client.CloseIdleConnections()
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("second run: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("account missing after restart: %d", resp.StatusCode)
	}
}

func TestRunFailsOnCorruptJournal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ledger.wal"), []byte("garbage!"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{addr: "127.0.0.1:0", dataDir: dir, syncMode: "never", logLevel: "error",
		requestTimeout: time.Second, shutdownTimeout: time.Second, maxBodyBytes: 1024}
	err := run(context.Background(), cfg, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "open journal") {
		t.Fatalf("err = %v", err)
	}
}
