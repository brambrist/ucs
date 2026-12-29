package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs/internal/admin"
)

// Routes is the table of what the read server registers. Each entry is served
// by its method on a matching path, HEAD is answered like GET (http.ServeMux
// matches a GET pattern for HEAD), another method is refused with 405 and an
// Allow header naming GET, and nothing else is registered.
func TestRoutesAreServed(t *testing.T) {
	t.Parallel()

	handler := readHandlerWithScopes(serving(served, nil), nil, "workload-fixture")

	request := func(method, target string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), method, target, nil))

		return resp
	}
	for _, route := range Routes() {
		target := strings.ReplaceAll(route.Pattern, "{application}", "checkout")
		t.Run(route.Key(), func(t *testing.T) {
			t.Parallel()

			if resp := request(route.Method, target); resp.Code == http.StatusNotFound || resp.Code == http.StatusMethodNotAllowed {
				t.Errorf("%s = %d, want the route served; body = %q", route.Key(), resp.Code, resp.Body.String())
			}

			if route.Method == http.MethodGet {
				if resp := request(http.MethodHead, target); resp.Code == http.StatusNotFound || resp.Code == http.StatusMethodNotAllowed {
					t.Errorf("HEAD %s = %d, want the headers of the GET", route.Pattern, resp.Code)
				}
			}

			if resp := request(http.MethodPost, target); resp.Code != http.StatusMethodNotAllowed || !strings.Contains(resp.Header().Get("Allow"), route.Method) {
				t.Errorf("POST %s = %d with Allow %q, want 405 allowing %s", route.Pattern, resp.Code, resp.Header().Get("Allow"), route.Method)
			}
		})
	}

	if resp := request(http.MethodGet, "/v1/config"); resp.Code != http.StatusNotFound {
		t.Errorf("GET /v1/config = %d, want the 404 of an unregistered path", resp.Code)
	}
}

// pathValue matches one {name} path value of a pattern.
var pathValue = regexp.MustCompile(`\{[^{}]*\}`)

// anonymous is the "METHOD /path" key of a route with every path value made
// anonymous, so that the names the server and the contract give a path value
// do not matter.
func anonymous(key string) string {
	method, pattern, _ := strings.Cut(key, " ")
	return method + " " + pathValue.ReplaceAllString(pattern, "{}")
}

// servedRoute is one route of either table, in the form the contract is held
// to: its anonymous key and the security schemes of the contract that admit it.
type servedRoute struct {
	key     string
	schemes []string
}

// servedRoutes is the union of both route tables, by anonymous key.
func servedRoutes() map[string]servedRoute {
	adminSchemes := map[admin.Credential][]string{
		admin.CredentialAdmin: {"admin"}, admin.CredentialBackup: {"backup"}, admin.CredentialRestore: {"restore"},
	}
	result := map[string]servedRoute{}

	for _, route := range admin.Routes() {
		key := anonymous(route.Key())
		result[key] = servedRoute{key: key, schemes: adminSchemes[route.Credential]}
	}

	for _, route := range Routes() {
		// The workload credential is configured as UCS_READ_ALL_TOKEN or as
		// UCS_READ_TOKEN, and the contract names both; the probes need none.
		var schemes []string
		if route.Credential == CredentialRead {
			schemes = []string{"readAll", "readScoped"}
		}

		key := anonymous(route.Key())
		result[key] = servedRoute{key: key, schemes: schemes}
	}

	return result
}

// contractOperation is one operation of api/openapi.yaml.
type contractOperation struct {
	OperationID string                `yaml:"operationId"`
	Security    []map[string][]string `yaml:"security"`
}

// schemes is the sorted set of security schemes an operation requires; the
// empty requirement, anonymous access, names none.
func (o contractOperation) schemes() []string {
	var names []string

	for _, requirement := range o.Security {
		for name := range requirement {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}

	return slices.Sorted(slices.Values(names))
}

// contract is the part of api/openapi.yaml the route tables pin down.
type contract struct {
	Paths map[string]map[string]yaml.Node `yaml:"paths"`
}

// readContract parses api/openapi.yaml, at the repository root.
func readContract(t *testing.T) contract {
	t.Helper()

	data, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var document contract
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("api/openapi.yaml does not parse: %v", err)
	}

	return document
}

// httpMethods are the keys of a path item that are operations.
var httpMethods = []string{"get", "head", "post", "put", "patch", "delete", "options", "trace"}

// TestOpenAPIContractMatchesRoutes holds api/openapi.yaml to the route tables:
// the contract documents exactly the routes the server serves, path value
// names aside, and each operation names the security schemes of the
// credential that admits its route.
//
// A new route must be documented in the same change that registers it, a
// removed route must leave the contract, and `make docs-api-lint` must pass
// after the edit.
func TestOpenAPIContractMatchesRoutes(t *testing.T) {
	t.Parallel()
	document := readContract(t)
	served := servedRoutes()
	documented := map[string]bool{}

	var problems []string

	for path, item := range document.Paths {
		for method, node := range item {
			if !slices.Contains(httpMethods, method) {
				continue
			}

			var operation contractOperation
			if err := node.Decode(&operation); err != nil {
				t.Fatalf("%s %s of api/openapi.yaml does not parse: %v", strings.ToUpper(method), path, err)
			}

			key := anonymous(strings.ToUpper(method) + " " + path)
			if documented[key] {
				problems = append(problems, fmt.Sprintf("%s is documented twice", key))
			}

			documented[key] = true

			route, ok := served[key]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s (%s) is documented but not served: remove it, or register it through the route table", key, operation.OperationID))
				continue
			}

			if got := operation.schemes(); !slices.Equal(got, route.schemes) {
				problems = append(problems, fmt.Sprintf("%s (%s) requires the schemes %v, but its route is admitted by %v", key, operation.OperationID, got, route.schemes))
			}
		}
	}

	for key := range served {
		if !documented[key] {
			problems = append(problems, fmt.Sprintf("%s is served but not documented: add its operation to api/openapi.yaml", key))
		}
	}

	slices.Sort(problems)

	if len(problems) > 0 {
		t.Fatalf("api/openapi.yaml and the route tables (admin.Routes, server.Routes) disagree; fix the contract and run make docs-api-lint:\n\t%s", strings.Join(problems, "\n\t"))
	}
}
