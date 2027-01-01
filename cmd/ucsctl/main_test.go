package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"feanor/ucs/internal/admin"
	"feanor/ucs/internal/logging"
	store "feanor/ucs/internal/store/mongo"
	"feanor/ucs/internal/store/mongo/driver"
	"feanor/ucs/source"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func checkoutFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../specs/001-unified-config/examples/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSourceRoundTrip(t *testing.T) {
	uri := os.Getenv("UCS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set UCS_TEST_MONGO_URI to run CLI round trip against a replica set")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetRetryReads(false))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("ucs_cli_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.Drop(cleanup); err != nil {
			t.Errorf("drop test database: %v", err)
		}
		if err := client.Disconnect(cleanup); err != nil {
			t.Errorf("disconnect MongoDB: %v", err)
		}
	})
	adapter := driver.New(db)
	if err := adapter.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	repo, err := store.NewRepository(adapter, 3, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const credential = "operator-cli-fixture"
	mux := http.NewServeMux()
	admin.RegisterSourceRoutes(mux, repo, "checkout", "cli-test", credential, nil)
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("UCS_ADMIN_URL", server.URL)
	t.Setenv("UCS_ADMIN_TOKEN", credential)

	fixture := checkoutFixture(t)
	sourcePath := filepath.Join(t.TempDir(), "checkout.yaml")
	if err := os.WriteFile(sourcePath, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	canonical := func(data []byte) []byte {
		t.Helper()
		document, err := source.DecodeDocument(data)
		if err != nil {
			t.Fatal(err)
		}
		out, err := source.EncodeDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var stdout, stderr bytes.Buffer
	logger := logging.New(&stderr, "ucsctl", 0)
	call := func(want []byte, etag string, args ...string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if err := run(ctx, args, &stdout, logger); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(stdout.Bytes(), want) {
			t.Fatalf("stdout differs from expected content")
		}
		var diagnostic struct {
			ETag      string
			Component string
		}
		logs := json.NewDecoder(bytes.NewReader(stderr.Bytes()))
		var startup struct{ Msg string }
		if err := logs.Decode(&startup); err != nil || startup.Msg != "UCS startup" {
			t.Fatalf("missing startup diagnostic: %v", err)
		}
		if err := logs.Decode(&diagnostic); err != nil || diagnostic.ETag != etag || diagnostic.Component != "ucsctl" {
			t.Fatalf("unexpected success diagnostic %q, err %v", stderr.String(), err)
		}
		if strings.Contains(stderr.String(), credential) || strings.Contains(stderr.String(), "Settings for outgoing requests") {
			t.Fatal("diagnostics exposed credentials or source")
		}
	}
	call(nil, `"r1"`, "upload", sourcePath, "--create")
	call(canonical(fixture), `"r1"`, "download", "checkout")

	updated := bytes.Replace(fixture, []byte("retries: 3"), []byte("retries: 5"), 1)
	if err := os.WriteFile(sourcePath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	call(nil, `"r2"`, "upload", "--if-match", `"r1"`, sourcePath)
	call(canonical(updated), `"r2"`, "download", "checkout")
	historyPath := filepath.Join(t.TempDir(), "history.yaml")
	call(nil, `"r1"`, "download", "--revision", "1", "checkout", "--out", historyPath)
	history, err := os.ReadFile(historyPath)
	if err != nil || !bytes.Equal(history, canonical(fixture)) {
		t.Fatalf("retained source did not round-trip: %v", err)
	}
	if err := run(ctx, []string{"upload", sourcePath, "--if-match", `"r1"`}, &stdout, logger); err == nil ||
		!strings.Contains(err.Error(), "HTTP 412") {
		t.Fatalf("stale upload error = %v, want HTTP 412", err)
	}
	call(canonical(updated), `"r2"`, "download", "checkout")

	if _, err := repo.Publish(ctx, store.Mutation{
		Application: "checkout", Actor: "cli-test", Operation: store.Delete, Expected: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"download", "checkout", "--revision", "3", "--out", historyPath}, &stdout, logger); err == nil ||
		!strings.Contains(err.Error(), "tombstone") {
		t.Fatalf("tombstone download error = %v", err)
	}
	history, err = os.ReadFile(historyPath)
	if err != nil || !bytes.Equal(history, canonical(fixture)) {
		t.Fatalf("unsuccessful download changed destination: %v", err)
	}
}

func TestFailedDownload(t *testing.T) {
	fixture := checkoutFixture(t)
	var redirectHits atomic.Int32
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirect.Close()
	const credential = "operator-negative-fixture"
	t.Setenv("UCS_ADMIN_TOKEN", credential)
	for _, test := range []struct {
		name, want string
		status     int
		etag       string
		body       []byte
	}{
		{"redirect", "HTTP 307", http.StatusTemporaryRedirect, "", nil},
		{"server error", "HTTP 503", http.StatusServiceUnavailable, "", []byte(credential)},
		{"invalid YAML", "invalid source", http.StatusOK, `"r1"`, []byte("invalid")},
		{"invalid ETag", "invalid source ETag", http.StatusOK, credential, fixture},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/admin/v1/applications/checkout" ||
					r.Header.Get("Authorization") != "Bearer "+credential {
					t.Error("unexpected download request")
				}
				w.Header().Set("Content-Type", "application/yaml")
				w.Header().Set("ETag", test.etag)
				w.Header().Set("Location", redirect.URL)
				w.WriteHeader(test.status)
				_, _ = w.Write(test.body)
			}))
			defer server.Close()
			t.Setenv("UCS_ADMIN_URL", server.URL)
			var stdout bytes.Buffer
			err := run(t.Context(), []string{"download", "checkout"}, &stdout, logging.New(io.Discard, "ucsctl", 0))
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), credential) {
				t.Fatalf("unexpected download error: %v", err)
			}
			if stdout.Len() != 0 {
				t.Fatal("failed download wrote to stdout")
			}
		})
	}
	if redirectHits.Load() != 0 {
		t.Fatal("client followed redirect")
	}
}

func TestDownloadWriteFailurePreservesDestination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing-directory")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDownload(path, io.Discard, []byte("download")); err == nil {
		t.Fatal("expected rename to fail")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != filepath.Base(path) {
		t.Fatal("failed replacement changed destination or left temporary files")
	}
	if err := writeDownload("-", failingWriter{}, []byte("download")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write error = %v, want ErrClosedPipe", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAdminTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	t.Setenv("UCS_ADMIN_TOKEN", "test-token")
	config := filepath.Join(t.TempDir(), "ucsctl.yaml")
	if err := os.WriteFile(config, []byte("admin-url: "+server.URL+"\nadmin-tls-skip-verify: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, skip := range []bool{false, true, false} {
		var logs bytes.Buffer
		args := []string{"download", "checkout", "--config", config}
		if !skip {
			args = append(args, "--admin-tls-skip-verify=false")
		}
		err := run(t.Context(), args, io.Discard, logging.New(&logs, "ucsctl", 0))
		if err == nil || strings.Contains(err.Error(), "HTTP 503") != skip || strings.Contains(logs.String(), "verification disabled") != skip {
			t.Fatalf("skip=%v, error: %v", skip, err)
		}
	}
}
