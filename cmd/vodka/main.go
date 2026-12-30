// Command vodka is the VODka application: browse your own IPTV
// subscription and download selected items through a persistent queue.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"vodka"
	"vodka/internal/config"
	"vodka/internal/download"
	"vodka/internal/library"
	"vodka/internal/redact"
	"vodka/internal/server"
	"vodka/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vodka:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.Load(args)
	if err != nil {
		return err
	}

	// All log output passes through the redactor so credentials that
	// leak into URLs or errors never reach the log.
	red := redact.New()
	logger := slog.New(red.Handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel})))
	slog.SetDefault(logger)

	// Take the single-instance lock before touching the database: a
	// second copy must never create or migrate a database that is in
	// use (code review item 27).
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	release, err := acquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer release()

	// Remove leftover temporary playlist files from crashed runs; they
	// contain stream URLs with credentials (code review item 1).
	library.CleanupRefreshTemp(cfg.DataDir)

	db, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer db.Close()

	lib := library.New(db, red, logger)

	srv, err := server.New(cfg, logger, vodka.WebFS, lib, red)
	if err != nil {
		return err
	}
	engine, err := download.New(download.Options{
		DB: db, DownloadDir: cfg.DownloadDir, Redactor: red, Logger: logger,
		EventHandler: srv.EngineEventHandler(),
	})
	if err != nil {
		return err
	}
	srv.SetEngine(engine)
	if err := engine.Start(); err != nil {
		_ = engine.Close(context.Background())
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	}()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Listen, "data_dir", cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := engine.Close(ctx); err != nil {
			return fmt.Errorf("stop downloads: %w", err)
		}
		if err := srv.Shutdown(ctx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		logger.Info("stopped")
		return nil
	}
}

// acquireLock creates vodka.lock in the data folder so a second copy
// exits with a clear message. The lock is removed on clean exit; after
// a crash the stale file must be removed manually (see PROGRESS.md).
func acquireLock(dataDir string) (func(), error) {
	path := filepath.Join(dataDir, "vodka.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("another vodka instance is already using the data folder %s", dataDir)
		}
		return nil, fmt.Errorf("create lock file: %w", err)
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	f.Close()
	return func() { os.Remove(path) }, nil
}
