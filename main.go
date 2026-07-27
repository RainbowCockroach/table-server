// Command table-server is the ephemeral personal file drop described in the
// workspace DESIGN.md (§2). It is a single static binary: HTTP on localhost,
// SQLite metadata and file bytes under TABLE_DATA_DIR, TLS terminated upstream
// by Caddy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/RainbowCockroach/table-server/internal/api"
	"github.com/RainbowCockroach/table-server/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "table-server: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	if err := prepareDataDir(cfg.dataDir); err != nil {
		return err
	}

	st, err := store.Open(cfg.dataDir, store.Config{
		TTL:               cfg.ttl,
		StallTimeout:      cfg.stallTimeout,
		UploadIdleTimeout: cfg.uploadIdleTimeout,
	})
	if err != nil {
		return err
	}
	defer st.Close()

	swept, err := st.BootSweep(context.Background())
	if err != nil {
		return fmt.Errorf("boot sweep: %w", err)
	}
	logger.Info("boot sweep", "expired", swept.Expired, "idle_sessions", swept.IdleSessions, "orphans", swept.Orphans)

	handler := api.New(api.Config{
		APIKey:           cfg.apiKey,
		MaxFileSize:      cfg.maxFileSize,
		AuthThrottleBase: cfg.authThrottleBase,
		AuthThrottleMax:  cfg.authThrottleMax,
		TestFaults:       cfg.testFaults,
	}, st, logger)

	srv := &http.Server{
		Addr:    cfg.addr,
		Handler: handler,
		// Deliberately no ReadTimeout or WriteTimeout: multi-GB transfers
		// legitimately outlast any fixed deadline. Only headers are bounded.
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	logger.Info("starting",
		"addr", cfg.addr,
		"data_dir", cfg.dataDir,
		"ttl", cfg.ttl.String(),
		"sweep_interval", cfg.sweepInterval.String(),
		"stall_timeout", cfg.stallTimeout.String(),
		"upload_idle_timeout", cfg.uploadIdleTimeout.String(),
		"max_file_size", cfg.maxFileSize,
		"auth_throttle", cfg.authThrottleBase.String()+".."+cfg.authThrottleMax.String(),
		"test_faults", cfg.testFaults,
	)
	if cfg.testFaults {
		logger.Warn("test fault injection is ENABLED (X-Test-Drop-After honored) — never do this in production")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		runSweeper(ctx, st, cfg.sweepInterval, logger)
	}()
	// The listener-error return path never cancels ctx, so stop explicitly
	// before waiting; the deferred st.Close must not run mid-sweep.
	defer func() { stop(); <-sweepDone }()

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return <-errCh
}

func runSweeper(ctx context.Context, st *store.Store, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			res, err := st.Sweep(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("sweep failed", "error", err)
			}
			if !res.Empty() {
				logger.Info("sweep", "expired", res.Expired, "idle_sessions", res.IdleSessions)
			}
		}
	}
}

// prepareDataDir creates the layout from DESIGN §2: store/ for finalized
// files, tmp/ for upload sessions, table.db alongside them.
func prepareDataDir(dir string) error {
	for _, d := range []string{dir, filepath.Join(dir, "store"), filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("data dir: %w", err)
		}
	}
	return nil
}
