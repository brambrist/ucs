package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// storageSynopsis lists the storage maintenance commands in the usage text.
const storageSynopsis = "  ucsd storage [flags] migrate\n" +
	"  ucsd storage [flags] delete-scope SCOPE_ID"

const storageUsage = "usage: ucsd storage --database NAME migrate|delete-scope [scope-id]"

// deleteScopeTimeout bounds one scope deletion.
const deleteScopeTimeout = 5 * time.Second

func runStorage(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger) error {
	database, commands, err := parseStorageCommand(args, stdout, stderr)
	if err != nil {
		return err
	}

	uri := getenv("UCS_MONGO_URI")
	if uri == "" || database == "" {
		return errors.New("set UCS_MONGO_URI and specify a database")
	}

	storage, err := connectStorage(uri, database)
	if err != nil {
		return fmt.Errorf("initialize MongoDB client: %w", err)
	}
	defer disconnect(storage, logger)

	if err := setupStorage(ctx, storage); err != nil {
		return err
	}

	switch commands[0] {
	case "migrate":
		count, err := storage.MigrateLegacy(ctx)
		if err != nil {
			return fmt.Errorf("migration stopped after %d revisions: %w", count, err)
		}

		logger.Info("MongoDB revision migration complete", "revisions", count)
	case "delete-scope":
		work, cancel := context.WithTimeout(ctx, deleteScopeTimeout)
		defer cancel()

		if err := storage.DeleteScope(work, commands[1]); err != nil {
			return fmt.Errorf("delete scope %q: %w", commands[1], err)
		}
	}

	return nil
}

// parseStorageCommand parses the storage command line into the database and
// the maintenance command with its operand.
func parseStorageCommand(args []string, stdout, stderr io.Writer) (database string, commands []string, err error) {
	flags := newFlags("storage", storageSynopsis)
	flags.StringVar(&database, "database", "ucs", "MongoDB database")

	if err := parseFlags(flags, args, stdout, stderr); err != nil {
		return "", nil, err
	}

	if commands = flags.Args(); (len(commands) != 1 || commands[0] != "migrate") && (len(commands) != 2 || commands[0] != "delete-scope") {
		return "", nil, errors.New(storageUsage)
	}

	return database, commands, nil
}
