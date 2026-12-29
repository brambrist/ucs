package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/store"
)

// serverFlags is the server command line as parsed, before validation.
type serverFlags struct {
	listen, database             string
	tlsCert, tlsKey              string
	adminApplication, adminActor string
	adminGrants, readSelectors   string
	retention                    int64
	scope                        ucs.Selector
	policy                       ucs.ReadPolicy
}

// serverConfig is the validated configuration of one server run. Every field
// has been checked before anything connects to MongoDB.
type serverConfig struct {
	uri, database string
	address       string
	certFile      string
	keyFile       string
	policy        ucs.ReadPolicy
	// token is the workload credential behind the read route.
	token string
	// scopes is nil to permit every selector.
	scopes map[ucs.Selector]struct{}
	// source holds the source operator's options without its repository.
	source admin.SourceOptions
	// archive holds the archive routes' options without their store.
	archive   admin.ArchiveOptions
	retention int64
}

// parseServerConfig parses and validates the server command line and its
// environment: flags, the read policy, every credential, the selector grants
// and the listener. It reads grant files but contacts nothing, so an invalid
// configuration is reported without a MongoDB connection.
func parseServerConfig(args []string, getenv func(string) string, stdout, stderr io.Writer) (*serverConfig, error) {
	flags, err := parseServerFlags(args, stdout, stderr)
	if err != nil {
		return nil, err
	}

	config := &serverConfig{
		uri: getenv("UCS_MONGO_URI"), database: flags.database, address: flags.listen,
		certFile: flags.tlsCert, keyFile: flags.tlsKey, retention: flags.retention,
	}
	if config.uri == "" || config.database == "" {
		return nil, errors.New("set UCS_MONGO_URI and specify a database")
	}

	if config.policy, err = flags.policy.Normalized(); err != nil {
		return nil, fmt.Errorf("--read-* flags: %w", err)
	}

	if err := config.readCredential(getenv, flags); err != nil {
		return nil, err
	}

	if err := config.sourceAdministration(getenv, flags); err != nil {
		return nil, err
	}

	if err := config.archiveCredentials(getenv); err != nil {
		return nil, err
	}

	if err := config.listener(); err != nil {
		return nil, err
	}

	return config, nil
}

func parseServerFlags(args []string, stdout, stderr io.Writer) (*serverFlags, error) {
	var f serverFlags

	defaults := ucs.DefaultReadPolicy()
	flags := newFlags("server", "  ucsd server [flags]")
	flags.StringVar(&f.listen, "listen", "127.0.0.1:8080", "HTTP listen address")
	flags.StringVar(&f.database, "database", "ucs", "MongoDB database")
	flags.StringVar(&f.tlsCert, "tls-cert", "", "TLS certificate file")
	flags.StringVar(&f.tlsKey, "tls-key", "", "TLS key file")
	flags.StringVar(&f.adminApplication, "admin-application", "", "application the source administrator can access")
	flags.StringVar(&f.adminGrants, "admin-override-grants", "", "JSON file of exact override grants for the configured operator")
	flags.StringVar(&f.adminActor, "admin-actor", "", "source administrator identity recorded in revisions")
	flags.Int64Var(&f.retention, "retention", 20, "number of revisions retained per application on publication")
	flags.StringVar(&f.readSelectors, "read-selectors", "", "JSON file of exact selectors allowed by UCS_READ_TOKEN")
	flags.StringVar(&f.scope.Application, "application", "", "application allowed by UCS_READ_TOKEN")
	flags.StringVar(&f.scope.DC, "dc", "", "data center allowed by UCS_READ_TOKEN")
	flags.StringVar(&f.scope.Zone, "zone", "", "zone allowed by UCS_READ_TOKEN")
	flags.StringVar(&f.scope.Host, "host", "", "host allowed by UCS_READ_TOKEN")
	flags.DurationVar(&f.policy.Timeout, "read-timeout", defaults.Timeout, "total read deadline")
	flags.DurationVar(&f.policy.AttemptTimeout, "read-attempt-timeout", defaults.AttemptTimeout, "deadline per read attempt")
	flags.IntVar(&f.policy.MaxAttempts, "read-max-attempts", defaults.MaxAttempts, "maximum attempts per read")

	if err := parseFlags(flags, args, stdout, stderr); err != nil {
		return nil, err
	}

	if flags.NArg() != 0 {
		return nil, errors.New("unexpected server arguments")
	}

	return &f, nil
}

// readCredential resolves the workload credential. UCS_READ_ALL_TOKEN serves
// every selector; UCS_READ_TOKEN serves the --application/--dc/--zone/--host
// scope, or the exact selectors in the --read-selectors file.
func (c *serverConfig) readCredential(getenv func(string) string, f *serverFlags) error {
	token, all := getenv("UCS_READ_TOKEN"), getenv("UCS_READ_ALL_TOKEN")
	if token == "" && all == "" {
		return errors.New("set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access")
	}

	for _, credential := range [][2]string{{"UCS_READ_TOKEN", token}, {"UCS_READ_ALL_TOKEN", all}} {
		if err := tokenWithoutWhitespace(credential[0], credential[1]); err != nil {
			return err
		}
	}

	switch {
	case all != "":
		if token != "" || f.readSelectors != "" || f.scope != (ucs.Selector{}) {
			return errors.New("UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags")
		}

		c.token = all
	case f.readSelectors != "":
		if f.scope != (ucs.Selector{}) {
			return errors.New("read-selectors cannot be combined with application, dc, zone or host")
		}

		scopes, err := readSelectorGrants(f.readSelectors)
		if err != nil {
			return err
		}

		c.token, c.scopes = token, scopes
	default:
		if f.scope == (ucs.Selector{}) {
			return errors.New("UCS_READ_TOKEN requires --application or --read-selectors; use UCS_READ_ALL_TOKEN for all selectors")
		}

		if err := f.scope.Validate(); err != nil {
			return err
		}

		c.token, c.scopes = token, map[ucs.Selector]struct{}{f.scope: {}}
	}

	return nil
}

// sourceAdministration resolves the source administration credential. Without
// it the application, actor and grants flags must be absent too; with it they
// configure one operator, whose access is the full source unless a grants file
// narrows it to override edits.
func (c *serverConfig) sourceAdministration(getenv func(string) string, f *serverFlags) error {
	token := getenv("UCS_ADMIN_TOKEN")
	if err := tokenWithoutWhitespace("UCS_ADMIN_TOKEN", token); err != nil {
		return err
	}

	if token == "" && f.adminApplication == "" && f.adminActor == "" && f.adminGrants == "" {
		return nil
	}

	if token == "" || token == c.token || !validApplication(f.adminApplication) ||
		strings.TrimSpace(f.adminActor) == "" || f.retention < 1 {
		return errors.New("source administration requires a distinct UCS_ADMIN_TOKEN, an application, an actor and positive retention")
	}

	grants, err := overrideGrants(f.adminGrants)
	if err != nil {
		return err
	}

	c.source = admin.SourceOptions{
		Application: f.adminApplication, Actor: f.adminActor, Token: token,
		FullSource: f.adminGrants == "", Grants: grants,
	}

	return nil
}

// archiveCredentials resolves the backup and restore credentials. Each enables
// its own route, and both must differ from each other and from the workload
// and source credentials.
func (c *serverConfig) archiveCredentials(getenv func(string) string) error {
	backup, restore := getenv("UCS_BACKUP_TOKEN"), getenv("UCS_RESTORE_TOKEN")
	if err := errors.Join(
		tokenWithoutWhitespace("UCS_BACKUP_TOKEN", backup), tokenWithoutWhitespace("UCS_RESTORE_TOKEN", restore),
	); err != nil {
		return err
	}

	for _, archiveToken := range []string{backup, restore} {
		if archiveToken != "" && (archiveToken == c.token || archiveToken == c.source.Token) {
			return errors.New("archive operator credentials must be distinct from workload and source credentials")
		}
	}

	if backup != "" && backup == restore {
		return errors.New("backup and restore require distinct operator credentials")
	}

	c.archive = admin.ArchiveOptions{BackupToken: backup, RestoreToken: restore}

	return nil
}

// listener requires a parseable listen address, and TLS unless it is a
// numeric loopback address.
func (c *serverConfig) listener() error {
	host, _, err := net.SplitHostPort(c.address)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", c.address, err)
	}

	if (c.certFile == "") != (c.keyFile == "") {
		return errors.New("both TLS certificate and key are required")
	}

	if c.certFile == "" && !net.ParseIP(host).IsLoopback() {
		return errors.New("TLS required outside a numeric loopback address")
	}

	return nil
}

// writes reports whether the server publishes revisions or restores a
// namespace, and therefore needs the storage set up.
func (c *serverConfig) writes() bool {
	return c.source.Token != "" || c.archive.RestoreToken != ""
}

// handler assembles the HTTP handler: the read route, plus the source routes
// of the configured operator and the archive routes of the configured archive
// credentials. A server without any of those serves the read route alone.
func (c *serverConfig) handler(storage storageBackend, reader serverReader) (http.Handler, error) {
	reads := readHandlerWithScopes(reader, c.scopes, c.token)
	if c.source.Token == "" && c.archive.BackupToken == "" && c.archive.RestoreToken == "" {
		return reads, nil
	}

	mux := http.NewServeMux()

	if c.source.Token != "" {
		repo, err := store.NewRepository(storage, c.retention, publishTimeout)
		if err != nil {
			return nil, fmt.Errorf("create revision repository: %w", err)
		}

		sourceOptions := c.source
		sourceOptions.Repo = repo
		admin.RegisterSourceRoutes(mux, sourceOptions)
	}

	archiveOptions := c.archive
	archiveOptions.Store = storage
	admin.RegisterArchiveRoutes(mux, archiveOptions)
	mux.Handle("/", reads)

	return mux, nil
}

// readJSONArray decodes the file at path as a JSON array of E, refusing
// unknown fields and anything after the array.
func readJSONArray[E any](path, what string) ([]E, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", what, err)
	}
	defer func() { _ = file.Close() }()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()

	var items []E
	if err := decoder.Decode(&items); err != nil || items == nil {
		return nil, fmt.Errorf("%s must be a JSON array", what)
	}

	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after %s", what)
	}

	return items, nil
}

// tokenWithoutWhitespace rejects a credential that contains whitespace, which
// no client could send as one Authorization header value. An unset credential
// passes; whether it is required is a separate check.
func tokenWithoutWhitespace(name, token string) error {
	if token != "" && strings.ContainsAny(token, " \t\r\n") {
		return fmt.Errorf("%s must not contain whitespace", name)
	}

	return nil
}

// validApplication reports whether name can be an application path value.
func validApplication(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

// overrideGrants reads the override grants of the source operator from a JSON
// file. Without a file the operator has full-source access and the result is
// nil.
func overrideGrants(path string) ([]admin.OverrideGrant, error) {
	if path == "" {
		return nil, nil
	}

	grants, err := readJSONArray[admin.OverrideGrant](path, "override grants")
	if err != nil {
		return nil, err
	}

	for i, grant := range grants {
		if err := grant.Validate(); err != nil {
			return nil, fmt.Errorf("override grant %d: %w", i, err)
		}
	}

	return grants, nil
}
