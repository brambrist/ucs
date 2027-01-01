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

	"feanor/ucs"
	"feanor/ucs/embedded"
	"feanor/ucs/internal/admin"
	"feanor/ucs/internal/appconfig"
	"feanor/ucs/internal/buildinfo"
	"feanor/ucs/internal/logging"
	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"

	"feanor/ucs/internal/storagecli"
)

func main() {
	logger := logging.New(os.Stderr, "ucsd", slog.LevelInfo)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runWithReload(ctx, os.Args[1:], logger); err != nil {
		logger.Error("ucsd stopped", "error", err)
		os.Exit(1)
	}
}

func runWithReload(ctx context.Context, args []string, logger *slog.Logger) error {
	if len(args) == 0 || (args[0] != "server" && args[0] != "agent") {
		return run(ctx, args, logger)
	}
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	for ctx.Err() == nil {
		instance, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- run(instance, args, logger) }()
		select {
		case err := <-done:
			cancel()
			if ctx.Err() != nil && errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		case <-ctx.Done():
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		case <-reload:
			logger.Info("UCS reload requested")
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
		}
	}
	return nil
}

func run(ctx context.Context, args []string, logger *slog.Logger) error {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		return buildinfo.Print(os.Stdout, "ucsd")
	}
	if len(args) > 0 && args[0] == "agent" {
		return runAgent(ctx, args[1:], logger)
	}
	if len(args) > 0 && args[0] == "storage" {
		return runStorage(ctx, args[1:], logger)
	}
	if len(args) == 0 || args[0] != "server" {
		return errors.New("usage: ucsd --version | server|agent|storage [flags]")
	}
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	options := registerServerFlags(flags)
	settings, err := appconfig.Parse(flags, args[1:], "ucsd.yaml", "UCS_MONGO_URI", "UCS_SCHEMA_MONGO_URI", "UCS_READ_TOKEN",
		"UCS_READ_ALL_TOKEN", "UCS_ADMIN_TOKEN", "UCS_BACKUP_TOKEN", "UCS_RESTORE_TOKEN")
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected server arguments")
	}
	token := settings.Env("UCS_READ_TOKEN")
	allToken := settings.Env("UCS_READ_ALL_TOKEN")
	if token == "" && allToken == "" {
		return errors.New("set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access")
	}
	var scopes map[ucs.Selector]struct{}
	switch {
	case allToken != "":
		if token != "" || options.readSelectors != "" || options.scope != (ucs.Selector{}) {
			return errors.New("UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags")
		}
		token = allToken
	case options.readSelectors != "":
		if options.scope != (ucs.Selector{}) {
			return errors.New("read-selectors cannot be combined with application, dc, zone or host")
		}
		var err error
		scopes, err = readSelectorGrants(options.readSelectors)
		if err != nil {
			return err
		}
	default:
		if options.scope == (ucs.Selector{}) {
			return errors.New("UCS_READ_TOKEN requires --application or --read-selectors; use UCS_READ_ALL_TOKEN for all selectors")
		}
		if err := options.scope.Validate(); err != nil {
			return err
		}
		scopes = map[ucs.Selector]struct{}{options.scope: {}}
	}
	adminToken := settings.Env("UCS_ADMIN_TOKEN")
	if adminToken != "" || options.adminApp != "" || options.adminActor != "" || options.adminGrants != "" {
		if adminToken == "" || adminToken == token || strings.ContainsAny(adminToken, " \t\r\n") ||
			options.adminApp == "" || strings.Contains(options.adminApp, "/") || options.adminApp == "." || options.adminApp == ".." ||
			strings.TrimSpace(options.adminActor) == "" || options.retention < 1 {
			return errors.New("source administration requires a distinct UCS_ADMIN_TOKEN, an application, an actor and positive retention")
		}
	}
	backupToken, restoreToken := settings.Env("UCS_BACKUP_TOKEN"), settings.Env("UCS_RESTORE_TOKEN")
	for _, archiveToken := range []string{backupToken, restoreToken} {
		if archiveToken != "" && (archiveToken == token || archiveToken == adminToken || strings.ContainsAny(archiveToken, " \t\r\n")) {
			return errors.New("archive operator credentials must be distinct from workload and source credentials")
		}
	}
	if backupToken != "" && backupToken == restoreToken {
		return errors.New("backup and restore require distinct operator credentials")
	}
	var grants []admin.OverrideGrant
	if options.adminGrants != "" {
		var err error
		grants, err = readOverrideGrants(options.adminGrants)
		if err != nil {
			return err
		}
	}
	host, _, err := net.SplitHostPort(options.address)
	if err != nil {
		return err
	}
	if (options.cert == "") != (options.key == "") {
		return errors.New("both TLS certificate and key are required")
	}
	if options.cert == "" && !net.ParseIP(host).IsLoopback() {
		return errors.New("TLS required outside a numeric loopback address")
	}
	settings.Options().Log(logger, "server")
	options.mongoFlags.WarnTLS(logger)
	if options.storageSetup && adminToken == "" && backupToken == "" && restoreToken == "" {
		return errors.New("--storage-setup requires an admin, backup or restore token")
	}
	db, err := options.mongoFlags.Connect(settings, "UCS_MONGO_URI")
	if err != nil {
		return err
	}
	defer storagecli.Disconnect(db)
	adapter := driver.New(db)
	if options.storageSetup {
		if err := options.mongoFlags.Schema(ctx, settings, "apply"); err != nil {
			return fmt.Errorf("initialize MongoDB storage: %w", err)
		}
	}
	if err := storagecli.CheckStartup(ctx, adapter, options.forceSchema, logger); err != nil {
		return err
	}
	reader, err := embedded.OpenServer(ctx, db, embedded.Options{Policy: options.policy, Logger: logger})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("MongoDB reader warmup failed")
	}
	defer reader.Close()
	handler := readHandlerWithScopes(reader, scopes, token)
	if adminToken != "" || backupToken != "" || restoreToken != "" {
		mux := http.NewServeMux()
		if adminToken != "" {
			repo, err := store.NewRepository(adapter, options.retention, 5*time.Second)
			if err != nil {
				return err
			}
			admin.RegisterSourceRoutes(mux, repo, options.adminApp, options.adminActor, adminToken, grants)
		}
		admin.RegisterArchiveRoutes(mux, adapter, backupToken, restoreToken)
		mux.Handle("/", handler)
		handler = mux
	}
	return serve(ctx, options.address, options.cert, options.key, handler, options.policy.Timeout, logger)
}

type serverFlags struct {
	address, cert, key, adminApp, adminGrants, adminActor, readSelectors string
	forceSchema, storageSetup                                            bool
	retention                                                            int64
	mongoFlags                                                           *storagecli.MongoFlags
	scope                                                                ucs.Selector
	policy                                                               ucs.ReadPolicy
}

func registerServerFlags(flags *flag.FlagSet) *serverFlags {
	options := &serverFlags{}
	flags.StringVar(&options.address, "listen", "127.0.0.1:8080", "HTTP listen address")
	flags.BoolVar(&options.forceSchema, "force-schema-override", false, "allow missing or mismatched storage schema")
	flags.BoolVar(&options.storageSetup, "storage-setup", false, "apply the storage schema at startup")
	options.mongoFlags = storagecli.RegisterFlags(flags)
	flags.StringVar(&options.cert, "tls-cert", "", "TLS certificate file")
	flags.StringVar(&options.key, "tls-key", "", "TLS key file")
	flags.StringVar(&options.adminApp, "admin-application", "", "application the source administrator can access")
	flags.StringVar(&options.adminGrants, "admin-override-grants", "", "JSON file of exact override grants for the configured operator")
	flags.StringVar(&options.adminActor, "admin-actor", "", "source administrator identity recorded in revisions")
	flags.Int64Var(&options.retention, "retention", 20, "number of revisions retained per application on publication")
	flags.StringVar(&options.readSelectors, "read-selectors", "", "JSON file of exact selectors allowed by UCS_READ_TOKEN")
	registerReadFlags(flags, &options.scope, &options.policy)
	return options
}

func registerReadFlags(flags *flag.FlagSet, selector *ucs.Selector, policy *ucs.ReadPolicy) {
	flags.StringVar(&selector.Application, "application", "", "application selector")
	flags.StringVar(&selector.DC, "dc", "", "data center selector")
	flags.StringVar(&selector.Zone, "zone", "", "zone selector")
	flags.StringVar(&selector.Host, "host", "", "host selector")
	*policy = ucs.DefaultReadPolicy()
	flags.DurationVar(&policy.Timeout, "read-timeout", policy.Timeout, "total read deadline")
	flags.DurationVar(&policy.AttemptTimeout, "read-attempt-timeout", policy.AttemptTimeout, "deadline per read attempt")
	flags.IntVar(&policy.MaxAttempts, "read-max-attempts", policy.MaxAttempts, "maximum attempts per read")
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
