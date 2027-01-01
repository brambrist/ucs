package main

import (
	"context"
	"errors"
	"feanor/ucs/internal/storagecli"
	"flag"
	"log/slog"
)

func runStorage(ctx context.Context, args []string, logger *slog.Logger) error {
	shared := flag.NewFlagSet("server", flag.ContinueOnError)
	registerServerFlags(shared)
	err := storagecli.Run(ctx, args, logger, true, shared)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}
