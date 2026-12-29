// Package server implements the ucsd commands: the stand-alone read server,
// the loopback and file agents, and MongoDB storage maintenance. Run is the
// entry point; the ucsd command only adds process concerns such as signal
// handling, the version flag and the exit code.
package server

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
)

// Timeouts of the listener and of the storage lifecycle. Every write route
// extends its own deadline, so WriteTimeout only has to cover a read plus the
// margin of writing its response.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeMargin       = 5 * time.Second
	idleTimeout       = 60 * time.Second
	setupTimeout      = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
	disconnectTimeout = 5 * time.Second
	publishTimeout    = 5 * time.Second
)

// usage summarizes the ucsd commands; each command's flags are listed by
// "ucsd COMMAND --help".
const usage = `Usage:
  ucsd server [flags]     serve configurations over HTTP
  ucsd agent [flags]      run the loopback or file agent
  ucsd storage [flags]    maintain MongoDB storage

Run "ucsd COMMAND --help" for the flags of a command.
`

// Run dispatches the ucsd command line and blocks until the command finishes
// or ctx is canceled. args excludes the program name, getenv resolves the
// process environment, stdout receives usage, stderr receives flag errors and
// their usage, and logger receives diagnostics. Run returns nil when a command
// prints help or completes, and an error for every failure; the caller decides
// the exit code.
func Run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger) error {
	if len(args) == 0 || (len(args) == 1 && slices.Contains([]string{"help", "--help", "-h"}, args[0])) {
		_, err := io.WriteString(stdout, usage)
		return err
	}

	rest := args[1:]

	var err error

	switch args[0] {
	case "agent":
		err = runAgent(ctx, rest, getenv, stdout, stderr, logger)
	case "storage":
		err = runStorage(ctx, rest, getenv, stdout, stderr, logger)
	case "server":
		err = runServer(ctx, rest, getenv, stdout, stderr, logger)
	default:
		return fmt.Errorf("unknown command %q; see ucsd --help", args[0])
	}

	if errors.Is(err, errHelp) {
		return nil
	}

	return err
}

// errHelp reports that a help request was answered with usage and that the
// command has nothing else to do.
var errHelp = errors.New("help requested")

// newFlags creates the flag set of one ucsd command. Its usage text starts
// with the command's synopsis, so that --help documents the command line and
// not only the flags.
func newFlags(command, synopsis string) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(flags.Output(), "Usage of ucsd %s:\n\n%s\nFlags:\n", command, synopsis)
		flags.PrintDefaults()
	}

	return flags
}

// parseFlags parses args with flags and routes what the flag package prints:
// help to stdout, and an error together with its usage to stderr. A help
// request returns errHelp after printing, so the command stops there; any
// other error is returned unwrapped.
func parseFlags(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) error {
	var output bytes.Buffer
	flags.SetOutput(&output)

	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		if _, err = output.WriteTo(stdout); err != nil {
			return fmt.Errorf("print usage: %w", err)
		}

		return errHelp
	}

	if _, writeErr := output.WriteTo(stderr); writeErr != nil {
		return errors.Join(err, writeErr)
	}

	return err
}

func runServer(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger) error {
	return startServer(ctx, args, getenv, stdout, stderr, logger, serverDeps{
		connect: func(uri, database string) (storageBackend, error) { return connectStorage(uri, database) },
		warm:    warmReader,
	})
}

// storageBackend is the connected MongoDB storage a server runs on: its
// setup, the revision repository, the namespace archive and the database the
// read cache is warmed from.
type storageBackend interface {
	store.Transactions
	admin.ArchiveStore
	Setup(ctx context.Context) error
	Database() *mongo.Database
	Disconnect(ctx context.Context) error
}

// serverReader is the read cache behind the read route.
type serverReader interface {
	ucs.Reader
	Ready() bool
	Close()
}

var (
	_ storageBackend = (*mongoBackend)(nil)
	_ serverReader   = (*embedded.Reader)(nil)
)

// serverDeps are the MongoDB entry points of the server. Production code
// passes the real ones; tests substitute fakes to prove that validation runs
// before anything connects, and to exercise the startup failures without a
// replica set.
type serverDeps struct {
	// connect opens the client and binds the storage to the database.
	connect func(uri, database string) (storageBackend, error)
	// warm opens the read cache over the database and warms it before returning.
	warm func(ctx context.Context, db *mongo.Database, opts embedded.Options) (serverReader, error)
}

// startServer validates the command line, then connects MongoDB, opens the
// read cache, assembles the handler and serves until ctx ends. Nothing is
// contacted before parseServerConfig has accepted every flag and credential.
func startServer(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger, deps serverDeps) error {
	config, err := parseServerConfig(args, getenv, stdout, stderr)
	if err != nil {
		return err
	}

	storage, err := deps.connect(config.uri, config.database)
	if err != nil {
		return fmt.Errorf("initialize MongoDB client: %w", err)
	}
	defer disconnect(storage, logger)

	if config.writes() {
		if err := setupStorage(ctx, storage); err != nil {
			return err
		}
	}

	reader, err := deps.warm(ctx, storage.Database(), embedded.Options{Policy: config.policy, Logger: logger})
	if err != nil {
		return fmt.Errorf("open MongoDB reader: %w", err)
	}
	defer reader.Close()

	handler, err := config.handler(storage, reader)
	if err != nil {
		return err
	}

	return serve(ctx, config.address, config.certFile, config.keyFile, handler, config.policy.Timeout, logger)
}

// connectStorage opens the MongoDB client, without contacting it, and binds
// the storage adapter to the database.
func connectStorage(uri, database string) (*mongoBackend, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetRetryReads(false))
	if err != nil {
		return nil, err
	}

	db := client.Database(database)

	return &mongoBackend{client: client, db: db, Adapter: driver.New(db)}, nil
}

// mongoBackend is storageBackend over one MongoDB client.
type mongoBackend struct {
	client *mongo.Client
	db     *mongo.Database
	*driver.Adapter
}

func (b *mongoBackend) Database() *mongo.Database { return b.db }

func (b *mongoBackend) Disconnect(ctx context.Context) error { return b.client.Disconnect(ctx) }

// warmReader opens and warms the server-side read cache.
func warmReader(ctx context.Context, db *mongo.Database, opts embedded.Options) (serverReader, error) {
	return embedded.OpenServer(ctx, db, opts)
}

// setupStorage creates the collections and indexes the storage needs. It
// needs privileges a read-only client does not have, so it runs only for a
// server that writes.
func setupStorage(ctx context.Context, storage storageBackend) error {
	setup, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()

	if err := storage.Setup(setup); err != nil {
		return fmt.Errorf("initialize MongoDB storage: %w", err)
	}

	return nil
}

// disconnect releases the MongoDB client, logging a failure that would
// otherwise be lost on the way out.
func disconnect(storage storageBackend, logger *slog.Logger) {
	shutdown, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
	defer cancel()

	if err := storage.Disconnect(shutdown); err != nil {
		logger.Error("disconnect MongoDB client", "error", err)
	}
}

// serve listens on address and serves handler until ctx ends, then drains the
// connections within a bounded shutdown. A TLS certificate and key enable TLS.
func serve(ctx context.Context, address, cert, key string, handler http.Handler, timeout time.Duration, logger *slog.Logger) error {
	var listen net.ListenConfig

	listener, err := listen.Listen(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}

	defer func() { _ = listener.Close() }()

	server := &http.Server{
		Handler: handler, ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout,
		WriteTimeout: timeout + writeMargin, IdleTimeout: idleTimeout,
	}
	finished := make(chan error, 1)

	go func() {
		if cert != "" {
			finished <- server.ServeTLS(listener, cert, key)
			return
		}

		finished <- server.Serve(listener)
	}()

	logger.Info("UCS listener started", "address", listener.Addr().String())

	select {
	case err := <-finished:
		return fmt.Errorf("serve UCS: %w", err)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		// Shutdown drains the listeners and idle connections; Close only forces
		// out any connection that is still active when the shutdown times out.
		defer func() { _ = server.Close() }()

		if err := server.Shutdown(shutdown); err != nil {
			return fmt.Errorf("shutdown UCS listener: %w", err)
		}

		return nil
	}
}
