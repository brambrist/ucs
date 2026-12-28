// Command ucsctl administers UCS through the administration API: it uploads
// and downloads application source, and backs up or restores the MongoDB
// namespace.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/brambrist/ucs/internal/cli"
	"github.com/brambrist/ucs/internal/logging"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := logging.New(os.Stderr, "ucsctl", slog.LevelInfo)
	if err := cli.Run(ctx, os.Args[1:], os.Getenv, os.Stdout, logger); err != nil {
		logger.Error("command failed", "error", err)
		os.Exit(1)
	}
}
