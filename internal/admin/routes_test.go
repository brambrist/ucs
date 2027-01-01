package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/brambrist/ucs/internal/store"
)

// concretePath replaces the path values of a pattern with the fixtures the
// fake store serves: the configured application and revision 1.
func concretePath(pattern string) string {
	return strings.NewReplacer("{app}", "checkout", "{revision}", "1").Replace(pattern)
}

// credentialOf is the token that admits route on the test muxes.
func credentialOf(route Route) string {
	switch route.Credential {
	case CredentialAdmin:
		return operatorFixture
	case CredentialBackup:
		return backupFixture
	case CredentialRestore:
		return restoreFixture
	}

	return ""
}

// send records the response of handler to a request with the credential of
// route, or with none when route has no credential.
func send(t *testing.T, handler http.Handler, route Route, method string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), method, concretePath(route.Pattern), nil)
	if token := credentialOf(route); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	return resp
}

// served reports whether the mux matched the request: a status other than the
// 404 of an unknown path and the 405 of an unregistered method.
func served(resp *httptest.ResponseRecorder) bool {
	return resp.Code != http.StatusNotFound && resp.Code != http.StatusMethodNotAllowed
}

// everyRoute registers every route on one mux, with every credential
// configured and the fixture at revision 1.
func everyRoute(t *testing.T) http.Handler {
	t.Helper()

	repo := &fakeStore{}
	if _, err := repo.Publish(t.Context(), store.Mutation{
		Application: "checkout", Actor: "fixture", Operation: store.Create, YAML: checkout(t),
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	RegisterSourceRoutes(mux, fullSource(repo))
	RegisterArchiveRoutes(mux, ArchiveOptions{Store: &fakeArchive{}, BackupToken: backupFixture, RestoreToken: restoreFixture})

	return mux
}

// Routes is the table of what the package registers. With every credential
// configured, each entry is served by its method on a matching path, a GET
// entry also answers HEAD (http.ServeMux matches a GET pattern for HEAD), and
// the mux refuses another write method on that path with 405 and an Allow
// header naming the registered method.
func TestRoutesAreServed(t *testing.T) {
	t.Parallel()
	mux := everyRoute(t)
	others := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

	for _, route := range Routes() {
		t.Run(route.Key(), func(t *testing.T) {
			t.Parallel()

			if resp := send(t, mux, route, route.Method); !served(resp) {
				t.Errorf("%s = %d, want the route served; body = %q", route.Key(), resp.Code, resp.Body.String())
			}

			if route.Method == http.MethodGet {
				if resp := send(t, mux, route, http.MethodHead); !served(resp) {
					t.Errorf("HEAD %s = %d, want the headers of the GET", route.Pattern, resp.Code)
				}
			}

			for _, method := range others {
				if method == route.Method {
					continue
				}

				resp := send(t, mux, route, method)
				if resp.Code != http.StatusMethodNotAllowed || !strings.Contains(resp.Header().Get("Allow"), route.Method) {
					t.Errorf("%s %s = %d with Allow %q, want 405 allowing %s", method, route.Pattern, resp.Code, resp.Header().Get("Allow"), route.Method)
				}

				return
			}
		})
	}
}

// Routes lists each route once, every entry describes itself and names its
// credential, and the count is the 15 source routes and the 2 archive routes.
func TestRoutesTable(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	for _, route := range Routes() {
		if seen[route.Key()] {
			t.Errorf("%s is listed twice", route.Key())
		}

		seen[route.Key()] = true
		if route.Description == "" || route.Credential == "" {
			t.Errorf("%+v lacks a description or a credential", route)
		}

		if route.Scoped && route.Credential != CredentialAdmin {
			t.Errorf("%+v: only a source route can be reachable by a scoped operator", route)
		}
	}

	if len(seen) != 17 {
		t.Errorf("Routes() lists %d routes, want 15 source routes and 2 archive routes", len(seen))
	}
}

// A server registers the source routes only for a source operator and each
// archive route only for its own credential. Without the credential, an
// archive route is absent (404) and a source route, registered but unable to
// authenticate anyone, answers 401.
func TestRoutesFollowCredentials(t *testing.T) {
	t.Parallel()

	unauthenticated := http.NewServeMux()
	RegisterSourceRoutes(unauthenticated, SourceOptions{})
	RegisterArchiveRoutes(unauthenticated, ArchiveOptions{Store: &fakeArchive{}, BackupToken: backupFixture, RestoreToken: restoreFixture})

	absent := http.NewServeMux()
	RegisterSourceRoutes(absent, fullSource(&fakeStore{}))
	RegisterArchiveRoutes(absent, ArchiveOptions{Store: &fakeArchive{}})

	for _, route := range Routes() {
		switch route.Credential {
		case CredentialAdmin:
			if resp := send(t, unauthenticated, route, route.Method); resp.Code != http.StatusUnauthorized {
				t.Errorf("%s = %d without a source credential, want 401; body = %q", route.Key(), resp.Code, resp.Body.String())
			}
		default:
			if resp := send(t, absent, route, route.Method); resp.Code != http.StatusNotFound {
				t.Errorf("%s = %d without its credential configured, want 404: the route is not registered", route.Key(), resp.Code)
			}
		}
	}
}

// Scoped is true exactly on the routes that reach the handler for an operator
// narrowed to override grants; every other source route stops it with 403.
func TestRoutesScopeOfOperator(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	RegisterSourceRoutes(mux, ungranted(&fakeStore{}))

	for _, route := range Routes() {
		if route.Credential != CredentialAdmin {
			continue
		}

		t.Run(route.Key(), func(t *testing.T) {
			t.Parallel()

			resp := send(t, mux, route, route.Method)
			if forbidden := resp.Code == http.StatusForbidden; forbidden == route.Scoped {
				t.Errorf("%s = %d for an operator without grants, want 403 exactly when Scoped is unset (%v); body = %q",
					route.Key(), resp.Code, route.Scoped, resp.Body.String())
			}
		})
	}
}
