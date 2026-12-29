package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/admin"
	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

func testAdministrativeLifecycle(ctx context.Context, t *testing.T, repo *store.Repository, fixture []byte) {
	const (
		app        = "lifecycle-checkout"
		collection = "/admin/v1/applications"
		item       = collection + "/" + app
		actor      = "lifecycle-operator"
	)

	const credential = "lifecycle-fixture" //nolint:gosec // a test fixture, not a credential

	body := bytes.Replace(fixture, []byte("application: checkout"), []byte("application: "+app), 1)
	operator := http.NewServeMux()
	admin.RegisterSourceRoutes(operator, admin.SourceOptions{
		Repo: repo, Application: app, Actor: actor, Token: credential, FullSource: true,
	})

	scoped := http.NewServeMux()
	admin.RegisterSourceRoutes(scoped, admin.SourceOptions{
		Repo: repo, Application: app, Actor: actor, Token: credential, Grants: []admin.OverrideGrant{{Class: admin.ClassBusiness}},
	})

	request := func(mux *http.ServeMux, method, path, precondition string, data []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+credential)

		if precondition != "" {
			header := "If-Match"
			if method == http.MethodPost {
				header = "If-None-Match"
			}

			req.Header.Set(header, precondition)
		}

		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)

		return resp
	}
	check := func(resp *httptest.ResponseRecorder, status int, etag string) {
		t.Helper()

		if resp.Code != status || resp.Header().Get("ETag") != etag {
			t.Fatalf("status = %d, ETag = %q, want %d and %q; body = %s",
				resp.Code, resp.Header().Get("ETag"), status, etag, resp.Body.String())
		}
	}

	check(request(operator, http.MethodGet, item+"/versions", "", nil), http.StatusNotFound, "")
	check(request(operator, http.MethodPost, collection, "", body), http.StatusPreconditionRequired, "")
	check(request(operator, http.MethodPost, collection, `"r1"`, body), http.StatusPreconditionFailed, "")
	check(request(operator, http.MethodPost, collection, "*", fixture), http.StatusForbidden, "")
	check(request(operator, http.MethodPost, collection, "*", []byte("invalid")), http.StatusUnprocessableEntity, "")
	check(request(scoped, http.MethodPost, collection, "*", body), http.StatusForbidden, "")

	results := make(chan *httptest.ResponseRecorder, 2)

	for range 2 {
		go func() { results <- request(operator, http.MethodPost, collection, "*", body) }()
	}

	first, second := <-results, <-results
	if first.Code != http.StatusCreated {
		first, second = second, first
	}

	check(first, http.StatusCreated, `"r1"`)
	check(second, http.StatusPreconditionFailed, "")

	if first.Header().Get("Location") != item {
		t.Fatalf("Location = %q, want %q", first.Header().Get("Location"), item)
	}

	check(request(scoped, http.MethodDelete, item, `"r1"`, nil), http.StatusForbidden, "")
	check(request(scoped, http.MethodHead, item+"/versions/1", "", nil), http.StatusForbidden, "")
	check(request(scoped, http.MethodGet, item+"/versions", "", nil), http.StatusForbidden, "")
	check(request(operator, http.MethodDelete, item, "", nil), http.StatusPreconditionRequired, "")
	check(request(operator, http.MethodDelete, item, `"r2"`, nil), http.StatusPreconditionFailed, "")
	check(request(operator, http.MethodDelete, item, `"r1"`, nil), http.StatusNoContent, `"r2"`)
	check(request(operator, http.MethodGet, item, "", nil), http.StatusNotFound, "")
	check(request(operator, http.MethodDelete, item, `"r2"`, nil), http.StatusPreconditionFailed, "")
	check(request(operator, http.MethodPost, collection, "*", body), http.StatusCreated, `"r3"`)
	check(request(operator, http.MethodPut, item, `"r3"`, body), http.StatusNoContent, `"r4"`)

	check(request(operator, http.MethodGet, item+"/versions/1", "", nil), http.StatusNotFound, "")
	history := request(operator, http.MethodGet, item+"/versions", "", nil)
	check(history, http.StatusOK, "")

	var list struct{ Versions []store.RevisionMetadata }
	if err := json.Unmarshal(history.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}

	if len(list.Versions) != 3 {
		t.Fatalf("history length = %d, want 3", len(list.Versions))
	}

	for i, entry := range list.Versions {
		number := int64(4 - i)

		operation := []string{"update", "create", "delete"}[i]
		if entry.Number != number || entry.Deleted != (number == 2) ||
			entry.Actor != actor || entry.Operation != operation || entry.CreatedAt.IsZero() {
			t.Fatalf("unexpected metadata at history position %d: %+v", i, entry)
		}
	}

	deleted := request(operator, http.MethodGet, item+"/versions/2", "", nil)
	check(deleted, http.StatusOK, `"r2"`)

	var tombstone store.RevisionMetadata
	if err := json.Unmarshal(deleted.Body.Bytes(), &tombstone); err != nil || tombstone != list.Versions[2] {
		t.Fatalf("tombstone = %+v, want %+v; err = %v", tombstone, list.Versions[2], err)
	}

	live := request(operator, http.MethodGet, item+"/versions/3", "", nil)
	check(live, http.StatusOK, `"r3"`)

	if live.Header().Get("Content-Type") != "application/yaml" || !bytes.Equal(live.Body.Bytes(), canonicalSource(t, body)) {
		t.Fatalf("retained source differs from the original YAML")
	}

	locality := "?zone=dc1&host=worker-01"
	parameter := item + "/parameter" + locality + "&path=http.retries"
	check(request(scoped, http.MethodPut, parameter, `"r4"`, []byte("9")), http.StatusForbidden, "")
	check(request(operator, http.MethodPut, parameter, `"r4"`, []byte("9")), http.StatusNoContent, `"r5"`)
	check(request(operator, http.MethodDelete, parameter, `"r4"`, nil), http.StatusPreconditionFailed, "")
	info := request(operator, http.MethodGet, parameter, "", nil)
	check(info, http.StatusOK, `"r5"`)

	snapshot := ucs.Snapshot{YAML: info.Body.Bytes()}
	for path, want := range map[string]any{"local.value": 9, "inherited.value": 3, "effective.value": 9, "source.scope": "server"} {
		got, found, err := snapshot.Lookup(path)
		if err != nil || !found || got != want {
			t.Errorf("%s = %v, %v, %v, want %v", path, got, found, err, want)
		}
	}

	check(request(operator, http.MethodDelete, parameter, `"r5"`, nil), http.StatusNoContent, `"r6"`)
	check(request(operator, http.MethodPut, item+"/local"+locality, `"r6"`, []byte("http: {timeoutMs: 550}")), http.StatusNoContent, `"r7"`)
	local := request(operator, http.MethodGet, item+"/local"+locality, "", nil)
	check(local, http.StatusOK, `"r7"`)

	if _, present, err := (ucs.Snapshot{YAML: local.Body.Bytes()}).Lookup("http.retries"); err != nil || present {
		t.Fatalf("local export included inherited retries: found=%v err=%v", present, err)
	}

	effective := request(operator, http.MethodGet, item+"/effective"+locality, "", nil)
	check(effective, http.StatusOK, `"r7"`)

	if got, found, err := (ucs.Snapshot{YAML: effective.Body.Bytes()}).Lookup("http.retries"); err != nil || !found || got != 3 {
		t.Fatalf("effective export lost inherited retries: %v, %v, %v", got, found, err)
	}
}

func canonicalSource(t *testing.T, data []byte) []byte {
	t.Helper()

	doc, err := source.DecodeDocument(data)
	if err != nil {
		t.Fatal(err)
	}

	out, err := source.EncodeDocument(doc)
	if err != nil {
		t.Fatal(err)
	}

	return out
}
