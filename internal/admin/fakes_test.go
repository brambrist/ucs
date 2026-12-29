package admin

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/store"
)

const (
	// operatorFixture is the credential the routes under test accept.
	operatorFixture = "operator-fixture"
	item            = applicationBase + "/checkout"
)

// fakeStore is a SourceStore over one in-memory revision history. It numbers
// revisions from one, keeps tombstones, and enforces the revision
// precondition; failures are injected per operation.
type fakeStore struct {
	mu        sync.Mutex
	revisions []store.Revision // revisions[n-1] is revision n
	deleted   bool
	published []store.Mutation // the publications that passed their precondition
	// deadlines are the deadlines of the contexts Publish ran under.
	deadlines []time.Time
	// failures, returned before the operation runs; publishErrs is consumed
	// one entry per Publish and an empty list publishes normally.
	currentErr, versionErr, listErr error
	publishErrs                     []error
}

func (s *fakeStore) Current(context.Context, string) (store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.currentErr != nil {
		return store.Revision{}, s.currentErr
	}

	if len(s.revisions) == 0 || s.deleted {
		return store.Revision{}, store.ErrMissing
	}

	return s.revisions[len(s.revisions)-1], nil
}

func (s *fakeStore) Version(_ context.Context, _ string, number int64) (store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.versionErr != nil {
		return store.Revision{}, s.versionErr
	}

	if number < 1 || number > int64(len(s.revisions)) {
		return store.Revision{}, store.ErrMissing
	}

	return s.revisions[number-1], nil
}

func (s *fakeStore) ListVersions(context.Context, string) ([]store.RevisionMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listErr != nil {
		return nil, s.listErr
	}

	if len(s.revisions) == 0 {
		return nil, store.ErrMissing
	}

	versions := make([]store.RevisionMetadata, 0, len(s.revisions))
	for i := len(s.revisions) - 1; i >= 0; i-- {
		versions = append(versions, s.revisions[i].Metadata())
	}

	return versions, nil
}

func (s *fakeStore) Publish(ctx context.Context, m store.Mutation) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if deadline, ok := ctx.Deadline(); ok {
		s.deadlines = append(s.deadlines, deadline)
	}

	if len(s.publishErrs) > 0 {
		err := s.publishErrs[0]
		s.publishErrs = s.publishErrs[1:]

		return 0, err
	}

	head := int64(len(s.revisions))
	switch {
	case m.Operation == store.Create:
		if head != 0 && !s.deleted {
			return 0, store.ErrConflict
		}
	case s.deleted || m.Expected != head:
		return 0, store.ErrConflict
	}

	next := store.Revision{
		Application: m.Application, Number: head + 1, Deleted: m.Operation == store.Delete,
		Actor: m.Actor, Operation: string(m.Operation), CreatedAt: time.Now().UTC(), RollbackFrom: m.Target,
	}
	if m.Operation == store.Rollback {
		if m.Target < 1 || m.Target > head {
			return 0, store.ErrMissing
		}

		if s.revisions[m.Target-1].Deleted {
			return 0, store.ErrTombstone
		}

		next.YAML = s.revisions[m.Target-1].YAML
	} else {
		next.YAML = m.YAML
	}
	// Only a publication that passes every check is recorded as committed.
	s.published = append(s.published, m)
	s.revisions = append(s.revisions, next)
	s.deleted = next.Deleted

	return next.Number, nil
}

// fakeArchive is an ArchiveStore that records what was restored.
type fakeArchive struct {
	exported   store.ArchiveSnapshot
	exportErr  error
	restoreErr error
	restored   []store.ArchiveSnapshot
	// bounded reports whether the restore ran under a context with a deadline.
	bounded bool
}

func (a *fakeArchive) ExportNamespace(context.Context) (store.ArchiveSnapshot, error) {
	return a.exported, a.exportErr
}

func (a *fakeArchive) RestoreNamespace(ctx context.Context, snapshot store.ArchiveSnapshot) error {
	a.restored = append(a.restored, snapshot)
	_, a.bounded = ctx.Deadline()

	return a.restoreErr
}

// get records the response of the routes to a GET on target.
func get(t *testing.T, handler http.Handler, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	return resp
}

// routes is a registered set of routes with a log of what they reported.
type routes struct {
	mux  *http.ServeMux
	logs *bytes.Buffer
}

func newRoutes(t *testing.T, opts SourceOptions) *routes {
	t.Helper()

	r := &routes{mux: http.NewServeMux(), logs: &bytes.Buffer{}}
	opts.Logger = slog.New(slog.NewJSONHandler(r.logs, nil))
	RegisterSourceRoutes(r.mux, opts)

	return r
}

// request is one call to the routes.
type request struct {
	method, target string
	token          string
	headers        map[string]string
	// multi holds a header sent as several lines.
	multi map[string][]string
	body  []byte
}

func req(method, target string) *request {
	return &request{method: method, target: target, token: operatorFixture}
}

func (c *request) header(name, value string) *request {
	if c.headers == nil {
		c.headers = map[string]string{}
	}

	c.headers[name] = value

	return c
}

// repeated sends the header on several lines.
func (c *request) repeated(name string, values ...string) *request {
	if c.multi == nil {
		c.multi = map[string][]string{}
	}

	c.multi[name] = values

	return c
}

func (c *request) send(body string) *request {
	c.body = []byte(body)
	return c
}

func (c *request) as(token string) *request {
	c.token = token
	return c
}

// serve sends the request and records the response.
func (r *routes) serve(t *testing.T, c *request) *httptest.ResponseRecorder {
	t.Helper()

	resp := httptest.NewRecorder()
	r.serveTo(t, c, resp)

	return resp
}

// serveTo sends the request to a writer of the test's choosing.
func (r *routes) serveTo(t *testing.T, c *request, w http.ResponseWriter) {
	t.Helper()

	httpReq := httptest.NewRequestWithContext(t.Context(), c.method, c.target, bytes.NewReader(c.body))
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}

	for name, value := range c.headers {
		httpReq.Header.Set(name, value)
	}

	for name, values := range c.multi {
		httpReq.Header[name] = values
	}

	r.mux.ServeHTTP(w, httpReq)
}

// expect fails unless the response has the status and ETag.
func expect(t *testing.T, resp *httptest.ResponseRecorder, status int, etag string) {
	t.Helper()

	if resp.Code != status || resp.Header().Get("ETag") != etag {
		t.Fatalf("status = %d, ETag = %q, want %d and %q; body = %q", resp.Code, resp.Header().Get("ETag"), status, etag, resp.Body.String())
	}
}

// checkout is the checkout application source of the repository fixtures.
func checkout(t *testing.T) []byte {
	t.Helper()

	data, err := os.ReadFile("../../testdata/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// errStorage is an unexpected storage failure.
var errStorage = errors.New("disk on fire")
