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

	"feanor/ucs/internal/appconfig"
	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type MongoFlags struct {
	Database         string
	MinPool, MaxPool uint64
	SkipTLSVerify    bool
}

func RegisterFlags(flags *flag.FlagSet) *MongoFlags {
	m := &MongoFlags{}
	flags.BoolVar(&m.SkipTLSVerify, "mongo-tls-skip-verify", false, "skip MongoDB certificate verification for tests")
	flags.Uint64Var(&m.MinPool, "mongo-min-pool-size", 0, "minimum MongoDB pool size")
	flags.Uint64Var(&m.MaxPool, "mongo-max-pool-size", 100, "maximum MongoDB pool size")
	flags.StringVar(&m.Database, "database", "ucs", "MongoDB database")
	return m
}

func (m *MongoFlags) WarnTLS(logger *slog.Logger) {
	if m.SkipTLSVerify {
		logger.Warn("MongoDB TLS certificate verification disabled")
	}
}

func (m *MongoFlags) Connect(settings *appconfig.Settings, credential string) (*mongo.Database, error) {
	uri := settings.Env(credential)
	if uri == "" || m.Database == "" {
		return nil, fmt.Errorf("set %s and specify a database", credential)
	}
	if m.MaxPool != 0 && m.MinPool > m.MaxPool {
		return nil, errors.New("minimum MongoDB pool size exceeds maximum")
	}
	opts := options.Client().ApplyURI(uri).SetRetryReads(false).SetMinPoolSize(m.MinPool).SetMaxPoolSize(m.MaxPool)
	if m.SkipTLSVerify {
		if opts.TLSConfig == nil {
			opts.SetTLSConfig(&tls.Config{})
		}
		opts.TLSConfig.InsecureSkipVerify = true
	} else if opts.TLSConfig != nil && opts.TLSConfig.InsecureSkipVerify {
		return nil, errors.New("MongoDB URI disables verification; use --mongo-tls-skip-verify for test environments")
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, errors.New("could not configure MongoDB client")
	}
	return client.Database(m.Database), nil
}

func Disconnect(db *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = db.Client().Disconnect(ctx)
}

func (m *MongoFlags) Schema(ctx context.Context, settings *appconfig.Settings, operation string) error {
	db, err := m.Connect(settings, "UCS_SCHEMA_MONGO_URI")
	if err != nil {
		return err
	}
	defer Disconnect(db)
	adapter := driver.New(db)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch operation {
	case "apply":
		return adapter.ApplySchema(ctx)
	case "check":
		return adapter.CheckSchema(ctx)
	default:
		return errors.New("usage: schema apply|check")
	}
}

func CheckStartup(ctx context.Context, adapter *driver.Adapter, force bool, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := adapter.CheckSchema(ctx)
	if force && (errors.Is(err, store.ErrSchemaMissing) || errors.Is(err, driver.ErrSchemaMismatch)) {
		logger.Warn("starting with --force-schema-override", "error", err)
		return nil
	}
	return err
}

func Run(ctx context.Context, args []string, logger *slog.Logger, storage bool, shared *flag.FlagSet) error {
	flags := flag.NewFlagSet("schema", flag.ContinueOnError)
	mongoFlags := RegisterFlags(flags)
	name := "ucsctl.yaml"
	if storage {
		name = "ucsd.yaml"
	}
	config := appconfig.ConfigFlag(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	commands := flags.Args()
	if storage && len(commands) > 0 && commands[0] == "schema" {
		storage = false
		if err := flags.Parse(commands[1:]); err != nil {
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
	if err := flags.Parse(commands[1:]); err != nil {
		return err
	}
	if operation == "delete-scope" {
		if flags.NArg() != 1 {
			return errors.New("usage: storage delete-scope SCOPE_ID")
		}
	} else if flags.NArg() != 0 {
		return errors.New("unexpected storage arguments")
	}
	credentials := []string{"UCS_SCHEMA_MONGO_URI"}
	if operation == "delete-scope" {
		credentials = []string{"UCS_MONGO_URI"}
	}
	if operation == "migrate" {
		credentials = append(credentials, "UCS_MONGO_URI")
	}
	settings, err := appconfig.ResolveShared(flags, shared, *config, name, credentials...)
	if err != nil {
		return err
	}
	settings.Options().Log(logger, operation)
	mongoFlags.WarnTLS(logger)
	if !storage {
		if err := mongoFlags.Schema(ctx, settings, operation); err != nil {
			return err
		}
		logger.Info("MongoDB schema "+operation+" complete", "version", driver.SchemaVersion)
		return nil
	}
	db, err := mongoFlags.Connect(settings, "UCS_MONGO_URI")
	if err != nil {
		return err
	}
	defer Disconnect(db)
	adapter := driver.New(db)
	switch operation {
	case "migrate":
		if err := mongoFlags.Schema(ctx, settings, "apply"); err != nil {
			return err
		}
		count, err := adapter.MigrateLegacy(ctx)
		if err != nil {
			return fmt.Errorf("migration stopped after %d revisions: %w", count, err)
		}
		logger.Info("MongoDB revision migration complete", "revisions", count)
	case "delete-scope":
		if err := CheckStartup(ctx, adapter, false, logger); err != nil {
			return err
		}
		work, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return adapter.DeleteScope(work, flags.Arg(0))
	}
	return nil
}
