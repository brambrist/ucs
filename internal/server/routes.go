package server

import "net/http"

// Credential is the bearer token that admits a route of the read server.
type Credential string

const (
	// CredentialNone admits every request: the route needs no token.
	CredentialNone Credential = ""
	// CredentialRead is the workload credential. The server configures it
	// either as UCS_READ_ALL_TOKEN, for every selector, or as
	// UCS_READ_TOKEN, for the granted selectors only. A listener without a
	// token, as the loopback agent's, admits the route on numeric loopback
	// hosts only.
	CredentialRead Credential = "read"
)

// Route is one route of the read server: the method and the path pattern it
// is registered under, what it does, and the credential that admits it. The
// pattern is the http.ServeMux spelling, where {name} stands for one path
// segment.
type Route struct {
	Method      string
	Pattern     string
	Description string
	// Credential is the bearer token that admits the route.
	Credential Credential
}

// Key is the identity of the route, in the "METHOD /pattern" form that
// http.ServeMux registers and that api/openapi.yaml must document.
func (r Route) Key() string { return r.Method + " " + r.Pattern }

// routeMux registers routes on a ServeMux and records them. It is the only
// way this package registers a route, so the recorded table is exactly what
// the mux serves: a route that bypasses it cannot exist.
type routeMux struct {
	mux    *http.ServeMux
	routes []Route
}

// Handle registers handler for route, in the method and pattern the route
// names, and records route.
func (m *routeMux) Handle(route Route, handler http.Handler) {
	m.mux.Handle(route.Key(), handler)
	m.routes = append(m.routes, route)
}

// HandleFunc is Handle for a handler function.
func (m *routeMux) HandleFunc(route Route, handler http.HandlerFunc) {
	m.Handle(route, handler)
}

// ServeHTTP makes the mux the handler a listener serves.
func (m *routeMux) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// Routes returns the routes of the read server, in registration order: the
// liveness and readiness probes and the configuration read. The stand-alone
// server and the loopback agent serve the same table (newReadMux).
//
// Routes derives the table from the registration code itself, so a route
// added there is in the table. api/openapi.yaml documents every entry, and
// the route test fails while it does not.
func Routes() []Route {
	return newReadMux(&configRoute{}).routes
}
