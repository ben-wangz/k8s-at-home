package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os/signal"
	"syscall"
	"time"

	"registry-hub/internal/app"
	"registry-hub/internal/config"
)

func migrateState(arguments []string) error {
	flags := flag.NewFlagSet("migrate-state", flag.ContinueOnError)
	timeout := flags.Duration("timeout", time.Hour, "maximum import and verification time")
	offline := flags.Bool("offline", false, "confirm the source backend and all state writers are stopped")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if !*offline || *timeout <= 0 || flags.NArg() != 0 {
		return errors.New("migrate-state requires --offline and a positive timeout")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	signals, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signals, *timeout)
	defer cancel()
	result, err := app.MigrateState(ctx, cfg)
	if err == nil {
		slog.Info("state import verified", "objects", result.Objects, "bytes", result.Bytes)
	}
	return err
}
