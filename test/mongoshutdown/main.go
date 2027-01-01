// Command mongoshutdown asks a MongoDB server to shut down through the
// shutdown admin command. make mongo-down runs it, so stopping the local test
// server needs neither mongosh nor Docker.
//
// The server never acknowledges the command: it closes the connection instead.
// The command therefore confirms first with hello that the server is reachable
// and ignores the transport error that follows the shutdown request. The
// caller confirms the shutdown by observing that the port closed.
//
// Usage: go run ./test/mongoshutdown [host:port] (default 127.0.0.1:27018)
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const timeout = 5 * time.Second

func main() {
	address := "127.0.0.1:27018"
	if len(os.Args) == 2 {
		address = os.Args[1]
	}

	if len(os.Args) > 2 {
		fmt.Fprintln(os.Stderr, "usage: mongoshutdown [host:port]")
		os.Exit(2)
	}

	if err := shutdown(address); err != nil {
		fmt.Fprintln(os.Stderr, "mongoshutdown:", err)
		os.Exit(1)
	}
}

func shutdown(address string) error {
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + address + "/?directConnection=true").
		SetConnectTimeout(timeout).SetServerSelectionTimeout(timeout))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	defer func() { _ = client.Disconnect(ctx) }()

	admin := client.Database("admin")
	if err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Err(); err != nil {
		return fmt.Errorf("no MongoDB server reachable at %s: %w", address, err)
	}

	_ = admin.RunCommand(ctx, bson.D{{Key: "shutdown", Value: 1}}).Err()

	return nil
}
