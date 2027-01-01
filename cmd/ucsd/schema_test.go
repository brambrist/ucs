package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestServerSchema(t *testing.T) {
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set UCS_TEST_MONGO_URI to run replica-set integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("ucs_startup_" + bson.NewObjectID().Hex())
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := db.Drop(cleanup); err != nil {
			t.Error(err)
		}
		if err := client.Disconnect(cleanup); err != nil {
			t.Error(err)
		}
	}()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Setenv("UCS_MONGO_URI", uri)
	t.Setenv("UCS_SCHEMA_MONGO_URI", "")
	t.Setenv("UCS_READ_ALL_TOKEN", "reader")
	for _, key := range []string{"UCS_ADMIN_TOKEN", "UCS_READ_TOKEN", "UCS_BACKUP_TOKEN", "UCS_RESTORE_TOKEN"} {
		t.Setenv(key, "")
	}
	// An invalid listen port stops a successful startup before serving requests.
	var listenError *net.OpError
	args := []string{"server", "--database", db.Name(), "--listen", "127.0.0.1:invalid"}
	if err := run(ctx, args, logger); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("missing schema: %v", err)
	}
	if err := run(ctx, append(args, "--storage-setup"), logger); err == nil || !strings.Contains(err.Error(), "requires an admin") {
		t.Fatalf("setup without operator: %v", err)
	}
	t.Setenv("UCS_BACKUP_TOKEN", "backup")
	if err := run(ctx, append(args, "--storage-setup"), logger); err == nil || !strings.Contains(err.Error(), "UCS_SCHEMA_MONGO_URI") {
		t.Fatalf("setup without schema URI: %v", err)
	}
	t.Setenv("UCS_SCHEMA_MONGO_URI", uri)
	if err := run(ctx, append(args, "--storage-setup"), logger); err == nil || !errors.As(err, &listenError) {
		t.Fatalf("setup: %v", err)
	}
	if err := run(ctx, []string{"storage", "--database", db.Name(), "schema", "check"}, logger); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"storage", "migrate", "--database", db.Name(), "--config", "../../deploy/ucsd.yaml.example"}, logger); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UCS_SCHEMA_MONGO_URI", "")
	if err := run(ctx, args, logger); err == nil || !errors.As(err, &listenError) {
		t.Fatalf("data-only startup: %v", err)
	}
	ns := db.Collection("namespace")
	for _, version := range []any{1, "invalid"} {
		if _, err := ns.UpdateOne(ctx, bson.M{"_id": "schema"}, bson.M{"$set": bson.M{"version": version}}); err != nil {
			t.Fatal(err)
		}
		err := run(ctx, append(args, "--force-schema-override"), logger)
		if err == nil || errors.As(err, &listenError) != (version == 1) {
			t.Fatalf("override for version %v: %v", version, err)
		}
	}
	if err := driver.New(db).CheckSchema(ctx); err == nil {
		t.Fatal("override wrote a schema marker")
	}
}
