package cli

import (
	"bytes"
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

	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/buildinfo"
	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
	"github.com/brambrist/ucs/source"
)

func checkoutFixture(t *testing.T) []byte {
	t.Helper()

	data, err := os.ReadFile("../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestSourceRoundTrip(t *testing.T) {
	ctx := t.Context()
	client := mongotest.Connect(t, mongotest.RetryReads(false))
	db := mongotest.Database(t, client, "ucs_cli")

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
	admin.RegisterSourceRoutes(mux, admin.SourceOptions{
		Repo: repo, Application: "checkout", Actor: "cli-test", Token: credential, FullSource: true,
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	t.Setenv("UCS_ADMIN_URL", server.URL)
	t.Setenv("UCS_ADMIN_TOKEN", credential)

	fixture := checkoutFixture(t)

	sourcePath := filepath.Join(t.TempDir(), "checkout.yaml")
	if err := os.WriteFile(sourcePath, fixture, 0o600); err != nil {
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

	streams := Streams{Stdout: &stdout, Stderr: &stderr}
	call := func(want []byte, etag string, args ...string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()

		if err := Run(ctx, args, os.Getenv, streams); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(stdout.Bytes(), want) {
			t.Fatalf("stdout differs from expected content")
		}

		if !strings.Contains(stderr.String(), etag) {
			t.Fatalf("success diagnostic %q does not report ETag %s", stderr.String(), etag)
		}

		if strings.Contains(stderr.String(), credential) || strings.Contains(stderr.String(), "Settings for outgoing requests") {
			t.Fatal("diagnostics exposed credentials or source")
		}
	}
	call(nil, `"r1"`, "upload", sourcePath, "--create")
	call(canonical(fixture), `"r1"`, "download", "checkout")

	updated := bytes.Replace(fixture, []byte("retries: 3"), []byte("retries: 5"), 1)
	if err := os.WriteFile(sourcePath, updated, 0o600); err != nil {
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

	if err := Run(ctx, []string{"upload", sourcePath, "--if-match", `"r1"`}, os.Getenv, streams); err == nil ||
		!strings.Contains(err.Error(), "HTTP 412") {
		t.Fatalf("stale upload error = %v, want HTTP 412", err)
	}

	call(canonical(updated), `"r2"`, "download", "checkout")

	if _, err := repo.Publish(ctx, store.Mutation{
		Application: "checkout", Actor: "cli-test", Operation: store.Delete, Expected: 2,
	}); err != nil {
		t.Fatal(err)
	}

	if err := Run(ctx, []string{"download", "checkout", "--revision", "3", "--out", historyPath}, os.Getenv, streams); err == nil ||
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

	const credential = "operator-negative-fixture" //nolint:gosec // a test fixture, not a credential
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

			err := Run(t.Context(), []string{"download", "checkout"}, os.Getenv, Streams{Stdout: &stdout, Stderr: io.Discard})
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
	if err := os.Mkdir(path, 0o700); err != nil {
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

func TestVersionFlag(t *testing.T) {
	var stdout bytes.Buffer
	if err := Run(t.Context(), []string{"--version"}, os.Getenv, Streams{Stdout: &stdout, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}

	if got, want := stdout.String(), buildinfo.Describe("ucsctl")+"\n"; got != want {
		t.Fatalf("--version printed %q, want %q", got, want)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestSchemaCommands(t *testing.T) {
	db := mongotest.Database(t, mongotest.Connect(t), "ucs_cli_schema")
	env := fixedEnv(map[string]string{"UCS_SCHEMA_MONGO_URI": os.Getenv("UCS_TEST_MONGO_URI")})

	args := []string{"schema", "check", "--database", db.Name(), "--config", "../../deploy/ucsctl.yaml.example"}
	if err := Run(t.Context(), args, env, discardStreams()); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("schema check on empty database: %v", err)
	}

	for range 2 {
		if err := Run(t.Context(), []string{"schema", "--database", db.Name(), "apply"}, env, discardStreams()); err != nil {
			t.Fatal(err)
		}
	}

	if err := Run(t.Context(), args, env, discardStreams()); err != nil {
		t.Fatal(err)
	}
}
