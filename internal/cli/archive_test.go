package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/mongotest"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/internal/store/driver"
)

func TestArchiveRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client := mongotest.Connect(t, mongotest.RetryReads(false))

	const (
		backupCredential  = "backup-operator-fixture"
		restoreCredential = "restore-operator-fixture"
	)

	t.Setenv("UCS_BACKUP_TOKEN", backupCredential)
	t.Setenv("UCS_RESTORE_TOKEN", restoreCredential)

	newNamespace := func(t *testing.T) (*driver.Adapter, *store.Repository, string) {
		t.Helper()
		db := mongotest.Database(t, client, "ucs_archive")

		adapter := driver.New(db)
		if err := adapter.ApplySchema(ctx); err != nil {
			t.Fatal(err)
		}

		repo, err := store.NewRepository(adapter, 3, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}

		mux := http.NewServeMux()
		admin.RegisterArchiveRoutes(mux, admin.ArchiveOptions{
			Store: adapter, BackupToken: backupCredential, RestoreToken: restoreCredential,
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		return adapter, repo, server.URL
	}
	_, original, originURL := newNamespace(t)

	fixture := checkoutFixture(t)
	for _, change := range []store.Mutation{
		{Application: "checkout", Actor: "create-actor", Operation: store.Create, YAML: fixture},
		{Application: "checkout", Actor: "update-actor", Operation: store.Update, Expected: 1, YAML: fixture},
		{Application: "checkout", Actor: "delete-actor", Operation: store.Delete, Expected: 2},
		{Application: "checkout", Actor: "recreate-actor", Operation: store.Create, YAML: fixture},
		{Application: "retired", Actor: "retired-creator", Operation: store.Create, YAML: bytes.Replace(fixture, []byte("application: checkout"), []byte("application: retired"), 1)},
		{Application: "retired", Actor: "retired-deleter", Operation: store.Delete, Expected: 1},
	} {
		if _, err := original.Publish(ctx, change); err != nil {
			t.Fatal(err)
		}
	}

	var diagnostics, backup bytes.Buffer

	streams := Streams{Stdout: &backup, Stderr: &diagnostics}

	t.Setenv("UCS_ADMIN_URL", originURL)

	if err := Run(ctx, []string{"backup"}, os.Getenv, streams); err != nil {
		t.Fatal(err)
	}

	snapshot, err := archive.Decode(bytes.NewReader(backup.Bytes()))
	if err != nil || len(snapshot.Heads) != 2 || len(snapshot.Revisions) != 5 {
		t.Fatalf("unexpected backup contents: heads %d, revisions %d, err %v", len(snapshot.Heads), len(snapshot.Revisions), err)
	}

	if strings.Contains(diagnostics.String(), backupCredential) || strings.Contains(diagnostics.String(), "Settings for outgoing requests") {
		t.Fatal("backup logged source or credential")
	}

	path := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(path, backup.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	corrupt := bytes.Replace(backup.Bytes(), []byte("Settings for outgoing requests"), []byte("settings for outgoing requests"), 1)
	if bytes.Equal(corrupt, backup.Bytes()) {
		t.Fatal("test corruption did not change archive")
	}

	badPath := filepath.Join(t.TempDir(), "bad.tar")
	if err := os.WriteFile(badPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("restore and reject populated destination", func(t *testing.T) {
		destination, repo, endpoint := newNamespace(t)
		t.Setenv("UCS_ADMIN_URL", endpoint)

		var stdout bytes.Buffer
		if err := Run(ctx, []string{"restore", "--from", badPath}, os.Getenv, Streams{Stdout: &stdout, Stderr: &diagnostics}); err == nil || !strings.Contains(err.Error(), "HTTP 422") {
			t.Fatalf("corrupt restore error = %v", err)
		}

		empty, err := destination.ExportNamespace(ctx)
		if err != nil || len(empty.Heads) != 0 || len(empty.Revisions) != 0 {
			t.Fatalf("corrupt restore changed destination: %v", err)
		}

		if err := Run(ctx, []string{"restore", "--from", path}, os.Getenv, Streams{Stdout: &stdout, Stderr: &diagnostics}); err != nil {
			t.Fatal(err)
		}

		if stdout.Len() != 0 {
			t.Fatal("restore wrote unexpected stdout")
		}

		if _, err := repo.Current(ctx, "retired"); !errors.Is(err, store.ErrMissing) {
			t.Fatalf("tombstoned head became live: %v", err)
		}

		if _, err := repo.Version(ctx, "checkout", 1); !errors.Is(err, store.ErrMissing) {
			t.Fatalf("pruned revision became visible: %v", err)
		}

		if err := Run(ctx, []string{"restore", "--from", path}, os.Getenv, Streams{Stdout: io.Discard, Stderr: &diagnostics}); err == nil || !strings.Contains(err.Error(), "HTTP 409") {
			t.Fatalf("populated restore error = %v", err)
		}

		rebuiltPath := filepath.Join(t.TempDir(), "rebuilt.tar")
		if err := Run(ctx, []string{"backup", "--out", rebuiltPath}, os.Getenv, Streams{Stdout: &stdout, Stderr: &diagnostics}); err != nil {
			t.Fatal(err)
		}

		rebuilt, err := os.ReadFile(rebuiltPath)
		if err != nil || !bytes.Equal(backup.Bytes(), rebuilt) {
			t.Fatalf("restored archive differs from original: %v", err)
		}

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/admin/v1/backup", nil)
		if err != nil {
			t.Fatal(err)
		}

		request.Header.Set("Authorization", "Bearer "+restoreCredential)

		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = response.Body.Close() }()

		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("restore credential accessed backup: HTTP %d", response.StatusCode)
		}
	})

	t.Run("rollback after an insert fails", func(t *testing.T) {
		destination, _, _ := newNamespace(t)
		invalid := snapshot

		invalid.Heads = append(append([]store.ArchiveHead(nil), snapshot.Heads...), snapshot.Heads[0])
		if err := destination.RestoreNamespace(ctx, invalid); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("restore error = %v, want conflict on duplicate head", err)
		}

		result, err := destination.ExportNamespace(ctx)
		if err != nil || len(result.Heads) != 0 || len(result.Revisions) != 0 {
			t.Fatalf("failed transaction published partial state: heads %d, revisions %d, err %v", len(result.Heads), len(result.Revisions), err)
		}
	})

	t.Run("concurrent restore and unrelated create", func(t *testing.T) {
		destination, repo, _ := newNamespace(t)
		start := make(chan struct{})
		publishErr := make(chan error, 1)
		restoreErr := make(chan error, 1)

		go func() {
			<-start

			data := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: unrelated"), 1)

			_, err := repo.Publish(ctx, store.Mutation{Application: "unrelated", Actor: "other", Operation: store.Create, YAML: data})
			publishErr <- err
		}()
		go func() {
			<-start

			restoreErr <- destination.RestoreNamespace(ctx, snapshot)
		}()

		close(start)

		if err := <-publishErr; err != nil {
			t.Fatal(err)
		}

		err := <-restoreErr
		expectedHeads := 1
		expectedRevisions := 1

		if err == nil {
			expectedHeads += len(snapshot.Heads)
			expectedRevisions += len(snapshot.Revisions)
		} else if !errors.Is(err, store.ErrNamespacePopulated) {
			t.Fatal(err)
		}

		result, err := destination.ExportNamespace(ctx)
		if err != nil || len(result.Heads) != expectedHeads || len(result.Revisions) != expectedRevisions {
			t.Fatalf("concurrent operations left partial state: heads %d, revisions %d, err %v", len(result.Heads), len(result.Revisions), err)
		}
	})
}
