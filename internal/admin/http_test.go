package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

func fullSource(repo *fakeStore) SourceOptions {
	return SourceOptions{Repo: repo, Application: "checkout", Actor: "operator", Token: operatorFixture, FullSource: true}
}

func scoped(repo *fakeStore, grants ...OverrideGrant) SourceOptions {
	return SourceOptions{Repo: repo, Application: "checkout", Actor: "operator", Token: operatorFixture, Grants: grants}
}

// ungranted is a scoped operator without a single grant.
func ungranted(repo *fakeStore) SourceOptions { return scoped(repo) }

// A request must present the configured credential exactly; a credential
// that is not configured authenticates nobody.
func TestSourceRoutesRequireCredential(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		opts   func(*fakeStore) SourceOptions
		token  string
		header string
	}{
		{name: "absent", opts: fullSource, token: ""},
		{name: "wrong", opts: fullSource, token: "other-fixture"},
		{name: "prefix", opts: fullSource, token: "operator-fixture-longer"},
		{name: "without the Bearer scheme", opts: fullSource, header: operatorFixture},
		{name: "no credential configured", opts: func(repo *fakeStore) SourceOptions {
			return SourceOptions{Repo: repo, Application: "checkout"}
		}, token: operatorFixture},
		{name: "no credential configured, none presented", opts: func(repo *fakeStore) SourceOptions {
			return SourceOptions{Repo: repo, Application: "checkout"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			repo := &fakeStore{}
			r := newRoutes(t, test.opts(repo))

			call := req(http.MethodGet, item).as(test.token)
			if test.header != "" {
				call.header("Authorization", test.header)
			}

			resp := r.serve(t, call)
			expect(t, resp, http.StatusUnauthorized, "")

			if resp.Header().Get("WWW-Authenticate") != "Bearer" || resp.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("a rejected credential must offer the Bearer scheme and forbid caching: %v", resp.Header())
			}

			if repo.published != nil {
				t.Fatal("an unauthenticated request published")
			}
		})
	}
}

// The routes serve the configured application only, on every route that names
// it, whichever way the credential is scoped.
func TestSourceRoutesRejectOtherApplications(t *testing.T) {
	t.Parallel()

	const other = applicationBase + "/other"
	for _, test := range []struct {
		name string
		opts func(*fakeStore) SourceOptions
		call *request
	}{
		{name: "full source GET", opts: fullSource, call: req(http.MethodGet, other)},
		{name: "full source HEAD", opts: fullSource, call: req(http.MethodHead, other)},
		{name: "full source PUT", opts: fullSource, call: req(http.MethodPut, other).header("If-Match", `"r1"`)},
		{name: "full source DELETE", opts: fullSource, call: req(http.MethodDelete, other).header("If-Match", `"r1"`)},
		{name: "full source versions", opts: fullSource, call: req(http.MethodGet, other+"/versions")},
		{name: "full source rollback", opts: fullSource, call: req(http.MethodPost, other+"/rollback/1").header("If-Match", `"r1"`)},
		{name: "full source local", opts: fullSource, call: req(http.MethodGet, other+"/local")},
		{name: "scoped HEAD", opts: func(repo *fakeStore) SourceOptions { return scoped(repo) }, call: req(http.MethodHead, other)},
		{name: "scoped PATCH", opts: func(repo *fakeStore) SourceOptions { return scoped(repo) }, call: req(http.MethodPatch, other).header("If-Match", `"r1"`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r := newRoutes(t, test.opts(&fakeStore{}))
			expect(t, r.serve(t, test.call), http.StatusForbidden, "")
		})
	}
}

// A scoped operator keeps HEAD and PATCH and loses every other route; an
// empty grant list keeps HEAD and PATCH reachable but denies every edit.
func TestSourceRoutesScopeOfGrants(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)
	created := func(t *testing.T) *fakeStore {
		repo := &fakeStore{}
		if _, err := repo.Publish(t.Context(), store.Mutation{
			Application: "checkout", Actor: "fixture", Operation: store.Create, YAML: fixture,
		}); err != nil {
			t.Fatal(err)
		}

		return repo
	}

	patch := "global: {features: {coupons: false}}"
	for _, test := range []struct {
		name   string
		opts   func(*fakeStore) SourceOptions
		call   *request
		status int
	}{
		{name: "create", opts: ungranted, call: req(http.MethodPost, applicationBase).header("If-None-Match", "*"), status: http.StatusForbidden},
		{name: "get source", opts: ungranted, call: req(http.MethodGet, item), status: http.StatusForbidden},
		{name: "delete", opts: ungranted, call: req(http.MethodDelete, item).header("If-Match", `"r1"`), status: http.StatusForbidden},
		{name: "replace", opts: ungranted, call: req(http.MethodPut, item).header("If-Match", `"r1"`).send(string(fixture)), status: http.StatusForbidden},
		{name: "rollback", opts: ungranted, call: req(http.MethodPost, item+"/rollback/1").header("If-Match", `"r1"`), status: http.StatusForbidden},
		{name: "versions", opts: ungranted, call: req(http.MethodGet, item+"/versions"), status: http.StatusForbidden},
		{name: "version", opts: ungranted, call: req(http.MethodGet, item+"/versions/1"), status: http.StatusForbidden},
		{name: "local export", opts: ungranted, call: req(http.MethodGet, item+"/local"), status: http.StatusForbidden},
		{name: "effective export", opts: ungranted, call: req(http.MethodGet, item+"/effective"), status: http.StatusForbidden},
		{name: "provenance", opts: ungranted, call: req(http.MethodGet, item+"/parameter?path=http.retries"), status: http.StatusForbidden},
		{name: "HEAD", opts: ungranted, call: req(http.MethodHead, item), status: http.StatusOK},
		{
			name: "PATCH under a matching grant",
			opts: func(repo *fakeStore) SourceOptions { return scoped(repo, OverrideGrant{Class: ClassBusiness}) },
			call: req(http.MethodPatch, item).header("If-Match", `"r1"`).send(patch), status: http.StatusNoContent,
		},
		{
			name: "PATCH under another class",
			opts: func(repo *fakeStore) SourceOptions { return scoped(repo, OverrideGrant{Class: ClassSystem}) },
			call: req(http.MethodPatch, item).header("If-Match", `"r1"`).send(patch), status: http.StatusForbidden,
		},
		{
			name: "PATCH with no grants", opts: ungranted,
			call: req(http.MethodPatch, item).header("If-Match", `"r1"`).send(patch), status: http.StatusForbidden,
		},
		{
			name: "local edit under a matching grant",
			opts: func(repo *fakeStore) SourceOptions { return scoped(repo, OverrideGrant{Class: ClassBusiness}) },
			call: req(http.MethodPut, item+"/local").header("If-Match", `"r1"`).send("features: {coupons: false}"), status: http.StatusNoContent,
		},
		{
			name: "local edit with no grants", opts: ungranted,
			call: req(http.MethodPut, item+"/local").header("If-Match", `"r1"`).send("features: {coupons: false}"), status: http.StatusForbidden,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo := created(t)
			r := newRoutes(t, test.opts(repo))

			resp := r.serve(t, test.call)
			if resp.Code != test.status {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.status, resp.Body.String())
			}

			if test.status == http.StatusForbidden && len(repo.published) != 1 {
				t.Fatalf("a forbidden request published %+v", repo.published[1:])
			}
		})
	}
}

// Every write that replaces or removes the head needs exactly one revision
// ETag in If-Match, and a create needs exactly If-None-Match: *.
func TestSourceRoutesPreconditions(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)

	const precondition = "If-Match"

	for _, test := range []struct {
		name   string
		opts   func(*fakeStore) SourceOptions
		call   *request
		status int
	}{
		{name: "PUT without If-Match", opts: fullSource, call: req(http.MethodPut, item).send(string(fixture)), status: http.StatusPreconditionRequired},
		{name: "PATCH without If-Match", opts: ungranted, call: req(http.MethodPatch, item).send("zones: null"), status: http.StatusPreconditionRequired},
		{name: "DELETE without If-Match", opts: fullSource, call: req(http.MethodDelete, item), status: http.StatusPreconditionRequired},
		{name: "rollback without If-Match", opts: fullSource, call: req(http.MethodPost, item+"/rollback/1"), status: http.StatusPreconditionRequired},
		{name: "local edit without If-Match", opts: fullSource, call: req(http.MethodPut, item+"/local").send("http: {}"), status: http.StatusPreconditionRequired},
		{name: "parameter edit without If-Match", opts: fullSource, call: req(http.MethodPut, item+"/parameter?path=http.retries").send("3"), status: http.StatusPreconditionRequired},
		{name: "parameter reset without If-Match", opts: fullSource, call: req(http.MethodDelete, item+"/parameter?path=http.retries"), status: http.StatusPreconditionRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			expect(t, newRoutes(t, test.opts(&fakeStore{})).serve(t, test.call), test.status, "")
		})
	}

	for _, tag := range []string{`"x1"`, `r1`, `"r0"`, `"r01"`, `"r-1"`, `W/"r1"`, `"r1`, `*`, `"r18446744073709551616"`} {
		t.Run("malformed If-Match "+tag, func(t *testing.T) {
			t.Parallel()

			repo := &fakeStore{}
			r := newRoutes(t, fullSource(repo))

			for _, call := range []*request{
				req(http.MethodPut, item).send(string(fixture)),
				req(http.MethodDelete, item),
				req(http.MethodPost, item+"/rollback/1"),
				req(http.MethodPut, item+"/local").send("http: {}"),
			} {
				call.header(precondition, tag)
				expect(t, r.serve(t, call), http.StatusPreconditionFailed, "")
			}

			if repo.published != nil {
				t.Fatalf("a malformed precondition published %+v", repo.published)
			}
		})
	}

	t.Run("two If-Match headers", func(t *testing.T) {
		t.Parallel()

		call := req(http.MethodDelete, item).repeated(precondition, `"r1"`, `"r1"`)
		expect(t, newRoutes(t, fullSource(&fakeStore{})).serve(t, call), http.StatusPreconditionFailed, "")
	})

	for _, tag := range []string{`"r1"`, `"r0"`} {
		t.Run("create with If-None-Match "+tag, func(t *testing.T) {
			t.Parallel()

			call := req(http.MethodPost, applicationBase).header("If-None-Match", tag).send(string(fixture))
			expect(t, newRoutes(t, fullSource(&fakeStore{})).serve(t, call), http.StatusPreconditionFailed, "")
		})
	}

	expect(t, newRoutes(t, fullSource(&fakeStore{})).serve(t, req(http.MethodPost, applicationBase).send(string(fixture))),
		http.StatusPreconditionRequired, "")
	t.Run("two If-None-Match headers", func(t *testing.T) {
		t.Parallel()

		call := req(http.MethodPost, applicationBase).repeated("If-None-Match", "*", "*").send(string(fixture))
		expect(t, newRoutes(t, fullSource(&fakeStore{})).serve(t, call), http.StatusPreconditionFailed, "")
	})
}

// A stale ETag, or a revision the application no longer has, fails the
// precondition before anything is published.
func TestSourceRoutesStalePrecondition(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)
	repo := &fakeStore{}
	r := newRoutes(t, fullSource(repo))

	stale := func(call *request) { call.header("If-Match", `"r1"`) }
	for _, call := range []*request{
		req(http.MethodPut, item).send(string(fixture)),
		req(http.MethodDelete, item),
		req(http.MethodPost, item+"/rollback/1"),
		req(http.MethodPatch, item).send("zones: null"),
		req(http.MethodPut, item+"/local").send("http: {}"),
	} {
		stale(call)
		expect(t, r.serve(t, call), http.StatusPreconditionFailed, "")
	}

	if repo.published != nil {
		t.Fatalf("a request on an application without revisions published %+v", repo.published)
	}

	if _, err := repo.Publish(t.Context(), store.Mutation{Application: "checkout", Actor: "fixture", Operation: store.Create, YAML: fixture}); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.Publish(t.Context(), store.Mutation{Application: "checkout", Actor: "fixture", Operation: store.Update, Expected: 1, YAML: fixture}); err != nil {
		t.Fatal(err)
	}

	for _, call := range []*request{
		req(http.MethodPut, item).send(string(fixture)),
		req(http.MethodDelete, item),
		req(http.MethodPost, item+"/rollback/1"),
		req(http.MethodPatch, item).send("zones: null"),
		req(http.MethodPut, item+"/local").send("http: {}"),
	} {
		stale(call)
		expect(t, r.serve(t, call), http.StatusPreconditionFailed, "")
	}

	if len(repo.published) != 2 {
		t.Fatalf("a stale precondition published: %+v", repo.published)
	}
	// The rollback target is a path value and must be a canonical positive
	// number of a retained, live revision.
	head := `"r2"`
	for _, target := range []string{"0", "-1", "01", "1x", "18446744073709551616"} {
		resp := r.serve(t, req(http.MethodPost, item+"/rollback/"+target).header("If-Match", head))
		expect(t, resp, http.StatusBadRequest, "")
	}

	expect(t, r.serve(t, req(http.MethodPost, item+"/rollback/9").header("If-Match", head)), http.StatusNotFound, "")
	expect(t, r.serve(t, req(http.MethodPost, item+"/rollback/1").header("If-Match", head)), http.StatusNoContent, `"r3"`)

	if len(repo.published) != 3 {
		t.Fatalf("a malformed or missing target published: %+v", repo.published)
	}
}

// A source is validated before it is published, and a document for another
// application is out of scope on create and on replacement alike.
func TestSourceRoutesValidateSource(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)
	other := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: other"), 1)
	repo := &fakeStore{}
	r := newRoutes(t, fullSource(repo))
	rejected := r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send("invalid"))
	expect(t, rejected, http.StatusUnprocessableEntity, "")

	if !strings.Contains(rejected.Body.String(), "invalid source document: ") || strings.Contains(r.logs.String(), "request rejected") {
		t.Fatalf("an invalid source must carry its validation text and not be logged as internal: %q / %q", rejected.Body.String(), r.logs.String())
	}

	expect(t, r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(other))), http.StatusForbidden, "")
	expect(t, r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture))), http.StatusCreated, `"r1"`)

	for _, call := range []*request{
		req(http.MethodPut, item).header("If-Match", `"r1"`).send("invalid"),
		req(http.MethodPut, item).header("If-Match", `"r1"`).send("application: checkout\nschema: null\n"),
	} {
		expect(t, r.serve(t, call), http.StatusUnprocessableEntity, "")
	}

	expect(t, r.serve(t, req(http.MethodPut, item).header("If-Match", `"r1"`).send(string(other))), http.StatusForbidden, "")

	if len(repo.published) != 1 {
		t.Fatalf("rejected documents were published: %+v", repo.published)
	}

	for _, patch := range []string{"invalid", "schema: null", "global: {features: {unknown: null}}"} {
		expect(t, r.serve(t, req(http.MethodPatch, item).header("If-Match", `"r1"`).send(patch)), http.StatusUnprocessableEntity, "")
	}

	expect(t, r.serve(t, req(http.MethodPatch, item).header("If-Match", `"r1"`).send("global: {features: {coupons: true}}")), http.StatusNoContent, `"r1"`)

	if len(repo.published) != 1 {
		t.Fatalf("a rejected or unchanged patch was published: %+v", repo.published)
	}
}

// The status of a failed publication follows its cause, and only the causes
// the client can act on are explained; the rest is logged in full.
func TestSourceRoutesPublishFailures(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)

	cause := errors.New("connection lost")
	for _, test := range []struct {
		name   string
		err    error
		status int
		body   string // substring of the body
		logged bool   // whether the cause must appear in the log
	}{
		{name: "stale revision", err: store.ErrConflict, status: http.StatusPreconditionFailed, body: "revision precondition failed"},
		{name: "scope deleted", err: fmt.Errorf("ensure scopes: %w", store.ErrScopeDeleted), status: http.StatusConflict, body: "configuration scope is deleted"},
		{name: "tombstone", err: store.ErrTombstone, status: http.StatusUnprocessableEntity, body: "cannot roll back to a tombstone"},
		{name: "not storable", err: store.ErrInvalidStorage, status: http.StatusUnprocessableEntity, body: "configuration cannot be stored as BSON"},
		{name: "target missing", err: store.ErrMissing, status: http.StatusNotFound, body: "target revision missing"},
		{
			name:   "unconfirmed commit with its revision",
			err:    &store.IndeterminateCommit{Revision: 7, Err: cause},
			status: http.StatusServiceUnavailable,
			body:   "commit outcome unknown; re-read the head before retrying (revision 7 may be visible)",
		},
		{
			name: "unconfirmed commit without a revision", err: fmt.Errorf("commit: %w", store.ErrCommitIndeterminate),
			status: http.StatusServiceUnavailable, body: "commit outcome unknown; re-read the head before retrying",
		},
		{
			name: "source the store rejects", err: fmt.Errorf("parse source: %w", source.ErrInvalidSource),
			status: http.StatusUnprocessableEntity, body: "parse source: invalid source document",
		},
		{name: "anything else", err: errStorage, status: http.StatusServiceUnavailable, body: "publication unavailable", logged: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			repo := &fakeStore{publishErrs: []error{test.err}}
			r := newRoutes(t, fullSource(repo))
			resp := r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture)))
			expect(t, resp, test.status, "")

			if !strings.Contains(resp.Body.String(), test.body) {
				t.Fatalf("body = %q, want it to contain %q", resp.Body.String(), test.body)
			}

			if strings.Contains(resp.Body.String(), errStorage.Error()) || strings.Contains(resp.Body.String(), cause.Error()) {
				t.Fatalf("body = %q leaks the internal cause", resp.Body.String())
			}

			logs := r.logs.String()
			if strings.Contains(logs, "publication failed") != test.logged || strings.Contains(logs, errStorage.Error()) != test.logged {
				t.Fatalf("logs = %q, want the internal cause logged exactly when it is not reported: %v", logs, test.logged)
			}
		})
	}
}

// A failed read is a missing source, a deleted scope, or an unavailable one.
func TestSourceRoutesReadFailures(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		store  *fakeStore
		target string
		status int
		body   string
	}{
		{name: "no source yet", store: &fakeStore{}, target: item, status: http.StatusNotFound, body: "source or revision missing"},
		{name: "no history yet", store: &fakeStore{}, target: item + "/versions", status: http.StatusNotFound, body: "source or revision missing"},
		{
			name: "scope deleted", store: &fakeStore{currentErr: fmt.Errorf("fragments: %w", store.ErrScopeDeleted)}, target: item,
			status: http.StatusConflict, body: "configuration scope is deleted",
		},
		{
			name: "unavailable", store: &fakeStore{currentErr: errStorage}, target: item,
			status: http.StatusServiceUnavailable, body: "source unavailable",
		},
		{
			name: "history unavailable", store: &fakeStore{listErr: errStorage}, target: item + "/versions",
			status: http.StatusServiceUnavailable, body: "source unavailable",
		},
		{name: "malformed revision", store: &fakeStore{}, target: item + "/versions/x1", status: http.StatusBadRequest, body: "invalid revision"},
		{name: "zero revision", store: &fakeStore{}, target: item + "/versions/0", status: http.StatusBadRequest, body: "invalid revision"},
		{name: "padded revision", store: &fakeStore{}, target: item + "/versions/01", status: http.StatusBadRequest, body: "invalid revision"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r := newRoutes(t, fullSource(test.store))
			resp := r.serve(t, req(http.MethodGet, test.target))
			expect(t, resp, test.status, "")

			if !strings.Contains(resp.Body.String(), test.body) {
				t.Fatalf("body = %q, want it to contain %q", resp.Body.String(), test.body)
			}

			if strings.Contains(resp.Body.String(), errStorage.Error()) {
				t.Fatalf("body = %q leaks the internal cause", resp.Body.String())
			}

			reported := errors.Is(test.store.currentErr, errStorage) || errors.Is(test.store.listErr, errStorage)
			if strings.Contains(r.logs.String(), errStorage.Error()) != reported {
				t.Fatalf("logs = %q, want the internal cause logged exactly when it is not reported", r.logs.String())
			}
		})
	}
}

// The full lifecycle over the fake store: create, read, replace, history,
// rollback, delete and recreate, with the ETag of the new head on every
// successful write.
func TestSourceRoutesLifecycle(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)
	repo := &fakeStore{}
	r := newRoutes(t, fullSource(repo))
	created := r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture)))
	expect(t, created, http.StatusCreated, `"r1"`)

	if created.Header().Get("Location") != item {
		t.Fatalf("Location = %q, want %q", created.Header().Get("Location"), item)
	}

	current := r.serve(t, req(http.MethodGet, item))
	expect(t, current, http.StatusOK, `"r1"`)

	if current.Header().Get("Content-Type") != "application/yaml" || !bytes.Equal(current.Body.Bytes(), fixture) {
		t.Fatalf("GET returned %q %q", current.Header().Get("Content-Type"), current.Body.String())
	}

	head := r.serve(t, req(http.MethodHead, item))
	expect(t, head, http.StatusOK, `"r1"`)

	if head.Body.Len() != 0 || head.Header().Get("Content-Type") != "application/yaml" {
		t.Fatalf("HEAD returned %d body bytes, content type %q", head.Body.Len(), head.Header().Get("Content-Type"))
	}

	expect(t, r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture))), http.StatusPreconditionFailed, "")
	updated := bytes.Replace(fixture, []byte("retries: 3"), []byte("retries: 5"), 1)
	expect(t, r.serve(t, req(http.MethodPut, item).header("If-Match", `"r1"`).send(string(updated))), http.StatusNoContent, `"r2"`)
	history := r.serve(t, req(http.MethodGet, item+"/versions"))
	expect(t, history, http.StatusOK, "")

	var list struct {
		Versions []store.RevisionMetadata `json:"versions"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &list); err != nil || len(list.Versions) != 2 {
		t.Fatalf("history = %q, err %v", history.Body.String(), err)
	}

	if list.Versions[0].Number != 2 || list.Versions[1].Number != 1 || list.Versions[0].Actor != "operator" ||
		list.Versions[1].Operation != "create" || list.Versions[0].CreatedAt.IsZero() {
		t.Fatalf("unexpected history %+v", list.Versions)
	}

	first := r.serve(t, req(http.MethodGet, item+"/versions/1"))
	expect(t, first, http.StatusOK, `"r1"`)

	if !bytes.Equal(first.Body.Bytes(), fixture) {
		t.Fatalf("retained revision = %q", first.Body.String())
	}

	expect(t, r.serve(t, req(http.MethodGet, item+"/versions/9")), http.StatusNotFound, "")
	expect(t, r.serve(t, req(http.MethodPost, item+"/rollback/1").header("If-Match", `"r2"`)), http.StatusNoContent, `"r3"`)
	rolled := r.serve(t, req(http.MethodGet, item))
	expect(t, rolled, http.StatusOK, `"r3"`)

	if !bytes.Equal(rolled.Body.Bytes(), fixture) || repo.revisions[2].Operation != "rollback" || repo.revisions[2].RollbackFrom != 1 {
		t.Fatalf("rollback published %q as %+v", rolled.Body.String(), repo.revisions[2])
	}

	expect(t, r.serve(t, req(http.MethodDelete, item).header("If-Match", `"r3"`)), http.StatusNoContent, `"r4"`)
	expect(t, r.serve(t, req(http.MethodGet, item)), http.StatusNotFound, "")
	tombstone := r.serve(t, req(http.MethodGet, item+"/versions/4"))
	expect(t, tombstone, http.StatusOK, `"r4"`)

	var metadata store.RevisionMetadata
	if err := json.Unmarshal(tombstone.Body.Bytes(), &metadata); err != nil || !metadata.Deleted || metadata.Number != 4 ||
		tombstone.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("tombstone = %q, %v", tombstone.Body.String(), err)
	}

	expect(t, r.serve(t, req(http.MethodDelete, item).header("If-Match", `"r4"`)), http.StatusPreconditionFailed, "")
	expect(t, r.serve(t, req(http.MethodPost, item+"/rollback/4").header("If-Match", `"r1"`)), http.StatusPreconditionFailed, "")
	recreated := r.serve(t, req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture)))
	expect(t, recreated, http.StatusCreated, `"r5"`)

	for i, revision := range repo.revisions {
		if revision.Application != "checkout" || revision.Actor != "operator" || revision.Number != int64(i+1) {
			t.Fatalf("revision %d = %+v", i+1, revision)
		}
	}
}

// deadlineRecorder records the connection deadlines a handler sets.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	read, written time.Time
}

func (d *deadlineRecorder) SetReadDeadline(deadline time.Time) error {
	d.read = deadline
	return nil
}

func (d *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	d.written = deadline
	return nil
}

// aboutWriteDeadline fails unless offset is writeDeadline within a second.
func aboutWriteDeadline(t *testing.T, what string, offset time.Duration) {
	t.Helper()

	if offset-writeDeadline > time.Second || offset-writeDeadline < -time.Second {
		t.Fatalf("%s is %s from the start of the request, want about %s", what, offset, writeDeadline)
	}
}

// Every write route extends the connection's deadlines to one bounded budget
// and passes the same bound to the publication; the read routes leave the
// server's defaults alone.
func TestSourceRoutesWriteDeadline(t *testing.T) {
	t.Parallel()
	fixture := checkout(t)
	repo := &fakeStore{}
	r := newRoutes(t, fullSource(repo))
	serve := func(call *request) {
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		started := time.Now()

		r.serveTo(t, call, w)

		if w.Code >= 400 {
			t.Fatalf("%s %s = %d: %q", call.method, call.target, w.Code, w.Body.String())
		}

		aboutWriteDeadline(t, "the read deadline", w.read.Sub(started))
		aboutWriteDeadline(t, "the write deadline", w.written.Sub(started))

		n := len(repo.deadlines)
		if n == 0 {
			t.Fatalf("%s %s published under a context without a deadline", call.method, call.target)
		}

		aboutWriteDeadline(t, "the publication's deadline", repo.deadlines[n-1].Sub(started))
	}
	serve(req(http.MethodPost, applicationBase).header("If-None-Match", "*").send(string(fixture)))

	for _, call := range []*request{
		req(http.MethodGet, item), req(http.MethodHead, item), req(http.MethodGet, item+"/versions"), req(http.MethodGet, item+"/local"),
	} {
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		r.serveTo(t, call, w)

		if w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d", call.method, call.target, w.Code)
		}

		if !w.read.IsZero() || !w.written.IsZero() {
			t.Fatalf("%s %s extended the deadlines of a read", call.method, call.target)
		}
	}

	if len(repo.deadlines) != 1 {
		t.Fatalf("a read published: %v", repo.deadlines)
	}

	for _, call := range []*request{
		req(http.MethodPut, item).header("If-Match", `"r1"`).send(string(fixture)),
		req(http.MethodPatch, item).header("If-Match", `"r2"`).send("zones: null"),
		req(http.MethodPost, item+"/rollback/1").header("If-Match", `"r3"`),
		req(http.MethodPut, item+"/local").header("If-Match", `"r4"`).send("http: {retries: 2}"),
		req(http.MethodDelete, item+"/parameter?path=http.retries").header("If-Match", `"r5"`),
		req(http.MethodDelete, item).header("If-Match", `"r6"`),
	} {
		serve(call)
	}
}
