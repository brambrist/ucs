package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"feanor/ucs"
	"feanor/ucs/embedded"
	"feanor/ucs/internal/logging"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func main() {
	logger := logging.New(os.Stderr, "ucsd", slog.LevelInfo)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], logger); err != nil {
		logger.Error("ucsd stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, logger *slog.Logger) error {
	if len(args) > 0 && args[0] == "agent" {
		return runAgent(ctx, args[1:], logger)
	}
	if len(args) == 0 || args[0] != "server" {
		return errors.New("usage: ucsd server|agent [flags]")
	}
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	address := flags.String("listen", "127.0.0.1:8080", "HTTP listen address")
	database := flags.String("database", "ucs", "MongoDB database")
	cert := flags.String("tls-cert", "", "TLS certificate file")
	key := flags.String("tls-key", "", "TLS key file")
	var scope ucs.Selector
	flags.StringVar(&scope.Application, "application", "", "application allowed by UCS_READ_TOKEN")
	flags.StringVar(&scope.Zone, "zone", "", "zone allowed by UCS_READ_TOKEN")
	flags.StringVar(&scope.Host, "host", "", "host allowed by UCS_READ_TOKEN")
	policy := ucs.DefaultReadPolicy()
	flags.DurationVar(&policy.Timeout, "read-timeout", policy.Timeout, "total read deadline")
	flags.DurationVar(&policy.AttemptTimeout, "read-attempt-timeout", policy.AttemptTimeout, "deadline per read attempt")
	flags.IntVar(&policy.MaxAttempts, "read-max-attempts", policy.MaxAttempts, "maximum attempts per read")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected server arguments")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	token, uri := os.Getenv("UCS_READ_TOKEN"), os.Getenv("UCS_MONGO_URI")
	if token == "" || uri == "" || *database == "" {
		return errors.New("set UCS_READ_TOKEN and UCS_MONGO_URI and specify a database")
	}
	host, _, err := net.SplitHostPort(*address)
	if err != nil {
		return err
	}
	if (*cert == "") != (*key == "") {
		return errors.New("both TLS certificate and key are required")
	}
	if *cert == "" && !net.ParseIP(host).IsLoopback() {
		return errors.New("TLS required outside a numeric loopback address")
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
	reader, err := embedded.OpenServer(ctx, client.Database(*database), embedded.Options{Policy: policy, Logger: logger})
	if err != nil {
		return errors.New("MongoDB reader warmup failed")
	}
	defer reader.Close()
	return serve(ctx, *address, *cert, *key, readHandler(reader, scope, token), policy.Timeout, logger)
}

func serve(ctx context.Context, address, cert, key string, handler http.Handler, timeout time.Duration, logger *slog.Logger) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: timeout + 5*time.Second, IdleTimeout: 60 * time.Second,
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
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer server.Close()
		return server.Shutdown(shutdown)
	}
}
