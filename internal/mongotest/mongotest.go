// Package mongotest provides the MongoDB replica set that integration tests
// run against, in the spirit of net/http/httptest.
//
// Connect returns a client for the replica set named by UCS_TEST_MONGO_URI and
// skips the test when the variable is unset. Against a fresh mongod started
// with --replSet it initiates the replica set itself and waits for a writable
// primary, so neither a local run nor a CI service container needs a separate
// rs.initiate step. Database returns a scratch database that is dropped when
// the test ends. See test/README.md for how to run the suite.
package mongotest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	uriEnv         = "UCS_TEST_MONGO_URI"
	failpointsEnv  = "UCS_TEST_MONGO_FAILPOINTS"
	defaultSetName = "ucs-test"

	connectTimeout = 10 * time.Second
	primaryTimeout = 30 * time.Second
	cleanupTimeout = 5 * time.Second
	pollInterval   = 100 * time.Millisecond
)

// Option adjusts the client options before connecting. The connection string is
// applied first, so an Option overrides it.
type Option func(*options.ClientOptions)

// RetryReads enables or disables the driver's automatic read retries. UCS
// readers own retries themselves and disable them.
func RetryReads(enabled bool) Option {
	return func(o *options.ClientOptions) { o.SetRetryReads(enabled) }
}

// AppName labels every command the client sends, so a fail point can target
// this client alone.
func AppName(name string) Option {
	return func(o *options.ClientOptions) { o.SetAppName(name) }
}

// Monitor observes every command the client sends.
func Monitor(monitor *event.CommandMonitor) Option {
	return func(o *options.ClientOptions) { o.SetMonitor(monitor) }
}

// Connect returns a client for the test replica set and disconnects it when t
// finishes. It skips t when UCS_TEST_MONGO_URI is unset. Against a server that
// has no replica set yet, Connect initiates one and waits for a writable
// primary. Options are applied on top of the connection string.
func Connect(t testing.TB, configure ...Option) *mongo.Client {
	t.Helper()

	uri := os.Getenv(uriEnv)
	if uri == "" {
		t.Skip("set " + uriEnv + " to run integration tests against a MongoDB replica set; see test/README.md")
	}

	opts, err := clientOptions(uri, configure)
	if err != nil {
		t.Fatalf("mongotest: %s: %v", uriEnv, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), primaryTimeout)
	err = ensurePrimary(ctx, uri, opts)

	cancel()

	if err != nil {
		t.Fatalf("mongotest: replica set at %s: %v (start one with `make mongo-up`; see test/README.md)", strings.Join(opts.Hosts, ", "), err)
	}

	client, err := mongo.Connect(opts)
	if err != nil {
		t.Fatalf("mongotest: connect to %s: %v", strings.Join(opts.Hosts, ", "), err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()

		if err := client.Disconnect(ctx); err != nil {
			t.Errorf("mongotest: disconnect from %s: %v", strings.Join(opts.Hosts, ", "), err)
		}
	})

	ctx, cancel = context.WithTimeout(t.Context(), connectTimeout)
	defer cancel()

	if err := client.Ping(ctx, readpref.Primary()); err != nil {
		t.Fatalf("mongotest: reach the primary at %s: %v", strings.Join(opts.Hosts, ", "), err)
	}

	return client
}

// Database returns a scratch database with a unique name on client and drops
// it when t finishes. Give every test its own database so packages that run in
// parallel never share state.
func Database(t testing.TB, client *mongo.Client, prefix string) *mongo.Database {
	t.Helper()

	db := client.Database(prefix + "_" + bson.NewObjectID().Hex())

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()

		if err := db.Drop(ctx); err != nil {
			t.Errorf("mongotest: drop %s: %v", db.Name(), err)
		}
	})

	return db
}

// Failpoints reports whether UCS_TEST_MONGO_FAILPOINTS=1. The variable marks
// the instance as disposable and started with enableTestCommands=1, which lets
// tests configure fail points.
func Failpoints(t testing.TB) bool {
	t.Helper()
	return os.Getenv(failpointsEnv) == "1"
}

func clientOptions(uri string, configure []Option) (*options.ClientOptions, error) {
	opts := options.Client().ApplyURI(uri)
	for _, option := range configure {
		option(opts)
	}

	if err := opts.Validate(); err != nil {
		return nil, err
	}

	return opts, nil
}

// ensurePrimary initiates the replica set when the first host has none, then
// waits for a writable primary. It probes through a direct connection, because
// a client configured for the replica set cannot select a server before the set
// exists.
func ensurePrimary(ctx context.Context, uri string, opts *options.ClientOptions) error {
	if strings.HasPrefix(uri, "mongodb+srv://") {
		return nil // A discovered cluster is already initiated, and direct connections reject SRV URIs.
	}

	name, host := defaultSetName, opts.Hosts[0]
	if opts.ReplicaSet != nil && *opts.ReplicaSet != "" {
		name = *opts.ReplicaSet
	}
	// The probe keeps the URI's credentials and TLS settings but drops its
	// replica-set name: with a name set, the driver removes a direct server
	// that reports no set, which is exactly the uninitiated member.
	probe, err := mongo.Connect(options.Client().ApplyURI(uri).SetReplicaSet("").SetHosts(opts.Hosts[:1]).SetDirect(true))
	if err != nil {
		return err
	}

	shutdown, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	defer func() { _ = probe.Disconnect(shutdown) }()

	admin := probe.Database("admin")
	hello := func(ctx context.Context) (replicaSetState, error) {
		var state replicaSetState

		err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&state)

		return state, err
	}
	initiate := func(ctx context.Context) error {
		err := admin.RunCommand(ctx, bson.D{{Key: "replSetInitiate", Value: bson.M{
			"_id": name, "members": []bson.M{{"_id": 0, "host": member(host)}},
		}}}).Err()
		if alreadyInitialized(err) {
			return nil
		}

		return err
	}

	return awaitPrimary(ctx, name, hello, initiate, pollInterval)
}

// member is the replica-set member address for a connection-string host: the
// name "localhost" and the host's port, or MongoDB's default port.
func member(host string) string {
	_, port, err := net.SplitHostPort(host)
	if err != nil || port == "" {
		port = "27017"
	}

	return net.JoinHostPort("localhost", port)
}

type replicaSetState struct {
	SetName           string `bson:"setName"`
	IsWritablePrimary bool   `bson:"isWritablePrimary"`
}

// alreadyInitialized reports the AlreadyInitialized reply, which means another
// process created the set concurrently.
func alreadyInitialized(err error) bool {
	var server mongo.ServerError
	return errors.As(err, &server) && server.HasErrorCode(23)
}

// awaitPrimary polls hello until the member is the writable primary of the
// replica set name, initiating the set first when the member reports none.
// It gives up when ctx ends.
func awaitPrimary(ctx context.Context, name string, hello func(context.Context) (replicaSetState, error), initiate func(context.Context) error, poll time.Duration) error {
	state, err := hello(ctx)
	if err != nil {
		return fmt.Errorf("hello: %w", err)
	}

	if state.SetName == "" {
		if err := initiate(ctx); err != nil {
			return fmt.Errorf("initiate replica set: %w", err)
		}
	}

	for {
		if state.SetName != "" && state.SetName != name {
			return fmt.Errorf("the server belongs to replica set %q, but the connection string names %q", state.SetName, name)
		}

		if state.SetName == name && state.IsWritablePrimary {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for a writable primary: %w", ctx.Err())
		case <-time.After(poll):
		}

		if state, err = hello(ctx); err != nil {
			return fmt.Errorf("hello: %w", err)
		}
	}
}
