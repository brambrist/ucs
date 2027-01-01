// Package storagecli provides MongoDB operations shared by UCS commands.
package storagecli

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs/internal/appconfig"
	"github.com/brambrist/ucs/internal/store/driver"
)

// MongoFlags holds the non-secret connection settings shared by UCS commands.
type MongoFlags struct {
	Database         string
	MinPool, MaxPool uint64
	SkipTLSVerify    bool
}

// RegisterFlags binds MongoDB connection flags and their defaults.
func RegisterFlags(flags *flag.FlagSet) *MongoFlags {
	m := &MongoFlags{}
	flags.BoolVar(&m.SkipTLSVerify, "mongo-tls-skip-verify", false, "skip MongoDB certificate verification for tests")
	flags.Uint64Var(&m.MinPool, "mongo-min-pool-size", 0, "minimum MongoDB pool size")
	flags.Uint64Var(&m.MaxPool, "mongo-max-pool-size", 100, "maximum MongoDB pool size")
	flags.StringVar(&m.Database, "database", "ucs", "MongoDB database")

	return m
}

// WarnTLS reports the test-only certificate bypass.
func (m *MongoFlags) WarnTLS(logger *slog.Logger) {
	if m.SkipTLSVerify {
		logger.Warn("MongoDB TLS certificate verification disabled")
	}
}

// Validate checks the pool limits and database name before connecting.
func (m *MongoFlags) Validate() error {
	if m.Database == "" {
		return errors.New("specify a database")
	}

	if m.MaxPool != 0 && m.MinPool > m.MaxPool {
		return errors.New("minimum MongoDB pool size exceeds maximum")
	}

	return nil
}

// Connect opens one client with the supplied URI and the validated settings.
func (m *MongoFlags) Connect(uri string) (*mongo.Database, error) {
	opts := options.Client().ApplyURI(uri).SetRetryReads(false).SetMinPoolSize(m.MinPool).SetMaxPoolSize(m.MaxPool)
	if m.SkipTLSVerify {
		if opts.TLSConfig == nil {
			opts.SetTLSConfig(&tls.Config{})
		}

		opts.TLSConfig.InsecureSkipVerify = true //nolint:gosec // explicit test-only flag on a fresh client
	} else if opts.TLSConfig != nil && opts.TLSConfig.InsecureSkipVerify {
		return nil, errors.New("MongoDB URI disables verification; use --mongo-tls-skip-verify for test environments")
	}

	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, fmt.Errorf("configure MongoDB client: %w", err)
	}

	return client.Database(m.Database), nil
}

func disconnect(db *mongo.Database, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.Client().Disconnect(ctx); err != nil {
		logger.Error("disconnect MongoDB client", "error", err)
	}
}

// Schema runs a bounded operation with the schema administrator's connection.
func (m *MongoFlags) Schema(ctx context.Context, uri, operation string, logger *slog.Logger) error {
	if uri == "" {
		return errors.New("set UCS_SCHEMA_MONGO_URI")
	}

	db, err := m.Connect(uri)
	if err != nil {
		return err
	}
	defer disconnect(db, logger)

	adapter := driver.New(db)

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if operation == "apply" {
		return adapter.ApplySchema(ctx)
	}

	return adapter.CheckSchema(ctx)
}

// Run parses a storage command using its caller's help and error handling.
func Run(ctx context.Context, args []string, getenv func(string) string, logger *slog.Logger, flags, shared *flag.FlagSet, parse func(*flag.FlagSet, []string) error, storage bool) error {
	mongoFlags := RegisterFlags(flags)
	appconfig.ConfigFlag(flags)

	name := "ucsctl.yaml"
	if storage {
		name = "ucsd.yaml"
	}

	if err := parse(flags, args); err != nil {
		return err
	}

	commands := flags.Args()
	if storage && len(commands) > 0 && commands[0] == "schema" {
		storage = false

		if err := parse(flags, commands[1:]); err != nil {
			return err
		}

		commands = flags.Args()
	}

	if len(commands) == 0 {
		return errors.New("expected a storage operation")
	}

	operation := commands[0]
	if !storage && operation != "apply" && operation != "check" {
		return errors.New("usage: schema apply|check")
	}

	if storage && operation != "migrate" && operation != "delete-scope" {
		return errors.New("usage: storage schema apply|check, migrate or delete-scope SCOPE_ID")
	}

	if err := parse(flags, commands[1:]); err != nil {
		return err
	}

	if operation == "delete-scope" {
		if flags.NArg() != 1 {
			return errors.New("usage: storage delete-scope SCOPE_ID")
		}
	} else if flags.NArg() != 0 {
		return errors.New("unexpected storage arguments")
	}

	opts, err := appconfig.Resolve(flags, shared, name)
	if err != nil {
		return err
	}

	if err := mongoFlags.Validate(); err != nil {
		return err
	}

	if storage && getenv("UCS_MONGO_URI") == "" {
		return errors.New("set UCS_MONGO_URI and specify a database")
	}

	opts.Credentials(getenv, "UCS_MONGO_URI", "UCS_SCHEMA_MONGO_URI")
	opts.Log(logger, operation)
	mongoFlags.WarnTLS(logger)

	if !storage {
		if err := mongoFlags.Schema(ctx, getenv("UCS_SCHEMA_MONGO_URI"), operation, logger); err != nil {
			return fmt.Errorf("MongoDB schema %s: %w", operation, err)
		}

		logger.Info("MongoDB schema "+operation+" complete", "version", driver.SchemaVersion)

		return nil
	}

	db, err := mongoFlags.Connect(getenv("UCS_MONGO_URI"))
	if err != nil {
		return err
	}
	defer disconnect(db, logger)

	adapter := driver.New(db)

	if operation == "migrate" {
		if err := mongoFlags.Schema(ctx, getenv("UCS_SCHEMA_MONGO_URI"), "apply", logger); err != nil {
			return fmt.Errorf("initialize MongoDB storage: %w", err)
		}

		count, err := adapter.MigrateLegacy(ctx)
		if err != nil {
			return fmt.Errorf("migration stopped after %d revisions: %w", count, err)
		}

		logger.Info("MongoDB revision migration complete", "revisions", count)

		return nil
	}

	work, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := adapter.CheckSchema(work); err != nil {
		return fmt.Errorf("check MongoDB schema: %w", err)
	}

	if err := adapter.DeleteScope(work, flags.Arg(0)); err != nil {
		return fmt.Errorf("delete scope %q: %w", flags.Arg(0), err)
	}

	return nil
}
