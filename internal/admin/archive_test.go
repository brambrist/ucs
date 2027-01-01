package admin

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
)

const (
	backupRoute    = "/admin/v1/backup"
	restoreRoute   = "/admin/v1/restore"
	backupFixture  = "backup-fixture"
	restoreFixture = "restore-fixture"
)

// namespace is a one-application archive snapshot of the checkout fixture.
func namespace(t *testing.T) store.ArchiveSnapshot {
	t.Helper()

	return store.ArchiveSnapshot{
		Heads: []store.ArchiveHead{{Application: "checkout", Number: 1}},
		Revisions: []store.Revision{{
			Application: "checkout", Number: 1, Actor: "fixture", Operation: "create",
			CreatedAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), YAML: checkout(t),
		}},
	}
}

func archiveRoutes(store ArchiveStore, logs *bytes.Buffer, backup, restore string) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterArchiveRoutes(mux, ArchiveOptions{Store: store, BackupToken: backup, RestoreToken: restore, Logger: slog.New(slog.NewJSONHandler(logs, nil))})

	return mux
}

// post sends body to the route with the credential and records the response.
func post(t *testing.T, mux http.Handler, route, credential string, body []byte) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, bytes.NewReader(body))
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}

	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)

	return resp
}

// Each route exists only with its own credential, and accepts only that one.
func TestArchiveRoutesCredentials(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	unconfigured := archiveRoutes(&fakeArchive{}, &logs, "", "")
	if resp := post(t, unconfigured, restoreRoute, restoreFixture, nil); resp.Code != http.StatusNotFound {
		t.Fatalf("restore without a credential = %d, want the route absent", resp.Code)
	}

	if resp := get(t, unconfigured, backupRoute, nil); resp.Code != http.StatusNotFound {
		t.Fatalf("backup without a credential = %d, want the route absent", resp.Code)
	}

	mux := archiveRoutes(&fakeArchive{exported: namespace(t)}, &logs, backupFixture, restoreFixture)
	for _, test := range []struct {
		name       string
		credential string
		want       int
	}{
		{name: "absent", want: http.StatusUnauthorized},
		{name: "wrong", credential: "other", want: http.StatusUnauthorized},
		{name: "the restore credential", credential: restoreFixture, want: http.StatusUnauthorized},
		{name: "the backup credential", credential: backupFixture, want: http.StatusOK},
	} {
		t.Run("backup "+test.name, func(t *testing.T) {
			resp := get(t, mux, backupRoute, map[string]string{"Authorization": "Bearer " + test.credential})
			if resp.Code != test.want {
				t.Fatalf("status = %d, want %d", resp.Code, test.want)
			}

			if test.want == http.StatusUnauthorized && resp.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("a rejected credential must offer the Bearer scheme")
			}
		})
	}

	for _, credential := range []string{"", backupFixture, restoreFixture} {
		want := http.StatusNoContent
		if credential != restoreFixture {
			want = http.StatusUnauthorized
		}

		data, err := archive.Encode(namespace(t))
		if err != nil {
			t.Fatal(err)
		}

		if resp := post(t, mux, restoreRoute, credential, data); resp.Code != want {
			t.Fatalf("restore with credential %q = %d, want %d", credential, resp.Code, want)
		}
	}
}

// A backup is the namespace encoded as a tar archive; a failure is reported
// by its kind and otherwise logged.
func TestArchiveRoutesBackup(t *testing.T) {
	t.Parallel()

	snapshot := namespace(t)
	for _, test := range []struct {
		name      string
		store     *fakeArchive
		want      int
		body      string
		logged    string
		decodable bool
	}{
		{name: "exported", store: &fakeArchive{exported: snapshot}, want: http.StatusOK, decodable: true},
		{
			name: "namespace too large", store: &fakeArchive{exportErr: store.ErrArchiveTooLarge},
			want: http.StatusRequestEntityTooLarge, body: "namespace exceeds the archive size limit",
		},
		{
			name: "export failed", store: &fakeArchive{exportErr: errStorage}, want: http.StatusServiceUnavailable,
			body: "backup unavailable", logged: errStorage.Error(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer

			resp := get(t, archiveRoutes(test.store, &logs, backupFixture, ""), backupRoute, map[string]string{"Authorization": "Bearer " + backupFixture})
			if resp.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.want, resp.Body.String())
			}

			if test.body != "" && resp.Body.String() != test.body+"\n" {
				t.Fatalf("body = %q, want %q", resp.Body.String(), test.body)
			}

			if strings.Contains(resp.Body.String(), errStorage.Error()) || strings.Contains(logs.String(), errStorage.Error()) != (test.logged != "") {
				t.Fatalf("internal cause leaked into the body or the log disagrees: %q / %q", resp.Body.String(), logs.String())
			}

			if !test.decodable {
				return
			}

			if resp.Header().Get("Content-Type") != "application/x-tar" {
				t.Fatalf("content type = %q", resp.Header().Get("Content-Type"))
			}

			decoded, err := archive.Decode(bytes.NewReader(resp.Body.Bytes()))
			if err != nil || len(decoded.Heads) != 1 || len(decoded.Revisions) != 1 || decoded.Revisions[0].Actor != "fixture" {
				t.Fatalf("backup did not round-trip the namespace: %v, %+v", err, decoded)
			}
		})
	}
}

// A restore validates the archive before it touches the namespace, and maps
// what the store reports of the destination.
func TestArchiveRoutesRestore(t *testing.T) {
	t.Parallel()

	valid, err := archive.Encode(namespace(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name     string
		store    *fakeArchive
		body     []byte
		want     int
		detail   string // substring of the body
		logged   string // substring of the logged cause
		restored int
	}{
		{
			name: "restored", store: &fakeArchive{}, body: valid, want: http.StatusNoContent, restored: 1,
		},
		{
			name: "populated destination", store: &fakeArchive{restoreErr: store.ErrNamespacePopulated}, body: valid,
			want: http.StatusConflict, detail: "restore destination is populated", restored: 1,
		},
		{
			name: "unconfirmed commit", store: &fakeArchive{restoreErr: fmt.Errorf("commit: %w", store.ErrCommitIndeterminate)}, body: valid,
			want: http.StatusServiceUnavailable, detail: "commit outcome unknown; re-read the head before retrying", restored: 1,
		},
		{
			name: "restore failed", store: &fakeArchive{restoreErr: errStorage}, body: valid,
			want: http.StatusServiceUnavailable, detail: "restore unavailable", logged: errStorage.Error(), restored: 1,
		},
		{
			name: "not an archive", store: &fakeArchive{}, body: []byte("not a tar archive"),
			want: http.StatusUnprocessableEntity, detail: "invalid archive", logged: "restore archive rejected",
		},
		{
			name: "truncated archive", store: &fakeArchive{}, body: valid[:len(valid)-1024],
			want: http.StatusUnprocessableEntity, detail: "invalid archive", logged: "missing archive end marker",
		},
		{
			name: "oversized archive", store: &fakeArchive{}, body: bytes.Repeat([]byte{0}, store.MaxArchiveBytes+1),
			want: http.StatusRequestEntityTooLarge, detail: "archive exceeds the size limit",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer

			resp := post(t, archiveRoutes(test.store, &logs, "", restoreFixture), restoreRoute, restoreFixture, test.body)
			if resp.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.want, resp.Body.String())
			}

			if !strings.Contains(resp.Body.String(), test.detail) {
				t.Fatalf("body = %q, want it to contain %q", resp.Body.String(), test.detail)
			}

			if len(test.store.restored) != test.restored {
				t.Fatalf("store restored %d time(s), want %d", len(test.store.restored), test.restored)
			}

			if test.restored == 1 && (len(test.store.restored[0].Heads) != 1 || test.store.restored[0].Revisions[0].Actor != "fixture") {
				t.Fatalf("store received %+v", test.store.restored[0])
			}
			// Every restore that reaches the store runs under the write deadline.
			if test.store.bounded != (test.restored == 1) {
				t.Fatalf("restore ran under a bounded context = %v, want %v", test.store.bounded, test.restored == 1)
			}

			if strings.Contains(resp.Body.String(), errStorage.Error()) || strings.Contains(logs.String(), errStorage.Error()) != (test.logged == errStorage.Error()) {
				t.Fatalf("internal cause leaked into the body or the log disagrees: %q / %q", resp.Body.String(), logs.String())
			}

			if test.logged != "" && !strings.Contains(logs.String(), test.logged) {
				t.Fatalf("logs = %q, want the cause %q recorded", logs.String(), test.logged)
			}
		})
	}
}

// Over a real connection an oversized restore is cut off by the reader limit:
// the server answers 413 and closes the connection instead of reading on.
func TestArchiveRoutesRestoreLimitOnConnection(t *testing.T) {
	snapshot := namespace(t)
	backend := &fakeArchive{exported: snapshot}
	server := httptest.NewServer(archiveRoutes(backend, &bytes.Buffer{}, backupFixture, restoreFixture))
	t.Cleanup(server.Close)

	body := struct{ io.Reader }{io.LimitReader(zeroReader{}, store.MaxArchiveBytes+1)}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+restoreRoute, body)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+restoreFixture)
	req.Header.Set("Content-Type", "application/x-tar")

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	data, err := io.ReadAll(resp.Body)

	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}

	if resp.StatusCode != http.StatusRequestEntityTooLarge || !bytes.Contains(data, []byte("archive exceeds the size limit")) {
		t.Fatalf("restore = %d %q", resp.StatusCode, data)
	}

	if len(backend.restored) != 0 {
		t.Fatal("an oversized archive reached the store")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
