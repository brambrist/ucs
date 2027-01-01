package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/storagecli"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
)

// failingWarm returns a warm function that fails with err without opening anything.
func failingWarm(err error) func(context.Context, *mongo.Database, embedded.Options) (serverReader, error) {
	return func(context.Context, *mongo.Database, embedded.Options) (serverReader, error) { return nil, err }
}

// Each startup step reports itself and wraps its cause; once the client exists
// it is disconnected on the way out.
func TestStartServerReportsStartupFailures(t *testing.T) {
	t.Parallel()

	errDDL, errWarm := errors.New("ddl rejected"), errors.New("warmup rejected")

	operated := map[string]string{
		"UCS_MONGO_URI": "mongodb://localhost/?replicaSet=ucs-test", "UCS_READ_ALL_TOKEN": "all-selectors", "UCS_ADMIN_TOKEN": "operator",
	}
	for _, test := range []struct {
		name        string
		args        []string
		env         map[string]string
		connectErr  error
		backend     *fakeBackend
		warmErr     error
		wantText    string
		wantIs      error
		disconnects int
	}{
		{
			name: "client", connectErr: errRefused, wantText: "initialize MongoDB client:", wantIs: errRefused,
		},
		{
			name: "storage setup", args: []string{"--admin-application", "checkout", "--admin-actor", "ops", "--storage-setup"}, env: with(operated, map[string]string{"UCS_SCHEMA_MONGO_URI": "mongodb://schema/"}),
			backend:  &fakeBackend{setup: func(context.Context) error { return errDDL }},
			wantText: "initialize MongoDB storage:", wantIs: errDDL, disconnects: 2,
		},
		{
			name: "read cache", backend: &fakeBackend{}, warmErr: errWarm,
			wantText: "open MongoDB reader:", wantIs: errWarm, disconnects: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			env := test.env
			if env == nil {
				env = serverEnv()
			}

			spy := &connectionSpy{err: test.connectErr}
			if test.backend != nil {
				spy.backend = test.backend
			}

			err := startServer(t.Context(), test.args, fixedEnv(env), io.Discard, io.Discard,
				discardLogger(), serverDeps{connect: spy.connect, warm: failingWarm(test.warmErr)})
			if !strings.Contains(err.Error(), test.wantText) || !errors.Is(err, test.wantIs) {
				t.Fatalf("startServer() = %v, want an error containing %q and wrapping %v", err, test.wantText, test.wantIs)
			}

			if test.backend == nil {
				return
			}

			if test.backend.disconnects != test.disconnects {
				t.Fatalf("client disconnected %d time(s), want %d", test.backend.disconnects, test.disconnects)
			}
		})
	}
}

// A failed disconnect is logged rather than lost.
func TestStartServerLogsDisconnectFailure(t *testing.T) {
	t.Parallel()

	var logs logLines = make(chan string, 16)

	backend := &fakeBackend{disconnectErr: errors.New("still connected")}

	err := startServer(t.Context(), nil, fixedEnv(serverEnv()), io.Discard, io.Discard,
		slog.New(slog.NewJSONHandler(logs, nil)), serverDeps{
			connect: func(_ string, _ *storagecli.MongoFlags) (storageBackend, error) { return backend, nil },
			warm:    failingWarm(errRefused),
		})
	if !errors.Is(err, errRefused) {
		t.Fatalf("startServer() = %v, want the warm failure", err)
	}

	if line := <-logs; !strings.Contains(line, "UCS startup") {
		t.Fatalf("expected startup banner: %s", line)
	}

	select {
	case line := <-logs:
		if !strings.Contains(line, `"msg":"disconnect MongoDB client"`) || !strings.Contains(line, "still connected") {
			t.Fatalf("disconnect log = %s, want the failure recorded", line)
		}
	default:
		t.Fatal("the failed disconnect was not logged")
	}
}

// with returns base extended with the overlay's pairs.
func with(base map[string]string, overlay map[string]string) map[string]string {
	extended := make(map[string]string, len(base)+len(overlay))
	for key, value := range base {
		extended[key] = value
	}

	for key, value := range overlay {
		extended[key] = value
	}

	return extended
}

const (
	sourceProbe  = "GET /admin/v1/applications/checkout"
	backupProbe  = "GET /admin/v1/backup"
	restoreProbe = "POST /admin/v1/restore"
	readProbe    = "GET /v1/config/checkout"
)

// probe sends the "METHOD /target" request to handler and returns the status.
func probe(t *testing.T, handler http.Handler, request string) int {
	t.Helper()

	method, target, _ := strings.Cut(request, " ")
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	return resp.Code
}

// The handler follows the credentials: the read route is always there, the
// source routes need the source operator, each archive route needs its own
// credential, and only a server that writes sets its storage up.
func TestServerHandlerFollowsCredentials(t *testing.T) {
	t.Parallel()

	const (
		absent       = http.StatusNotFound
		unauthorized = http.StatusUnauthorized
	)

	administered := []string{"--admin-application", "checkout", "--admin-actor", "ops"}
	for _, test := range []struct {
		name   string
		args   []string
		env    map[string]string
		writes bool
		want   map[string]int
	}{
		{
			name: "read only", env: serverEnv(),
			want: map[string]int{sourceProbe: absent, backupProbe: absent, restoreProbe: absent, readProbe: unauthorized},
		},
		{
			name: "backup", env: with(serverEnv(), map[string]string{"UCS_BACKUP_TOKEN": "archivist"}),
			want: map[string]int{backupProbe: unauthorized, restoreProbe: absent},
		},
		{
			name: "restore", env: with(serverEnv(), map[string]string{"UCS_RESTORE_TOKEN": "restorer"}), writes: true,
			want: map[string]int{restoreProbe: unauthorized, backupProbe: absent},
		},
		{
			name: "source operator", args: administered, env: with(serverEnv(), map[string]string{"UCS_ADMIN_TOKEN": "operator"}), writes: true,
			want: map[string]int{sourceProbe: unauthorized, backupProbe: absent},
		},
		{
			name: "everything", args: administered, writes: true,
			env:  with(serverEnv(), map[string]string{"UCS_ADMIN_TOKEN": "operator", "UCS_BACKUP_TOKEN": "archivist", "UCS_RESTORE_TOKEN": "restorer"}),
			want: map[string]int{sourceProbe: unauthorized, backupProbe: unauthorized, restoreProbe: unauthorized},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			config, err := parseServerConfig(append([]string{"--listen", "127.0.0.1:0"}, test.args...), fixedEnv(test.env), io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}

			if config.writes() != test.writes {
				t.Fatalf("writes() = %v, want %v", config.writes(), test.writes)
			}

			handler, err := config.handler(&fakeBackend{}, serving(served, nil))
			if err != nil {
				t.Fatal(err)
			}

			if got := probe(t, handler, readProbe); got != unauthorized {
				t.Fatalf("%s = %d, want %d", readProbe, got, unauthorized)
			}

			for request, want := range test.want {
				if got := probe(t, handler, request); got != want {
					t.Errorf("%s = %d, want %d", request, got, want)
				}
			}
		})
	}
}

// The whole startup without MongoDB: a server with a backup credential serves
// its read route and its backup route, never runs the storage DDL, and stops
// cleanly when the context ends, closing the read cache and the client.
func TestStartServerServesUntilContextEnds(t *testing.T) {
	env := with(serverEnv(), map[string]string{"UCS_BACKUP_TOKEN": "archivist"})
	backend := &fakeBackend{setup: func(context.Context) error {
		t.Error("a server that only reads and exports must not run the storage setup")
		return nil
	}}
	reader := &fakeReader{ready: true, resolve: func(_ context.Context, selector ucs.Selector) (ucs.Snapshot, error) {
		return ucs.Snapshot{Revision: 1, YAML: []byte("application: " + selector.Application + "\n")}, nil
	}}
	lines := make(logLines, 32)
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		done <- startServer(ctx, []string{"--listen", "127.0.0.1:0"}, fixedEnv(env), io.Discard, io.Discard,
			slog.New(slog.NewJSONHandler(lines, nil)), serverDeps{
				connect: func(uri string, flags *storagecli.MongoFlags) (storageBackend, error) {
					if uri != env["UCS_MONGO_URI"] || flags.Database != "ucs" {
						t.Errorf("connected to %s database %q", uri, flags.Database)
					}

					return backend, nil
				},
				warm: func(_ context.Context, _ *mongo.Database, opts embedded.Options) (serverReader, error) {
					if policy := opts.Policy; policy != ucs.DefaultReadPolicy() {
						t.Errorf("read cache policy = %+v, want the defaults", policy)
					}

					return reader, nil
				},
			})
	}()

	base := "http://" + awaitListener(t, lines)

	status, _, body, err := fetch(ctx, base+"/v1/config/checkout", nil)
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("read without the credential = %d, %q, %v", status, body, err)
	}

	status, header, body, err := fetch(ctx, base+"/v1/config/checkout", map[string]string{"Authorization": "Bearer all-selectors"})
	if err != nil || status != http.StatusOK || body != "application: checkout\n" || header.Get("X-UCS-Revision") != "1" {
		t.Fatalf("read = %d, %q, revision %q, %v", status, body, header.Get("X-UCS-Revision"), err)
	}

	if status, _, _, err = fetch(ctx, base+"/readyz", nil); err != nil || status != http.StatusNoContent {
		t.Fatalf("readyz = %d, %v", status, err)
	}

	status, header, body, err = fetch(ctx, base+"/admin/v1/backup", map[string]string{"Authorization": "Bearer archivist"})
	if err != nil || status != http.StatusOK || header.Get("Content-Type") != "application/x-tar" || len(body) < 1024 {
		t.Fatalf("backup = %d, %q, %d bytes, %v", status, header.Get("Content-Type"), len(body), err)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("startServer() = %v, want nil after the context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startServer did not return within 5 s of the context ending")
	}

	if reader.closes != 1 || backend.disconnects != 1 {
		t.Fatalf("read cache closed %d time(s), client disconnected %d time(s); want once each", reader.closes, backend.disconnects)
	}
}

func TestStartupSchema(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		checkErr error
		force    bool
		want     error
	}{
		{"missing", store.ErrSchemaMissing, false, store.ErrSchemaMissing},
		{"old", driver.ErrSchemaMismatch, false, driver.ErrSchemaMismatch},
		{"override missing", store.ErrSchemaMissing, true, nil},
		{"override old", driver.ErrSchemaMismatch, true, nil},
		{"unavailable", context.DeadlineExceeded, true, context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &fakeBackend{checkErr: test.checkErr}

			err := checkStartup(t.Context(), backend, test.force, discardLogger())
			if !errors.Is(err, test.want) || backend.checks != 1 || backend.setups != 0 {
				t.Fatalf("schema check: %v, checks %d, setups %d", err, backend.checks, backend.setups)
			}
		})
	}
}

func TestExplicitSchemaSetup(t *testing.T) {
	t.Parallel()

	env := serverEnv()
	env["UCS_SCHEMA_MONGO_URI"] = "mongodb://schema/"

	args := []string{"--storage-setup"}
	if _, err := parseServerConfig(args, fixedEnv(env), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "requires an admin") {
		t.Fatalf("setup without operator: %v", err)
	}

	env["UCS_BACKUP_TOKEN"] = "backup"
	data, admin := &fakeBackend{}, &fakeBackend{}
	deps := serverDeps{
		connect: func(uri string, _ *storagecli.MongoFlags) (storageBackend, error) {
			switch uri {
			case env["UCS_MONGO_URI"]:
				return data, nil
			case env["UCS_SCHEMA_MONGO_URI"]:
				return admin, nil
			default:
				return nil, errors.New("unexpected URI")
			}
		},
		warm: failingWarm(errRefused),
	}

	err := startServer(t.Context(), args, fixedEnv(env), io.Discard, io.Discard, discardLogger(), deps)
	if !errors.Is(err, errRefused) || admin.setups != 1 || admin.disconnects != 1 || data.checks != 1 || data.setups != 0 || data.disconnects != 1 {
		t.Fatalf("startup: %v, schema %+v, data %+v", err, admin, data)
	}
}
