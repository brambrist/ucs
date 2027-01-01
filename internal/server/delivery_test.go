package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/embedded"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
	"github.com/brambrist/ucs/remote"
	"github.com/brambrist/ucs/source"
)

func TestDeliveryParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client := mongotest.Connect(t, mongotest.RetryReads(false))
	db := mongotest.Database(t, client, "ucs_delivery")

	adapter := driver.New(db)
	if err := adapter.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}

	repo, err := store.NewRepository(adapter, 3, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	fixtures := "../../testdata"

	input, err := os.ReadFile(filepath.Join(fixtures, "checkout.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	expected, err := os.ReadFile(filepath.Join(fixtures, "worker-01.resolved.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	selector := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}

	revision, err := repo.Publish(ctx, store.Mutation{
		Application: selector.Application, Actor: "delivery-test", Operation: store.Create, YAML: input,
	})
	if err != nil {
		t.Fatal(err)
	}

	local, err := embedded.Open(ctx, db, selector, embedded.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()

	backend, err := embedded.OpenServer(ctx, db, embedded.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()

	const token = "delivery-test-token"

	upstream := httptest.NewServer(readHandler(backend, selector, token))
	defer upstream.Close()

	network, err := remote.New(upstream.URL, token, ucs.DefaultReadPolicy())
	if err != nil {
		t.Fatal(err)
	}

	loopback := httptest.NewServer(readHandler(network, ucs.Selector{}, ""))
	defer loopback.Close()

	var want map[string]any
	if err := yaml.Unmarshal(expected, &want); err != nil {
		t.Fatal(err)
	}

	checkYAML := func(t *testing.T, data []byte) {
		t.Helper()

		var got map[string]any
		if err := yaml.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(got, want) {
			t.Fatalf("resolved YAML = %v, want %v", got, want)
		}
	}

	for _, mode := range []struct {
		name   string
		reader ucs.Reader
	}{{"embedded", local}, {"remote", network}} {
		t.Run(mode.name, func(t *testing.T) {
			snapshot, err := mode.reader.Resolve(ctx, selector)
			if err != nil {
				t.Fatal(err)
			}

			want, err := store.SnapshotRevision(revision)
			if err != nil {
				t.Fatal(err)
			}

			if snapshot.Revision != want {
				t.Fatalf("revision = %d, want %d", snapshot.Revision, revision)
			}

			checkYAML(t, snapshot.YAML)
		})
	}

	t.Run("loopback", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, loopback.URL+"/v1/config/checkout?zone=dc1&host=worker-01", nil)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := loopback.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-UCS-Revision") != strconv.FormatInt(revision, 10) {
			t.Fatalf("status = %d, revision = %q, want 200 and %d", resp.StatusCode, resp.Header.Get("X-UCS-Revision"), revision)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}

		checkYAML(t, body)
	})

	t.Run("remote read budget", func(t *testing.T) {
		testRemoteReadBudget(ctx, t, db)
	})

	t.Run("exact read selector grants", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "selectors.json")
		selectors := []ucs.Selector{selector, {Application: selector.Application, Zone: selector.Zone}}

		data, err := json.Marshal(selectors)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		scopes, err := readSelectorGrants(path)
		if err != nil {
			t.Fatal(err)
		}

		handler := readHandlerWithScopes(backend, scopes, token)
		for _, test := range []struct {
			query string
			token string
			want  int
		}{
			{"?zone=" + selector.Zone + "&host=" + selector.Host, token, http.StatusOK},
			{"?zone=" + selector.Zone, token, http.StatusOK},
			{"?zone=" + selector.Zone + "&host=unlisted", token, http.StatusForbidden},
			{"?zone=" + selector.Zone, "", http.StatusUnauthorized},
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/config/"+selector.Application+test.query, nil)
			req.Header.Set("Authorization", "Bearer "+test.token)

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)

			if response.Code != test.want {
				t.Errorf("query %q returned %d, want %d", test.query, response.Code, test.want)
			}
		}
	})

	t.Run("file", func(t *testing.T) {
		t.Setenv("UCS_READ_TOKEN", token)
		output := filepath.Join(t.TempDir(), "config.yaml")

		fileCtx, stop := context.WithTimeout(ctx, 12*time.Second)
		defer stop()

		var unavailable atomic.Bool

		handler := readHandler(backend, selector, token)

		fileUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if unavailable.Load() {
				http.Error(w, "test refresh failure", http.StatusServiceUnavailable)
				return
			}

			handler.ServeHTTP(w, r)
		}))
		defer fileUpstream.Close()

		warnings := make(deliveryWarnings, 1)
		logger := slog.New(slog.NewTextHandler(warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))

		done := make(chan error, 1)
		go func() {
			done <- runAgent(fileCtx, []string{
				"--upstream", fileUpstream.URL, "--output", output,
				"--application", selector.Application, "--zone", selector.Zone, "--host", selector.Host,
			}, os.Getenv, io.Discard, io.Discard, logger)
		}()

		defer func() {
			stop()

			if err := <-done; err != nil {
				t.Errorf("file agent: %v", err)
			}
		}()

		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()

		waitFor := func(description string, ready func([]byte, bool) bool) {
			t.Helper()

			for {
				data, err := os.ReadFile(output)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}

				if ready(data, err == nil) {
					return
				}

				select {
				case <-ticker.C:
				case <-fileCtx.Done():
					t.Fatalf("%s: %v", description, fileCtx.Err())
				}
			}
		}

		var previous []byte

		waitFor("initial file publication", func(data []byte, exists bool) bool {
			if exists {
				checkYAML(t, data)
				previous = data
			}

			return exists
		})

		unavailable.Store(true)

		updated := bytes.Replace(input, []byte("retries: 3"), []byte("retries: 5"), 1)

		next, err := repo.Publish(fileCtx, store.Mutation{
			Application: selector.Application, Actor: "delivery-test", Operation: store.Update,
			Expected: revision, YAML: updated,
		})
		if err != nil {
			t.Fatal(err)
		}

		select {
		case warning := <-warnings:
			if !bytes.Contains(warning, []byte("configuration sync failed")) {
				t.Fatalf("unexpected file agent warning: %s", warning)
			}
		case <-fileCtx.Done():
			t.Fatalf("waiting for failed refresh: %v", fileCtx.Err())
		}

		data, err := os.ReadFile(output)
		if err != nil || !bytes.Equal(data, previous) {
			t.Fatalf("failed refresh changed the file: %q, err %v", data, err)
		}

		nextRevision, err := store.SnapshotRevision(next)
		if err != nil {
			t.Fatal(err)
		}

		updatedSource, err := source.Parse(updated, nextRevision)
		if err != nil {
			t.Fatal(err)
		}

		snapshot, err := updatedSource.Resolve(fileCtx, selector)
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Equal(snapshot.YAML, previous) {
			t.Fatal("updated fixture resolves to the previous contents")
		}

		unavailable.Store(false)
		waitFor("file replacement", func(data []byte, exists bool) bool {
			if exists && bytes.Equal(data, snapshot.YAML) {
				return true
			}

			if !exists || !bytes.Equal(data, previous) {
				t.Fatalf("observed incomplete file during replacement: %q", data)
			}

			return false
		})

		if _, err := repo.Publish(fileCtx, store.Mutation{
			Application: selector.Application, Actor: "delivery-test", Operation: store.Delete, Expected: next,
		}); err != nil {
			t.Fatal(err)
		}

		waitFor("file removal after deletion", func(data []byte, exists bool) bool {
			if exists && !bytes.Equal(data, snapshot.YAML) {
				t.Fatalf("observed unexpected file before deletion: %q", data)
			}

			return !exists
		})
	})
	t.Run("administrative lifecycle", func(t *testing.T) {
		testAdministrativeLifecycle(ctx, t, repo, input)
	})
	t.Run("administrative source replacement", func(t *testing.T) {
		adminSelector := selector
		adminSelector.Application = "admin-checkout"
		adminInput := bytes.Replace(input, []byte("application: checkout"), []byte("application: "+adminSelector.Application), 1)

		initial, err := repo.Publish(ctx, store.Mutation{
			Application: adminSelector.Application, Actor: "fixture", Operation: store.Create, YAML: adminInput,
		})
		if err != nil {
			t.Fatal(err)
		}

		mux := http.NewServeMux()

		const operator = "source-operator"
		admin.RegisterSourceRoutes(mux, admin.SourceOptions{
			Repo: repo, Application: adminSelector.Application, Actor: operator, Token: "operator-fixture", FullSource: true,
		})
		path := "/admin/v1/applications/" + adminSelector.Application
		request := func(method, path, principal, etag string, body []byte) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
			if principal != "" {
				req.Header.Set("Authorization", "Bearer "+principal)
			}

			if etag != "" {
				req.Header.Set("If-Match", etag)
			}

			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)

			return response
		}
		read := request(http.MethodGet, path, "operator-fixture", "", nil)

		etag := read.Header().Get("ETag")
		if read.Code != http.StatusOK || etag != `"r`+strconv.FormatInt(initial, 10)+`"` || !bytes.Equal(read.Body.Bytes(), canonicalSource(t, adminInput)) {
			t.Fatalf("GET status = %d, ETag = %q, want current source at revision %d", read.Code, etag, initial)
		}

		for _, test := range []struct {
			path, principal, etag string
			body                  []byte
			status                int
		}{
			{path, token, etag, adminInput, http.StatusUnauthorized},
			{"/admin/v1/applications/other", "operator-fixture", etag, adminInput, http.StatusForbidden},
			{path, "operator-fixture", "", adminInput, http.StatusPreconditionRequired},
			{path, "operator-fixture", etag, []byte("invalid"), http.StatusUnprocessableEntity},
		} {
			if response := request(http.MethodPut, test.path, test.principal, test.etag, test.body); response.Code != test.status {
				t.Fatalf("PUT status = %d, want %d", response.Code, test.status)
			}
		}

		results := make(chan int, 2)

		for _, retries := range []string{"retries: 5", "retries: 6"} {
			body := bytes.Replace(adminInput, []byte("retries: 3"), []byte(retries), 1)
			go func() {
				results <- request(http.MethodPut, path, "operator-fixture", etag, body).Code
			}()
		}

		codes := map[int]int{<-results: 1}

		codes[<-results]++
		if codes[http.StatusNoContent] != 1 || codes[http.StatusPreconditionFailed] != 1 {
			t.Fatalf("concurrent PUT statuses = %v, want one 204 and one 412", codes)
		}

		current, err := repo.Current(ctx, adminSelector.Application)
		if err != nil {
			t.Fatal(err)
		}

		if current.Number != initial+1 || current.Actor != operator {
			t.Fatalf("current revision = %d by %q, want %d by %q", current.Number, current.Actor, initial+1, operator)
		}

		mux = http.NewServeMux()
		admin.RegisterSourceRoutes(mux, admin.SourceOptions{
			Repo: repo, Application: adminSelector.Application, Actor: "scoped-operator", Token: "scoped-fixture",
			Grants: []admin.OverrideGrant{
				{Class: admin.ClassBusiness},
				{Class: admin.ClassSystem, Zone: "dc1", Host: "worker-01"},
			},
		})

		metadata := request(http.MethodHead, path, "scoped-fixture", "", nil)

		etag = metadata.Header().Get("ETag")
		if metadata.Code != http.StatusOK || metadata.Body.Len() != 0 || etag != `"r`+strconv.FormatInt(current.Number, 10)+`"` {
			t.Fatalf("scoped HEAD status = %d, ETag = %q, body size = %d", metadata.Code, etag, metadata.Body.Len())
		}

		for _, test := range []struct {
			method, patch, precondition string
			status                      int
		}{
			{http.MethodGet, "", "", http.StatusForbidden},
			{http.MethodPut, string(adminInput), etag, http.StatusForbidden},
			{http.MethodPatch, "global: {features: {coupons: false}}", "", http.StatusPreconditionRequired},
			{http.MethodPatch, "global: {features: {coupons: false}}", `"r1"`, http.StatusPreconditionFailed},
			{http.MethodPatch, "global: {features: {coupons: false}, http: {retries: 8}}", etag, http.StatusForbidden},
			{http.MethodPatch, "zones: null", etag, http.StatusForbidden},
			{http.MethodPatch, "hosts: {dc1: {worker-02: {http: {timeoutMs: 200}}}}", etag, http.StatusForbidden},
			{http.MethodPatch, "schema: null", etag, http.StatusUnprocessableEntity},
			{http.MethodPatch, "global: {features: {unknown: null}}", etag, http.StatusUnprocessableEntity},
			{http.MethodPatch, "global: {features: {coupons: true}}", etag, http.StatusNoContent},
		} {
			response := request(test.method, path, "scoped-fixture", test.precondition, []byte(test.patch))
			if response.Code != test.status {
				t.Fatalf("%s %q status = %d, want %d", test.method, test.patch, response.Code, test.status)
			}
		}

		head, err := repo.Current(ctx, adminSelector.Application)
		if err != nil || head.Number != current.Number || !bytes.Equal(head.YAML, current.YAML) {
			t.Fatalf("rejected and no-op requests changed the head: revision %d, err %v", head.Number, err)
		}

		response := request(http.MethodPatch, path, "scoped-fixture", etag,
			[]byte("global: {features: {coupons: false}}\nhosts: {dc1: {worker-01: null}}"))

		expectedTag := `"r` + strconv.FormatInt(current.Number+1, 10) + `"`
		if response.Code != http.StatusNoContent || response.Header().Get("ETag") != expectedTag {
			t.Fatalf("authorized patch status = %d, ETag = %q", response.Code, response.Header().Get("ETag"))
		}

		head, err = repo.Current(ctx, adminSelector.Application)
		if err != nil || head.Number != current.Number+1 || head.Actor != "scoped-operator" {
			t.Fatalf("scoped patch revision = %d by %q, err %v", head.Number, head.Actor, err)
		}

		patchedRevision, err := store.SnapshotRevision(head.Number)
		if err != nil {
			t.Fatal(err)
		}

		patched, err := source.Parse(head.YAML, patchedRevision)
		if err != nil {
			t.Fatal(err)
		}

		resolved, err := patched.Resolve(ctx, adminSelector)
		if err != nil {
			t.Fatal(err)
		}

		var values map[string]map[string]any
		if err := yaml.Unmarshal(resolved.YAML, &values); err != nil {
			t.Fatal(err)
		}

		if values["features"]["coupons"] != false || values["http"]["timeoutMs"] != 750 {
			t.Fatalf("patched resolution = %v, want coupons disabled and inherited timeout 750", values)
		}

		for _, patch := range []string{
			"global: {features: {coupons: true}}",
			"hosts: {dc1: {worker-01: {http: {timeoutMs: 200}}}}",
		} {
			go func() {
				results <- request(http.MethodPatch, path, "scoped-fixture", expectedTag, []byte(patch)).Code
			}()
		}

		codes = map[int]int{<-results: 1}

		codes[<-results]++
		if codes[http.StatusNoContent] != 1 || codes[http.StatusPreconditionFailed] != 1 {
			t.Fatalf("concurrent PATCH statuses = %v, want one 204 and one 412", codes)
		}
	})
}

type deliveryWarnings chan []byte

func (w deliveryWarnings) Write(p []byte) (int, error) {
	select {
	case w <- bytes.Clone(p):
	default:
	}

	return len(p), nil
}

func testRemoteReadBudget(ctx context.Context, t *testing.T, db *mongo.Database) {
	name := db.Name() + "_read_budget"

	var (
		reads, requests atomic.Int32
		block           atomic.Bool
	)

	started := make(chan struct{}, 1)
	stopped := make(chan struct{}, 1)
	monitor := &event.CommandMonitor{Started: func(ctx context.Context, e *event.CommandStartedEvent) {
		if e.CommandName != "find" || e.Command.Lookup("find").StringValue() != "heads" {
			return
		}

		reads.Add(1)

		if block.Load() {
			select {
			case started <- struct{}{}:
			default:
			}

			<-ctx.Done()

			select {
			case stopped <- struct{}{}:
			default:
			}
		}
	}}
	client := mongotest.Connect(t, mongotest.RetryReads(false), mongotest.AppName(name), mongotest.Monitor(monitor))

	backend, err := embedded.OpenServer(ctx, client.Database(db.Name()), embedded.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	// An undeclared host inherits its zone values but is absent from the warm cache.
	scope := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "cold-host"}

	const token = "read-budget-fixture"

	handler := readHandler(backend, scope, token)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	t.Run("attempt limit", func(t *testing.T) {
		if !mongotest.Failpoints(t) {
			t.Skip("set UCS_TEST_MONGO_FAILPOINTS=1 on the disposable fixture")
		}

		adminDB := db.Client().Database("admin")

		err := adminDB.RunCommand(ctx, bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: "alwaysOn"},
			{Key: "data", Value: bson.M{"appName": name, "failCommands": bson.A{"find"}, "errorCode": 50}},
		}).Err()
		if err != nil {
			t.Fatal(err)
		}

		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			if err := adminDB.RunCommand(cleanup, bson.D{
				{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"},
			}).Err(); err != nil {
				t.Errorf("disable failpoint: %v", err)
			}
		}()

		reader, err := remote.New(server.URL, token, ucs.ReadPolicy{
			Timeout: 2 * time.Second, AttemptTimeout: 400 * time.Millisecond, MaxAttempts: 2,
		})
		if err != nil {
			t.Fatal(err)
		}

		before := reads.Load()

		if _, err := reader.Resolve(ctx, scope); !errors.Is(err, ucs.ErrUnavailable) {
			t.Fatalf("read error = %v, want unavailable", err)
		}

		if httpCount, mongoCount := requests.Load(), reads.Load()-before; httpCount != 2 || mongoCount != 2 {
			t.Fatalf("attempts = %d HTTP, %d MongoDB, want two each", httpCount, mongoCount)
		}
	})

	await := func(t *testing.T, signal <-chan struct{}, label string) {
		t.Helper()

		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", label, ctx.Err())
		}
	}
	for _, test := range []struct {
		name    string
		timeout time.Duration
		err     error
	}{
		{"caller cancellation", 2 * time.Second, context.Canceled},
		{"total deadline", 250 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			beforeHTTP, beforeMongo := requests.Load(), reads.Load()

			block.Store(true)
			defer block.Store(false)
			// The attempt gets the whole budget of the call, so it is the call
			// that runs out of time while the MongoDB read is still blocked.
			// A per-attempt deadline above the total one is not a valid policy.
			reader, err := remote.New(server.URL, token, ucs.ReadPolicy{
				Timeout: test.timeout, AttemptTimeout: test.timeout, MaxAttempts: 3,
			})
			if err != nil {
				t.Fatal(err)
			}

			readCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			result := make(chan error, 1)

			go func() {
				_, err := reader.Resolve(readCtx, scope)
				result <- err
			}()

			await(t, started, "MongoDB read")

			if errors.Is(test.err, context.Canceled) {
				cancel()
			}

			select {
			case err := <-result:
				if !errors.Is(err, test.err) {
					t.Fatalf("read error = %v, want %v", err, test.err)
				}
			case <-ctx.Done():
				t.Fatalf("read did not return: %v", ctx.Err())
			}

			await(t, stopped, "MongoDB context cancellation")

			if errors.Is(test.err, context.Canceled) {
				if httpCount, mongoCount := requests.Load()-beforeHTTP, reads.Load()-beforeMongo; httpCount != 1 || mongoCount != 1 {
					t.Fatalf("attempts = %d HTTP, %d MongoDB, want one each", httpCount, mongoCount)
				}
			}
		})
	}
}

func TestStorageCommands(t *testing.T) {
	db := mongotest.Database(t, mongotest.Connect(t), "ucs_storage")
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	env := map[string]string{"UCS_MONGO_URI": uri}

	run := func(args ...string) error {
		return Run(t.Context(), append([]string{"storage", "--database", db.Name()}, args...), fixedEnv(env), io.Discard, io.Discard, discardLogger())
	}
	if err := run("migrate"); err == nil {
		t.Fatal("migration accepted missing schema URI")
	}

	if err := driver.New(db).CheckSchema(t.Context()); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("setup without schema URI: %v", err)
	}

	env["UCS_SCHEMA_MONGO_URI"] = uri

	if err := run("migrate", "--config", "../../deploy/ucsd.yaml.example"); err != nil {
		t.Fatal(err)
	}

	delete(env, "UCS_MONGO_URI")

	if err := run("schema", "check"); err != nil {
		t.Fatal(err)
	}
}
