package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/storagecli"
)

// fixedEnv builds a getenv function over a table; unlisted names are unset.
func fixedEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// serverEnv is a complete, valid server environment for the validation matrix.
func serverEnv() map[string]string {
	return map[string]string{
		"UCS_MONGO_URI": "mongodb://localhost/?replicaSet=ucs-test", "UCS_READ_ALL_TOKEN": "all-selectors",
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func writeFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// Help is usage on stdout and a successful exit; a flag error reaches stderr
// with the real message, and nothing else writes to stdout.
func TestRunUsage(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		args   []string
		stdout string // substring of stdout
		stderr string // substring of stderr
		want   string // substring of the returned error
	}{
		{name: "no command", stdout: "ucsd server [flags]"},
		{name: "help", args: []string{"help"}, stdout: "ucsd storage [flags]"},
		{name: "--help", args: []string{"--help"}, stdout: "ucsd agent [flags]"},
		{name: "-h", args: []string{"-h"}, stdout: "Run \"ucsd COMMAND --help\""},
		{name: "server help", args: []string{"server", "-h"}, stdout: "-listen string"},
		{name: "server --help", args: []string{"server", "--help"}, stdout: "Usage of ucsd server:\n\n  ucsd server [flags]\nFlags:\n"},
		{name: "agent help", args: []string{"agent", "--help"}, stdout: "-upstream string"},
		{name: "storage help lists migrate", args: []string{"storage", "--help"}, stdout: "ucsd storage [flags] migrate\n"},
		{name: "storage help lists delete-scope", args: []string{"storage", "--help"}, stdout: "ucsd storage [flags] delete-scope SCOPE_ID"},
		{name: "storage help lists flags", args: []string{"storage", "--help"}, stdout: "-database string"},
		{
			name: "unknown command", args: []string{"worker"},
			want: "unknown command \"worker\"; see ucsd --help",
		},
		{
			name: "unknown flag", args: []string{"server", "--port", "8080"},
			want: "flag provided but not defined: -port", stderr: "Usage of ucsd server:",
		},
		{name: "unexpected argument", args: []string{"server", "extra"}, want: "unexpected server arguments"},
		{name: "storage usage", args: []string{"storage", "migrate", "extra"}, want: "unexpected storage arguments"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			err := Run(t.Context(), test.args, fixedEnv(nil), &stdout, &stderr, discardLogger())
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("Run() = %v, want nil", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}

			if !strings.Contains(stdout.String(), test.stdout) {
				t.Fatalf("stdout = %q, want it to contain %q", stdout.String(), test.stdout)
			}

			if !strings.Contains(stderr.String(), test.stderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), test.stderr)
			}

			if test.stderr == "" && stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want no output: usage and help belong on stdout and other errors are returned", stderr.String())
			}
		})
	}
}

// Every case is rejected by parseServerConfig alone, which reads grant files
// but contacts nothing, so the whole matrix runs without a replica set.
func TestServerRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string // substring of the returned error
	}{
		{
			name: "missing read token", env: map[string]string{"UCS_MONGO_URI": "mongodb://localhost/"},
			want: "set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access",
		},
		{
			name: "missing database URI", env: map[string]string{"UCS_READ_ALL_TOKEN": "all-selectors"},
			want: "set UCS_MONGO_URI and specify a database",
		},
		{
			name: "empty database", args: []string{"--database", ""}, env: serverEnv(),
			want: "set UCS_MONGO_URI and specify a database",
		},
		{
			name: "all-selector token with selector flag", args: []string{"--application", "checkout"}, env: serverEnv(),
			want: "UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags",
		},
		{
			name: "all-selector token with scoped token", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_READ_TOKEN": "scoped",
			},
			want: "UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags",
		},
		{
			name: "scoped token without a selector", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped",
			},
			want: "UCS_READ_TOKEN requires --application or --read-selectors",
		},
		{
			name: "scoped token with incomplete selector", args: []string{"--application", "checkout", "--host", "worker-01"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped",
			},
			want: "host requires zone",
		},
		{
			name: "read-selectors with scope flags", args: []string{"--read-selectors", "selectors.json", "--application", "checkout"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped",
			},
			want: "read-selectors cannot be combined with application, dc, zone or host",
		},
		{
			name: "zero read attempts", args: []string{"--read-max-attempts", "0"}, env: serverEnv(),
			want: "--read-* flags: invalid read policy: 0 attempts is below one",
		},
		{
			name: "zero read timeout", args: []string{"--read-timeout", "0"}, env: serverEnv(),
			want: "--read-* flags: invalid read policy: timeout 0s is not positive",
		},
		{
			name: "zero read attempt timeout", args: []string{"--read-attempt-timeout", "0"}, env: serverEnv(),
			want: "attempt timeout 0s is not positive",
		},
		{
			name: "attempt timeout above timeout", args: []string{"--read-timeout", "1s", "--read-attempt-timeout", "2s"}, env: serverEnv(),
			want: "attempt timeout 2s exceeds timeout 1s",
		},
		{
			name: "whitespace in the scoped read token", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped token", "UCS_READ_ALL_TOKEN": "all-selectors",
			},
			want: "UCS_READ_TOKEN must not contain whitespace",
		},
		{
			name: "whitespace in the all-selector read token", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all\nselectors",
			},
			want: "UCS_READ_ALL_TOKEN must not contain whitespace",
		},
		{
			name: "administration without a credential", args: []string{"--admin-application", "checkout", "--admin-actor", "ops"}, env: serverEnv(),
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "administration with the workload credential", args: []string{"--admin-application", "checkout", "--admin-actor", "ops"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "all-selectors",
			},
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "administration without an application", args: []string{"--admin-actor", "ops"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
			},
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "administration with a path as application", args: []string{"--admin-application", "a/b", "--admin-actor", "ops"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
			},
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "administration without an actor", args: []string{"--admin-application", "checkout"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
			},
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "administration without retention", args: []string{"--admin-application", "checkout", "--admin-actor", "ops", "--retention", "0"}, env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
			},
			want: "source administration requires a distinct UCS_ADMIN_TOKEN",
		},
		{
			name: "whitespace in the administration credential", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "oper ator",
			},
			want: "UCS_ADMIN_TOKEN must not contain whitespace",
		},
		{
			name: "backup credential shared with the workload", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_BACKUP_TOKEN": "all-selectors",
			},
			want: "archive operator credentials must be distinct from workload and source credentials",
		},
		{
			name: "restore credential shared with backup", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors",
				"UCS_BACKUP_TOKEN": "archivist", "UCS_RESTORE_TOKEN": "archivist",
			},
			want: "backup and restore require distinct operator credentials",
		},
		{
			name: "whitespace in the backup credential", env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_BACKUP_TOKEN": "backup operator",
			},
			want: "UCS_BACKUP_TOKEN must not contain whitespace",
		},
		{
			name: "certificate without a key", args: []string{"--tls-cert", "server.crt"}, env: serverEnv(),
			want: "both TLS certificate and key are required",
		},
		{
			name: "plain HTTP outside loopback", args: []string{"--listen", "0.0.0.0:8080"}, env: serverEnv(),
			want: "TLS required outside a numeric loopback address",
		},
		{
			name: "hostname outside loopback", args: []string{"--listen", "localhost:8080"}, env: serverEnv(),
			want: "TLS required outside a numeric loopback address",
		},
		{
			name: "unparseable listen address", args: []string{"--listen", "127.0.0.1"}, env: serverEnv(),
			want: `listen address "127.0.0.1"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			env := test.env
			if env == nil {
				env = map[string]string{}
			}

			config, err := parseServerConfig(test.args, fixedEnv(env), io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("parseServerConfig() = %v, want an error containing %q", err, test.want)
			}

			if config != nil {
				t.Fatalf("parseServerConfig() returned a configuration %+v with an error", config)
			}
		})
	}
}

// Grant and selector files are validated before anything connects as well.
func TestServerRejectsInvalidGrantFiles(t *testing.T) {
	t.Parallel()

	scoped := func() map[string]string {
		return map[string]string{"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped"}
	}

	admin := map[string]string{
		"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
	}
	for _, test := range []struct {
		name   string
		args   func(t *testing.T) []string
		env    map[string]string
		want   string
		active bool // whether the path must exist for the message to be reached
	}{
		{
			name: "override grants with an unknown class",
			args: func(t *testing.T) []string {
				return []string{
					"--admin-application", "checkout", "--admin-actor", "ops",
					"--admin-override-grants", writeFile(t, "grants.json", `[{"class":"other"}]`),
				}
			},
			env: admin, want: `override grant 0: class "other" must be "business" or "system"`,
		},
		{
			name: "host override grant without its zone",
			args: func(t *testing.T) []string {
				return []string{
					"--admin-application", "checkout", "--admin-actor", "ops",
					"--admin-override-grants", writeFile(t, "grants.json", `[{"class":"business","host":"worker-01"}]`),
				}
			},
			env: admin, want: "override grant 0: a host grant requires its zone",
		},
		{
			name: "override grants that are not an array",
			args: func(t *testing.T) []string {
				return []string{
					"--admin-application", "checkout", "--admin-actor", "ops",
					"--admin-override-grants", writeFile(t, "grants.json", `{"class":"business"}`),
				}
			},
			env: admin, want: "override grants must be a JSON array",
		},
		{
			name: "override grants with an unknown field",
			args: func(t *testing.T) []string {
				return []string{
					"--admin-application", "checkout", "--admin-actor", "ops",
					"--admin-override-grants", writeFile(t, "grants.json", `[{"class":"business","region":"eu"}]`),
				}
			},
			env: admin, want: "override grants must be a JSON array",
		},
		{
			name: "empty selector grants",
			args: func(t *testing.T) []string {
				return []string{"--read-selectors", writeFile(t, "selectors.json", `[]`)}
			},
			env: scoped(), want: "read selectors must be a nonempty JSON array",
		},
		{
			name: "selector grants with an incomplete selector",
			args: func(t *testing.T) []string {
				return []string{"--read-selectors", writeFile(t, "selectors.json", `[{"application":"checkout","host":"worker-01"}]`)}
			},
			env: scoped(), want: "host requires zone",
		},
		{
			name: "selector grants with a slash in the application",
			args: func(t *testing.T) []string {
				return []string{"--read-selectors", writeFile(t, "selectors.json", `[{"application":"a/b"}]`)}
			},
			env: scoped(), want: "invalid selector",
		},
		{
			name: "missing selector grants file",
			args: func(*testing.T) []string {
				return []string{"--read-selectors", filepath.Join(t.TempDir(), "absent.json")}
			},
			env: scoped(), want: "open read selectors:",
			active: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := parseServerConfig(test.args(t), fixedEnv(test.env), io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("parseServerConfig() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

// A valid configuration is accepted with its grants, scopes and policy in
// place, and reads no more than the grant files.
func TestServerAcceptsValidConfiguration(t *testing.T) {
	t.Parallel()
	grants := writeFile(t, "grants.json", `[{"class":"business"},{"class":"system","zone":"dc1","host":"worker-01"}]`)
	selectors := writeFile(t, "selectors.json",
		`[{"application":"checkout","zone":"dc1","host":"worker-01"},{"application":"checkout","dc":"east"}]`)

	config, err := parseServerConfig([]string{
		"--listen", "127.0.0.1:8080", "--read-selectors", selectors, "--read-timeout", "3s", "--read-attempt-timeout", "1s",
		"--read-max-attempts", "5", "--admin-application", "checkout", "--admin-actor", "ops", "--admin-override-grants", grants,
		"--retention", "7", "--tls-cert", "server.crt", "--tls-key", "server.key",
	}, fixedEnv(map[string]string{
		"UCS_MONGO_URI": "mongodb://localhost/?replicaSet=ucs-test", "UCS_READ_TOKEN": "scoped", "UCS_ADMIN_TOKEN": "operator",
		"UCS_BACKUP_TOKEN": "archivist", "UCS_RESTORE_TOKEN": "restorer",
	}), io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("parseServerConfig() = %v", err)
	}

	if config.uri != "mongodb://localhost/?replicaSet=ucs-test" || config.mongo.Database != "ucs" || config.address != "127.0.0.1:8080" ||
		config.certFile != "server.crt" || config.keyFile != "server.key" || config.retention != 7 || config.token != "scoped" {
		t.Fatalf("unexpected configuration %+v", config)
	}

	if (config.policy != ucs.ReadPolicy{Timeout: 3 * time.Second, AttemptTimeout: time.Second, MaxAttempts: 5}) {
		t.Fatalf("policy = %+v", config.policy)
	}

	if len(config.scopes) != 2 {
		t.Fatalf("scopes = %v, want the two granted selectors", config.scopes)
	}

	if config.source.Application != "checkout" || config.source.Actor != "ops" || config.source.Token != "operator" ||
		config.source.FullSource || len(config.source.Grants) != 2 || config.source.Repo != nil {
		t.Fatalf("source options = %+v", config.source)
	}

	if config.archive.BackupToken != "archivist" || config.archive.RestoreToken != "restorer" || config.archive.Store != nil {
		t.Fatalf("archive options = %+v", config.archive)
	}

	if !config.writes() {
		t.Fatal("a server with a source operator and a restore credential must set up its storage")
	}
}

// All policy flags at zero select the default policy, as a reader would.
func TestServerZeroPolicyFlagsSelectDefaults(t *testing.T) {
	t.Parallel()

	config, err := parseServerConfig([]string{"--read-timeout", "0", "--read-attempt-timeout", "0", "--read-max-attempts", "0"},
		fixedEnv(serverEnv()), io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("parseServerConfig() = %v", err)
	}

	if config.policy != ucs.DefaultReadPolicy() {
		t.Fatalf("policy = %+v, want the defaults", config.policy)
	}

	if config.scopes != nil || config.writes() || config.source.Token != "" || config.source.Repo != nil || config.source.Grants != nil ||
		config.archive != (admin.ArchiveOptions{}) {
		t.Fatalf("a bare server must permit every selector and register no operator: %+v", config)
	}
}

// errRefused stands in for a MongoDB that cannot be reached.
var errRefused = errors.New("connection refused")

// connectionSpy is an injected connection that records whether it was made.
type connectionSpy struct {
	calls   int
	backend storageBackend
	err     error
}

func (s *connectionSpy) connect(_ string, _ *storagecli.MongoFlags) (storageBackend, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}

	if s.backend != nil {
		return s.backend, nil
	}

	return &fakeBackend{}, nil
}

// warm is never reached in the tests that use it.
func unusedWarm(context.Context, *mongo.Database, embedded.Options) (serverReader, error) {
	return nil, errors.New("the read cache must not be opened")
}

// An invalid command line is rejected before anything connects: for every
// rejection, the injected connection is never made. Before this ordering the
// read policy was checked by the reader's warmup, after the storage DDL.
func TestServerValidatesBeforeConnecting(t *testing.T) {
	t.Parallel()

	invalidGrants := writeFile(t, "grants.json", `[{"class":"other"}]`)
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string // the rejection, which proves the row reached its check
	}{
		{
			name: "zero read attempts", args: []string{"--read-max-attempts", "0"}, env: serverEnv(),
			want: "--read-* flags: invalid read policy: 0 attempts is below one",
		},
		{
			name: "whitespace in the read token",
			env:  map[string]string{"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all selectors"},
			want: "UCS_READ_ALL_TOKEN must not contain whitespace",
		},
		{
			name: "missing read token", env: map[string]string{"UCS_MONGO_URI": "mongodb://localhost/"},
			want: "set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access",
		},
		{
			name: "incomplete selector", args: []string{"--application", "checkout", "--host", "worker-01"},
			env:  map[string]string{"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_TOKEN": "scoped"},
			want: "host requires zone",
		},
		{
			name: "invalid override grants",
			args: []string{"--admin-application", "checkout", "--admin-actor", "ops", "--admin-override-grants", invalidGrants},
			env: map[string]string{
				"UCS_MONGO_URI": "mongodb://localhost/", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
			},
			want: `override grant 0: class "other"`,
		},
		{
			name: "plain HTTP outside loopback", args: []string{"--listen", "0.0.0.0:8080"}, env: serverEnv(),
			want: "TLS required outside a numeric loopback address",
		},
		{
			name: "unknown flag", args: []string{"--port", "8080"}, env: serverEnv(),
			want: "flag provided but not defined: -port",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			spy := &connectionSpy{err: errRefused}

			err := startServer(t.Context(), test.args, fixedEnv(test.env), io.Discard, io.Discard,
				discardLogger(), serverDeps{connect: spy.connect, warm: unusedWarm})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("startServer() = %v, want the configuration error containing %q", err, test.want)
			}

			if strings.Contains(err.Error(), errRefused.Error()) {
				t.Fatalf("startServer() = %v: the injected connection answered, so it was made", err)
			}

			if spy.calls != 0 {
				t.Fatalf("MongoDB was contacted %d time(s) before the configuration was validated", spy.calls)
			}
		})
	}
}

// The injected connection is made for a valid configuration, with the URI and
// database from the environment and flags.
func TestStartServerConnectsAfterValidation(t *testing.T) {
	t.Parallel()

	spy := &connectionSpy{err: errRefused}

	err := startServer(t.Context(), []string{"--database", "production"}, fixedEnv(serverEnv()), io.Discard, io.Discard,
		discardLogger(), serverDeps{connect: spy.connect, warm: unusedWarm})
	if !strings.Contains(err.Error(), "initialize MongoDB client: connection refused") || !errors.Is(err, errRefused) {
		t.Fatalf("startServer() = %v, want the connection failure wrapped", err)
	}

	if spy.calls != 1 {
		t.Fatalf("connection made %d time(s), want once", spy.calls)
	}
}

func TestServerConfigFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "server.yaml")

	data := []byte("database: example\nstorage-setup: true\nforce-schema-override: true\nmongo-max-pool-size: 15\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := parseServerConfig([]string{"--config", path, "--storage-setup=false", "--database", "cli"}, fixedEnv(serverEnv()), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.schemaURI != "" || !cfg.forceSchema || cfg.mongo.Database != "cli" || cfg.mongo.MaxPool != 15 {
		t.Fatal("server YAML or flag precedence failed")
	}
}
