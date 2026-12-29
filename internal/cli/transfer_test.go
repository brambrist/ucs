package cli

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
)

// credential is the operator credential the tests present.
const credential = "operator-transfer-fixture"

// capturedRequest is one request the fake administration API received.
type capturedRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

// reply is how the fake administration API answers a request.
type reply struct {
	status      int
	contentType string
	etag        string
	body        string
}

// adminServer is a fake administration API: it records every request and
// answers each with what answer returns for it.
type adminServer struct {
	*httptest.Server
	requests chan capturedRequest
}

func newAdminServer(t *testing.T, answer func(capturedRequest) reply) *adminServer {
	t.Helper()

	server := &adminServer{requests: make(chan capturedRequest, 16)}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		captured := capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body}
		server.requests <- captured

		response := answer(captured)
		if response.contentType != "" {
			w.Header().Set("Content-Type", response.contentType)
		}

		if response.etag != "" {
			w.Header().Set("ETag", response.etag)
		}

		w.WriteHeader(response.status)
		_, _ = w.Write([]byte(response.body))
	}))
	t.Cleanup(server.Close)

	return server
}

// received waits for the command's request.
func (s *adminServer) received(t *testing.T) capturedRequest {
	t.Helper()

	select {
	case request := <-s.requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not reach the administration API")
		return capturedRequest{}
	}
}

// env is the client environment for the server.
func (s *adminServer) env(tokenEnv string) map[string]string {
	return map[string]string{"UCS_ADMIN_URL": s.URL, tokenEnv: credential}
}

// outputs is a command's stdout and stderr.
type outputs struct {
	stdout, stderr bytes.Buffer
}

func (o *outputs) streams(stdin string) Streams {
	return Streams{Stdin: strings.NewReader(stdin), Stdout: &o.stdout, Stderr: &o.stderr}
}

// namespaceArchive is a valid archive of a one-application namespace.
func namespaceArchive(t *testing.T) []byte {
	t.Helper()

	data, err := archive.Encode(store.ArchiveSnapshot{
		Heads: []store.ArchiveHead{{Application: "checkout", Number: 1}},
		Revisions: []store.Revision{{
			Application: "checkout", Number: 1, Actor: "fixture", Operation: "create",
			CreatedAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), YAML: checkoutFixture(t),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// Upload sends the source as YAML with the precondition the flag selects,
// from a file or from stdin, and reports the ETag the server returned.
func TestUpload(t *testing.T) {
	t.Parallel()
	fixture := checkoutFixture(t)

	sourcePath := filepath.Join(t.TempDir(), "checkout.yaml")
	if err := os.WriteFile(sourcePath, fixture, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name               string
		args               []string
		stdin              string
		method, path       string
		preconditionHeader string
		precondition       string
		etag               string
	}{
		{
			name: "create from a file", args: []string{"upload", sourcePath, "--create"},
			method: http.MethodPost, path: "/admin/v1/applications", preconditionHeader: "If-None-Match", precondition: "*", etag: `"r1"`,
		},
		{
			name: "create from stdin", args: []string{"upload", "-", "--create"}, stdin: string(fixture),
			method: http.MethodPost, path: "/admin/v1/applications", preconditionHeader: "If-None-Match", precondition: "*", etag: `"r1"`,
		},
		{
			name: "replace from stdin", args: []string{"upload", "--if-match", `"r7"`, "-"}, stdin: string(fixture),
			method: http.MethodPut, path: "/admin/v1/applications/checkout", preconditionHeader: "If-Match", precondition: `"r7"`, etag: `"r8"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newAdminServer(t, func(capturedRequest) reply {
				// A create answers 201 and a replacement 204; any other status is a failure.
				status := http.StatusNoContent
				if test.method == http.MethodPost {
					status = http.StatusCreated
				}

				return reply{status: status, etag: test.etag}
			})

			var out outputs
			if err := Run(t.Context(), test.args, fixedEnv(server.env("UCS_ADMIN_TOKEN")), out.streams(test.stdin)); err != nil {
				t.Fatalf("Run() = %v", err)
			}

			request := server.received(t)
			if request.method != test.method || request.path != test.path {
				t.Errorf("request = %s %s, want %s %s", request.method, request.path, test.method, test.path)
			}

			if got := request.header.Get("Authorization"); got != "Bearer "+credential {
				t.Errorf("Authorization = %q", got)
			}

			if got := request.header.Get(test.preconditionHeader); got != test.precondition || request.header.Get("Content-Type") != "application/yaml" {
				t.Errorf("precondition %s = %q, content type %q", test.preconditionHeader, got, request.header.Get("Content-Type"))
			}

			if !bytes.Equal(request.body, fixture) {
				t.Errorf("body = %q, want the source", request.body)
			}

			if !strings.Contains(out.stderr.String(), test.etag) || out.stdout.Len() != 0 {
				t.Errorf("stdout = %q, stderr = %q; want the ETag reported on stderr and nothing on stdout", out.stdout.String(), out.stderr.String())
			}
		})
	}
}

// A download writes the source to stdout by default and with "--out -", and
// atomically to a file otherwise; it checks the content type, the ETag of the
// requested revision and the source itself before writing anything.
func TestDownload(t *testing.T) {
	t.Parallel()
	fixture := checkoutFixture(t)

	current := reply{status: http.StatusOK, contentType: "application/yaml", etag: `"r3"`, body: string(fixture)}
	for _, test := range []struct {
		name     string
		args     []string
		answer   reply
		wantPath string
		wantErr  string
	}{
		{
			name: "current to stdout", args: []string{"download", "checkout"}, answer: current, wantPath: "/admin/v1/applications/checkout",
		},
		{
			name: "current to stdout explicitly", args: []string{"download", "checkout", "--out", "-"}, answer: current, wantPath: "/admin/v1/applications/checkout",
		},
		{
			name: "retained revision", args: []string{"download", "checkout", "--revision", "2"}, wantPath: "/admin/v1/applications/checkout/versions/2",
			answer: reply{status: http.StatusOK, contentType: "application/yaml", etag: `"r2"`, body: string(fixture)},
		},
		{
			name: "revision differs from the ETag", args: []string{"download", "checkout", "--revision", "2"}, wantPath: "/admin/v1/applications/checkout/versions/2",
			answer: reply{status: http.StatusOK, contentType: "application/yaml", etag: `"r5"`, body: string(fixture)}, wantErr: "server returned a different revision",
		},
		{
			name: "tombstone", args: []string{"download", "checkout", "--revision", "3"}, wantPath: "/admin/v1/applications/checkout/versions/3",
			answer: reply{status: http.StatusOK, contentType: "application/json", etag: `"r3"`, body: `{"revision":3,"deleted":true}`}, wantErr: "tombstone",
		},
		{
			name: "not YAML", args: []string{"download", "checkout"}, wantPath: "/admin/v1/applications/checkout",
			answer: reply{status: http.StatusOK, contentType: "text/plain", body: "hello"}, wantErr: "server did not return source YAML",
		},
		{
			name: "source of another application", args: []string{"download", "checkout"}, wantPath: "/admin/v1/applications/checkout",
			answer:  reply{status: http.StatusOK, contentType: "application/yaml", etag: `"r1"`, body: "application: other\n"},
			wantErr: "server returned invalid source for the application",
		},
		{
			name: "precondition required", args: []string{"download", "checkout"}, wantPath: "/admin/v1/applications/checkout",
			answer: reply{status: http.StatusPreconditionRequired}, wantErr: "administration API returned HTTP 428",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newAdminServer(t, func(capturedRequest) reply { return test.answer })

			var out outputs

			err := Run(t.Context(), test.args, fixedEnv(server.env("UCS_ADMIN_TOKEN")), out.streams(""))
			if request := server.received(t); request.method != http.MethodGet || request.path != test.wantPath ||
				request.header.Get("Authorization") != "Bearer "+credential {
				t.Errorf("request = %s %s with %q credential", request.method, request.path, request.header.Get("Authorization"))
			}

			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Run() = %v, want an error containing %q", err, test.wantErr)
				}

				if out.stdout.Len() != 0 {
					t.Fatalf("a failed download wrote %q to stdout", out.stdout.String())
				}

				return
			}

			if err != nil {
				t.Fatalf("Run() = %v", err)
			}

			if out.stdout.String() != string(fixture) {
				t.Fatalf("stdout = %q, want the source %q", out.stdout.String(), fixture)
			}

			if !strings.Contains(out.stderr.String(), test.answer.etag) || strings.Contains(out.stderr.String(), credential) {
				t.Fatalf("stderr = %q, want the ETag reported and no credential", out.stderr.String())
			}
		})
	}

	t.Run("to a file", func(t *testing.T) {
		t.Parallel()
		server := newAdminServer(t, func(capturedRequest) reply { return current })
		path := filepath.Join(t.TempDir(), "download.yaml")

		var out outputs
		if err := Run(t.Context(), []string{"download", "checkout", "--out", path}, fixedEnv(server.env("UCS_ADMIN_TOKEN")), out.streams("")); err != nil {
			t.Fatalf("Run() = %v", err)
		}

		server.received(t)

		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, fixture) || out.stdout.Len() != 0 {
			t.Fatalf("file = %q, %v; stdout = %q", data, err, out.stdout.String())
		}
	})
	t.Run("failed download keeps the destination", func(t *testing.T) {
		t.Parallel()
		server := newAdminServer(t, func(capturedRequest) reply { return reply{status: http.StatusServiceUnavailable, body: "unavailable"} })

		path := filepath.Join(t.TempDir(), "download.yaml")
		if err := os.WriteFile(path, []byte("previous"), 0o600); err != nil {
			t.Fatal(err)
		}

		err := Run(t.Context(), []string{"download", "checkout", "--out", path}, fixedEnv(server.env("UCS_ADMIN_TOKEN")), discardStreams())
		if err == nil || !strings.Contains(err.Error(), "HTTP 503: unavailable") {
			t.Fatalf("Run() = %v, want the server's status and detail", err)
		}

		server.received(t)

		if data, err := os.ReadFile(path); err != nil || string(data) != "previous" {
			t.Fatalf("destination = %q, %v, want the previous content", data, err)
		}
	})
}

// A backup is written as the tar bytes the server sent, to stdout by default
// and with "--out -", and to a file otherwise; anything that is not a valid
// UCS archive is refused before it is written.
func TestBackup(t *testing.T) {
	t.Parallel()
	data := namespaceArchive(t)

	valid := reply{status: http.StatusOK, contentType: "application/x-tar", body: string(data)}
	for _, test := range []struct {
		name    string
		args    []string
		answer  reply
		wantErr string
	}{
		{name: "to stdout", args: []string{"backup"}, answer: valid},
		{name: "to stdout explicitly", args: []string{"backup", "--out", "-"}, answer: valid},
		{
			name: "not an archive content type", args: []string{"backup"},
			answer: reply{status: http.StatusOK, contentType: "text/plain", body: "hello"}, wantErr: "server did not return a UCS archive",
		},
		{
			name: "corrupt archive", args: []string{"backup"},
			answer:  reply{status: http.StatusOK, contentType: "application/x-tar", body: "not a tar archive"},
			wantErr: "server returned an invalid UCS archive: ",
		},
		{
			name: "unavailable", args: []string{"backup"},
			answer: reply{status: http.StatusServiceUnavailable, body: "namespace busy"}, wantErr: "HTTP 503: namespace busy",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newAdminServer(t, func(capturedRequest) reply { return test.answer })

			var out outputs

			err := Run(t.Context(), test.args, fixedEnv(server.env("UCS_BACKUP_TOKEN")), out.streams(""))
			if request := server.received(t); request.method != http.MethodGet || request.path != "/admin/v1/backup" ||
				request.header.Get("Authorization") != "Bearer "+credential {
				t.Errorf("request = %s %s with %q credential", request.method, request.path, request.header.Get("Authorization"))
			}

			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) || out.stdout.Len() != 0 {
					t.Fatalf("Run() = %v, stdout %q; want an error containing %q and no output", err, out.stdout.String(), test.wantErr)
				}

				return
			}

			if err != nil || out.stdout.Bytes() == nil || !bytes.Equal(out.stdout.Bytes(), data) {
				t.Fatalf("Run() = %v, stdout = %d bytes; want the archive of %d bytes", err, out.stdout.Len(), len(data))
			}
		})
	}

	t.Run("to a file", func(t *testing.T) {
		t.Parallel()
		server := newAdminServer(t, func(capturedRequest) reply { return valid })
		path := filepath.Join(t.TempDir(), "backup.tar")

		var out outputs
		if err := Run(t.Context(), []string{"backup", "--out", path}, fixedEnv(server.env("UCS_BACKUP_TOKEN")), out.streams("")); err != nil {
			t.Fatalf("Run() = %v", err)
		}

		server.received(t)

		if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, data) || out.stdout.Len() != 0 {
			t.Fatalf("file = %d bytes, %v; stdout = %q; want the archive and no stdout", len(saved), err, out.stdout.String())
		}
	})
}

// A restore posts the archive, from a file or from stdin, as a tar body.
func TestRestore(t *testing.T) {
	t.Parallel()
	data := namespaceArchive(t)

	path := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name     string
		args     []string
		stdin    string
		answer   reply
		wantErr  string
		reported string
	}{
		{
			name: "from a file", args: []string{"restore", "--from", path}, answer: reply{status: http.StatusNoContent}, reported: "namespace restored",
		},
		{
			name: "from stdin", args: []string{"restore", "--from", "-"}, stdin: string(data), answer: reply{status: http.StatusNoContent}, reported: "namespace restored",
		},
		{
			name: "populated destination", args: []string{"restore", "--from", path}, answer: reply{status: http.StatusConflict, body: "restore destination is populated"},
			wantErr: "HTTP 409: restore destination is populated",
		},
		{
			name: "too large", args: []string{"restore", "--from", path}, answer: reply{status: http.StatusRequestEntityTooLarge, body: "archive exceeds the size limit"},
			wantErr: "HTTP 413: archive exceeds the size limit",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newAdminServer(t, func(capturedRequest) reply { return test.answer })

			var out outputs

			err := Run(t.Context(), test.args, fixedEnv(server.env("UCS_RESTORE_TOKEN")), out.streams(test.stdin))
			if request := server.received(t); request.method != http.MethodPost || request.path != "/admin/v1/restore" ||
				request.header.Get("Authorization") != "Bearer "+credential || request.header.Get("Content-Type") != "application/x-tar" || !bytes.Equal(request.body, data) {
				t.Errorf("request = %s %s, %q, %q, %d body bytes", request.method, request.path, request.header.Get("Authorization"), request.header.Get("Content-Type"), len(request.body))
			}

			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Run() = %v, want an error containing %q", err, test.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("Run() = %v", err)
			}

			if !strings.Contains(out.stderr.String(), test.reported) || out.stdout.Len() != 0 {
				t.Fatalf("stdout = %q, stderr = %q", out.stdout.String(), out.stderr.String())
			}
		})
	}
}

// An unexpected status carries the start of the response body, bounded and
// on one line, with the client's own credential never echoed back.
func TestResponseErrorDetail(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		status     int
		body       string
		want       string
		wantAbsent string
	}{
		{
			name: "the body explains the status", status: http.StatusServiceUnavailable, body: "maintenance window\n",
			want: "administration API returned HTTP 503: maintenance window",
		},
		{
			name: "whitespace is collapsed", status: http.StatusUnprocessableEntity, body: "line one\n\nline two\ttabbed\n",
			want: "administration API returned HTTP 422: line one line two tabbed",
		},
		{
			name: "a long body is cut", status: http.StatusBadGateway, body: strings.Repeat("x", maxErrorDetailBytes) + "Y",
			want: "administration API returned HTTP 502: " + strings.Repeat("x", maxErrorDetailBytes), wantAbsent: "Y",
		},
		{
			name: "the credential is redacted", status: http.StatusForbidden, body: "rejected " + credential + " for today",
			want: "administration API returned HTTP 403: rejected [redacted] for today", wantAbsent: credential,
		},
		{
			name: "an empty 412 keeps its explanation", status: http.StatusPreconditionFailed,
			want: "revision precondition failed (HTTP 412)",
		},
		{
			name: "an empty body leaves the status alone", status: http.StatusServiceUnavailable,
			want: "administration API returned HTTP 503",
		},
		{
			name: "a 412 with a body carries it", status: http.StatusPreconditionFailed, body: "revision precondition failed\n",
			want: "administration API returned HTTP 412: revision precondition failed",
		},
		{
			name: "a multi-byte rune is not cut in half", status: http.StatusBadRequest, body: strings.Repeat("é", maxErrorDetailBytes),
			want: "administration API returned HTTP 400: " + strings.Repeat("é", maxErrorDetailBytes/2),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newAdminServer(t, func(capturedRequest) reply { return reply{status: test.status, body: test.body} })
			err := Run(t.Context(), []string{"download", "checkout"}, fixedEnv(server.env("UCS_ADMIN_TOKEN")), discardStreams())
			server.received(t)

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}

			if test.wantAbsent != "" && strings.Contains(err.Error(), test.wantAbsent) {
				t.Fatalf("Run() = %v, want it without %q", err, test.wantAbsent)
			}

			if strings.Contains(err.Error(), "\n") || len(err.Error()) > len(test.want)+len(strconv.Itoa(test.status)) {
				t.Fatalf("error = %q, want one bounded line", err)
			}
		})
	}
}

// A transport failure is reported with its cause.
func TestRequestFailureCarriesCause(t *testing.T) {
	t.Parallel()
	// Bind a port and release it, so the address is one nothing listens on.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	closed := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"UCS_ADMIN_URL": "http://" + closed, "UCS_ADMIN_TOKEN": credential}
	err = Run(t.Context(), []string{"download", "checkout"}, fixedEnv(env), discardStreams())

	var opErr *net.OpError
	if !strings.Contains(err.Error(), "administration request failed") || !errors.As(err, &opErr) {
		t.Fatalf("Run() = %v, want the transport failure wrapped", err)
	}

	if strings.Contains(err.Error(), credential) {
		t.Fatalf("Run() = %v leaks the credential", err)
	}
}
