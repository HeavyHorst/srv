package main

import (
	"context"
	"golang.org/x/sys/unix"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	_ "tailscale.com/feature/condregister/oauthkey"

	"srv/internal/config"
	"srv/internal/hostbackup"
	"srv/internal/service"
)

func main() {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		slog.Error("disable core dumps", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		// A disconnected SSH reader must not bypass deferred Btrfs cleanup.
		ctx, cancel := signal.NotifyContext(ctx, syscall.SIGPIPE, syscall.SIGHUP)
		defer cancel()
		if err := hostbackup.Run(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			slog.Error("backup", "err", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	app, err := service.New(cfg, logger)
	if err != nil {
		logger.Error("init service", "err", err)
		os.Exit(1)
	}

	if err := app.Run(ctx); err != nil {
		logger.Error("service exited", "err", err)
		os.Exit(1)
	}
}
