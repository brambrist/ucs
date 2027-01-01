// Command ucsd serves UCS configurations as a stand-alone read server or as a
// loopback or file agent, and maintains their MongoDB storage.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/brambrist/ucs/internal/buildinfo"
	"github.com/brambrist/ucs/internal/logging"
	"github.com/brambrist/ucs/internal/server"
)

func main() {
	logger := logging.New(os.Stderr, "ucsd", slog.LevelInfo)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The first signal cancels ctx and starts an orderly shutdown. Releasing
	// the notification at that moment restores the default signal behavior,
	// so a second signal terminates the process instead of waiting for a
	// shutdown that may be stuck.
	context.AfterFunc(ctx, stop)

	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if _, err := fmt.Println(buildinfo.Describe("ucsd")); err != nil {
			logger.Error("ucsd stopped", "error", fmt.Errorf("print version: %w", err))
			os.Exit(1)
		}

		return
	}

	if err := server.Run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, logger); err != nil {
		logger.Error("ucsd stopped", "error", err)
		os.Exit(1)
	}
}
