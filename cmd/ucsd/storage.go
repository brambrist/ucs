package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/store/mongo/driver"
)

func runStorage(ctx context.Context, args []string, logger *slog.Logger) error {
	flags := flag.NewFlagSet("storage", flag.ContinueOnError)
	database := flags.String("database", "ucs", "MongoDB database")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	commands := flags.Args()
	if !(len(commands) == 1 && commands[0] == "migrate") &&
		!(len(commands) == 2 && commands[0] == "delete-scope") {
		return errors.New("usage: ucsd storage --database NAME migrate|delete-scope [scope-id]")
	}
	uri := os.Getenv("UCS_MONGO_URI")
	if uri == "" || *database == "" {
		return errors.New("set UCS_MONGO_URI and specify a database")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetRetryReads(false))
	if err != nil {
		return errors.New("could not configure MongoDB client")
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Disconnect(shutdown)
	}()
	adapter := driver.New(client.Database(*database))
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = adapter.Setup(setup)
	cancel()
	if err != nil {
		return fmt.Errorf("initialize MongoDB storage: %w", err)
	}
	switch commands[0] {
	case "migrate":
		count, err := adapter.MigrateLegacy(ctx)
		if err != nil {
			return fmt.Errorf("migration stopped after %d revisions: %w", count, err)
		}
		logger.Info("MongoDB revision migration complete", "revisions", count)
	case "delete-scope":
		work, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := adapter.DeleteScope(work, commands[1]); err != nil {
			return err
		}
	}
	return nil
}
