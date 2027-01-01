package admin

import (
	"net/http"
)

// Credential is the role of the bearer token that admits a route. The server
// configures each role from its own environment variable (internal/server);
// a route registered under a role is registered only when that credential is
// configured, and it answers 401 to every other credential.
type Credential string

// The credentials the administration routes admit.
const (
	// CredentialAdmin is the source operator's token (UCS_ADMIN_TOKEN). A
	// full-source operator may call every admin route; one narrowed to
	// override grants may call only the routes whose Scoped is set.
	CredentialAdmin Credential = "admin"
	// CredentialBackup is the backup operator's token (UCS_BACKUP_TOKEN).
	CredentialBackup Credential = "backup"
	// CredentialRestore is the restore operator's token (UCS_RESTORE_TOKEN).
	CredentialRestore Credential = "restore"
)

// Route is one route of the administration API: the method and the path
// pattern it is registered under, what it does, and the credential that
// admits it. The pattern is the http.ServeMux spelling, where {name} stands
// for one path segment.
type Route struct {
	Method      string
	Pattern     string
	Description string
	// Credential is the bearer token that admits the route.
	Credential Credential
	// Scoped reports that a source operator narrowed to override grants may
	// call the route. A source route without it admits a full-source
	// operator only. It is false for the archive routes, which know no such
	// narrowing.
	Scoped bool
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

// Routes returns every route the administration API can serve, in
// registration order: the source, history, rollback, local-configuration,
// backup and restore routes. A server registers the source routes only for a
// configured source operator and each archive route only for its own
// credential (RegisterSourceRoutes, RegisterArchiveRoutes); Routes lists them
// all, with both archive credentials set.
//
// Routes derives the table from the registration code itself, so a route
// added there is in the table. api/openapi.yaml documents every entry, and
// the route test fails while it does not.
func Routes() []Route {
	mux := &routeMux{mux: http.NewServeMux()}
	(&sourceRoutes{}).register(mux)
	registerArchiveRoutes(mux, ArchiveOptions{BackupToken: "backup", RestoreToken: "restore"})

	return mux.routes
}
