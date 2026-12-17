// Command turborepo-cache is a self-hosted Turborepo remote cache.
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
	"syscall"
	"time"

	"github.com/CoderPush/turborepo-cache/internal/auth"
	"github.com/CoderPush/turborepo-cache/internal/config"
	"github.com/CoderPush/turborepo-cache/internal/httpapi"
	"github.com/CoderPush/turborepo-cache/internal/storage/disk"
)

// version is set by -ldflags "-X main.version=<tag>".
// Release builds pass the git tag. Other builds stay "dev".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "turborepo-cache: unexpected arguments\n")
		os.Exit(2)
	}
	if *showVersion {
		fmt.Printf("turborepo-cache %s\n", version)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "turborepo-cache: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	log.Info("startup", "version", version)

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	authn, err := auth.New(cfg.MainToken, cfg.SharedToken)
	if err != nil {
		return err
	}
	store, err := disk.Open(cfg.Dir)
	if err != nil {
		return err
	}
	api := httpapi.New(store, authn, httpapi.Options{
		MaxArtifactBytes: cfg.MaxArtifactBytes,
		MaxBytes:         cfg.MaxBytes,
		RequireTag:       cfg.RequireTag,
	}, log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.EvictInterval > 0 && cfg.MaxBytes >= 0 {
		ticks := time.NewTicker(cfg.EvictInterval)
		defer ticks.Stop()
		go api.RunEviction(ctx, ticks.C)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("listen", "addr", cfg.Addr, "dir", cfg.Dir, "requireTag", cfg.RequireTag, "maxBytes", cfg.MaxBytes, "version", version)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		err := <-errCh
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
