package server

import (
	"context"
	"flag"
	"io"
	"log/slog"

	"github.com/brambrist/ucs/internal/storagecli"
)

const storageSynopsis = "  ucsd storage [flags] schema apply|check\n" +
	"  ucsd storage [flags] migrate\n" +
	"  ucsd storage [flags] delete-scope SCOPE_ID"

func runStorage(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger) error {
	flags := newFlags("storage", storageSynopsis)
	shared, _ := registerServerFlags()

	return storagecli.Run(ctx, args, getenv, logger, flags, shared, func(f *flag.FlagSet, args []string) error {
		return parseFlags(f, args, stdout, stderr)
	}, true)
}
