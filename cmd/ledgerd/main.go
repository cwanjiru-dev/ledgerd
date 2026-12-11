// Command ledgerd runs the ledger HTTP service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/httpapi"
	"github.com/cwanjiru-dev/ledgerd/internal/ledger"
	"github.com/cwanjiru-dev/ledgerd/internal/wal"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

type config struct {
	addr            string
	dataDir         string
	syncMode        string
	logLevel        string
	requestTimeout  time.Duration
	shutdownTimeout time.Duration
	maxBodyBytes    int64
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("ledgerd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c config
	fs.StringVar(&c.addr, "addr", envOr("LEDGERD_ADDR", "127.0.0.1:8080"), "listen address")
	fs.StringVar(&c.dataDir, "data-dir", envOr("LEDGERD_DATA_DIR", "./data"), "directory for the write-ahead log")
	fs.StringVar(&c.syncMode, "sync", envOr("LEDGERD_SYNC", "always"), "fsync policy: always|never")
	fs.StringVar(&c.logLevel, "log-level", envOr("LEDGERD_LOG_LEVEL", "info"), "debug|info|warn|error")
	fs.DurationVar(&c.requestTimeout, "request-timeout", 10*time.Second, "per-request deadline")
	fs.DurationVar(&c.shutdownTimeout, "shutdown-timeout", 15*time.Second, "grace period for in-flight requests")
	fs.Int64Var(&c.maxBodyBytes, "max-body-bytes", 1<<20, "maximum JSON request body size")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if *showVersion {
		fmt.Fprintln(stderr, "ledgerd", version)
		return config{}, flag.ErrHelp
	}
	if c.syncMode != "always" && c.syncMode != "never" {
		return config{}, fmt.Errorf("invalid -sync %q: want always or never", c.syncMode)
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(c.logLevel)); err != nil {
		return config{}, fmt.Errorf("invalid -log-level: %w", err)
	}
	if c.requestTimeout <= 0 || c.shutdownTimeout <= 0 || c.maxBodyBytes <= 0 {
		return config{}, errors.New("timeouts and -max-body-bytes must be positive")
	}
	return c, nil
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := parseFlags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ledgerd:", err)
		os.Exit(2)
	}
	if err := run(ctx, cfg, os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, "ledgerd:", err)
		os.Exit(1)
	}
}

// run serves until ctx is canceled, then shuts down gracefully. If ready is
// non-nil it receives the bound listen address once the server accepts
// connections (used by tests that listen on port 0).
func run(ctx context.Context, cfg config, logOut io.Writer, ready chan<- string) (err error) {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.logLevel))
	logger := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: lvl}))

	if err := os.MkdirAll(cfg.dataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	policy := wal.SyncEveryAppend
	if cfg.syncMode == "never" {
		policy = wal.SyncNever
		logger.Warn("fsync disabled: acknowledged writes can be lost on power failure")
	}
	walPath := filepath.Join(cfg.dataDir, "ledger.wal")
	log, err := wal.Open(walPath, wal.Options{Sync: policy})
	if err != nil {
		return fmt.Errorf("open journal: %w", err)
	}
	defer func() {
		if cerr := log.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close journal: %w", cerr)
		}
	}()
	if rec := log.Recovery(); rec.TruncatedBytes > 0 {
		logger.Warn("recovered torn journal tail", "path", walPath, "truncated_bytes", rec.TruncatedBytes)
	}

	start := time.Now()
	eng, err := ledger.Open(ctx, log, ledger.Options{})
	if err != nil {
		return fmt.Errorf("replay journal: %w", err)
	}
	st := eng.Stats()
	logger.Info("ledger ready", "version", version, "accounts", st.Accounts,
		"transactions", st.Transactions, "replay", time.Since(start))

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler: httpapi.New(eng, httpapi.Options{
			Logger:         logger,
			MaxBodyBytes:   cfg.maxBodyBytes,
			RequestTimeout: cfg.requestTimeout,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       cfg.requestTimeout + 5*time.Second,
		WriteTimeout:      cfg.requestTimeout + 5*time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	logger.Info("listening", "addr", ln.Addr().String())
	if ready != nil {
		ready <- ln.Addr().String()
	}

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	logger.Info("shutting down", "grace", cfg.shutdownTimeout)
	// ctx is already canceled; keep its values but not its cancellation.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		<-serveErr
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	// Serve returns ErrServerClosed promptly after Shutdown; wait for it so
	// the goroutine never outlives run.
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	logger.Info("stopped")
	return nil
}
