package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/buildinfo"
	"github.com/brambrist/ucs/internal/logging"
	store "github.com/brambrist/ucs/internal/store/mongo"
	"github.com/brambrist/ucs/internal/store/mongo/driver"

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
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Println(buildinfo.Describe("ucsd"))
		return err
	}
	if len(args) > 0 && args[0] == "agent" {
		return runAgent(ctx, args[1:], logger)
	}
	if len(args) > 0 && args[0] == "storage" {
		return runStorage(ctx, args[1:], logger)
	}
	if len(args) == 0 || args[0] != "server" {
		return errors.New("usage: ucsd server|agent|storage [flags]")
	}
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	address := flags.String("listen", "127.0.0.1:8080", "HTTP listen address")
	database := flags.String("database", "ucs", "MongoDB database")
	cert := flags.String("tls-cert", "", "TLS certificate file")
	key := flags.String("tls-key", "", "TLS key file")
	adminApp := flags.String("admin-application", "", "application the source administrator can access")
	adminGrants := flags.String("admin-override-grants", "", "JSON file of exact override grants for the configured operator")
	adminActor := flags.String("admin-actor", "", "source administrator identity recorded in revisions")
	retention := flags.Int64("retention", 20, "number of revisions retained per application on publication")
	var scope ucs.Selector
	readSelectors := flags.String("read-selectors", "", "JSON file of exact selectors allowed by UCS_READ_TOKEN")
	flags.StringVar(&scope.Application, "application", "", "application allowed by UCS_READ_TOKEN")
	flags.StringVar(&scope.DC, "dc", "", "data center allowed by UCS_READ_TOKEN")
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
	token, uri := os.Getenv("UCS_READ_TOKEN"), os.Getenv("UCS_MONGO_URI")
	allToken := os.Getenv("UCS_READ_ALL_TOKEN")
	if token == "" && allToken == "" {
		return errors.New("set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access")
	}
	if uri == "" || *database == "" {
		return errors.New("set UCS_MONGO_URI and specify a database")
	}
	var scopes map[ucs.Selector]struct{}
	switch {
	case allToken != "":
		if token != "" || *readSelectors != "" || scope != (ucs.Selector{}) {
			return errors.New("UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags")
		}
		token = allToken
	case *readSelectors != "":
		if scope != (ucs.Selector{}) {
			return errors.New("read-selectors cannot be combined with application, dc, zone or host")
		}
		var err error
		scopes, err = readSelectorGrants(*readSelectors)
		if err != nil {
			return err
		}
	default:
		if scope == (ucs.Selector{}) {
			return errors.New("UCS_READ_TOKEN requires --application or --read-selectors; use UCS_READ_ALL_TOKEN for all selectors")
		}
		if err := scope.Validate(); err != nil {
			return err
		}
		scopes = map[ucs.Selector]struct{}{scope: {}}
	}
	adminToken := os.Getenv("UCS_ADMIN_TOKEN")
	if adminToken != "" || *adminApp != "" || *adminActor != "" || *adminGrants != "" {
		if adminToken == "" || adminToken == token || strings.ContainsAny(adminToken, " \t\r\n") ||
			*adminApp == "" || strings.Contains(*adminApp, "/") || *adminApp == "." || *adminApp == ".." ||
			strings.TrimSpace(*adminActor) == "" || *retention < 1 {
			return errors.New("source administration requires a distinct UCS_ADMIN_TOKEN, an application, an actor and positive retention")
		}
	}
	backupToken, restoreToken := os.Getenv("UCS_BACKUP_TOKEN"), os.Getenv("UCS_RESTORE_TOKEN")
	for _, archiveToken := range []string{backupToken, restoreToken} {
		if archiveToken != "" && (archiveToken == token || archiveToken == adminToken || strings.ContainsAny(archiveToken, " \t\r\n")) {
			return errors.New("archive operator credentials must be distinct from workload and source credentials")
		}
	}
	if backupToken != "" && backupToken == restoreToken {
		return errors.New("backup and restore require distinct operator credentials")
	}
	var grants []admin.OverrideGrant
	if *adminGrants != "" {
		var err error
		grants, err = readOverrideGrants(*adminGrants)
		if err != nil {
			return err
		}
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
	db := client.Database(*database)
	adapter := driver.New(db)
	if adminToken != "" || restoreToken != "" {
		setup, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := adapter.Setup(setup)
		cancel()
		if err != nil {
			return fmt.Errorf("initialize MongoDB storage: %w", err)
		}
	}
	reader, err := embedded.OpenServer(ctx, db, embedded.Options{Policy: policy, Logger: logger})
	if err != nil {
		return errors.New("MongoDB reader warmup failed")
	}
	defer reader.Close()
	handler := readHandlerWithScopes(reader, scopes, token)
	if adminToken != "" || backupToken != "" || restoreToken != "" {
		mux := http.NewServeMux()
		if adminToken != "" {
			repo, err := store.NewRepository(adapter, *retention, 5*time.Second)
			if err != nil {
				return err
			}
			admin.RegisterSourceRoutes(mux, repo, *adminApp, *adminActor, adminToken, grants)
		}
		admin.RegisterArchiveRoutes(mux, adapter, backupToken, restoreToken)
		mux.Handle("/", handler)
		handler = mux
	}
	return serve(ctx, *address, *cert, *key, handler, policy.Timeout, logger)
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

func readOverrideGrants(path string) ([]admin.OverrideGrant, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var grants []admin.OverrideGrant
	if err := decoder.Decode(&grants); err != nil || grants == nil {
		return nil, errors.New("override grants must be a JSON array")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("unexpected data after override grants")
	}
	for _, grant := range grants {
		if (grant.Class != "business" && grant.Class != "system") || (grant.Host != "" && grant.Zone == "") {
			return nil, errors.New("override grants require a valid class and a zone for host grants")
		}
	}
	return grants, nil
}
