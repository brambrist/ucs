package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

// readiness reports whether a reader is warmed and still following storage.
type readiness interface{ Ready() bool }

// readHandler serves every selector of one credential. See readHandlerWithScopes.
func readHandler(reader ucs.Reader, scope ucs.Selector, token string) http.Handler {
	return readHandlerWithScopes(reader, map[ucs.Selector]struct{}{scope: {}}, token)
}

// readSelectorGrants reads the exact selectors a workload credential allows
// from a JSON file. Every selector must be valid; the scope it grants is its
// exact locality, so an omitted field matches only an empty value.
func readSelectorGrants(path string) (map[ucs.Selector]struct{}, error) {
	selectors, err := readJSONArray[ucs.Selector](path, "read selectors")
	if err != nil {
		return nil, err
	}

	if len(selectors) == 0 {
		return nil, errors.New("read selectors must be a nonempty JSON array")
	}

	scopes := make(map[ucs.Selector]struct{}, len(selectors))
	for _, selector := range selectors {
		if err := selector.Validate(); err != nil {
			return nil, err
		}

		scopes[selector] = struct{}{}
	}

	return scopes, nil
}

// readHandlerWithScopes serves the read route and the health probes. A nil
// scope map permits every selector after authentication; a non-nil one permits
// only the selectors it holds. An empty token authenticates nobody and serves
// numeric loopback hosts only.
func readHandlerWithScopes(reader ucs.Reader, scopes map[ucs.Selector]struct{}, token string) http.Handler {
	return newReadMux(&configRoute{
		reader: reader, scopes: scopes, expected: sha256.Sum256([]byte("Bearer " + token)), open: token == "",
	})
}

// newReadMux returns the mux of the read server: the health probes and the
// configuration read, served by route. Every listener built from this package
// serves exactly this table.
func newReadMux(route *configRoute) *routeMux {
	mux := &routeMux{mux: http.NewServeMux()}
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: "/livez", Credential: CredentialNone,
		Description: "Report that the process is alive.",
	},
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: "/readyz", Credential: CredentialNone,
		Description: "Report whether the reader is warmed and following storage.",
	},
		func(w http.ResponseWriter, _ *http.Request) {
			if source, ok := route.reader.(readiness); ok && !source.Ready() {
				http.Error(w, "reader unavailable", http.StatusServiceUnavailable)
				return
			}

			w.WriteHeader(http.StatusNoContent)
		})
	mux.HandleFunc(Route{
		Method: http.MethodGet, Pattern: "/v1/config/{application}", Credential: CredentialRead,
		Description: "Serve the configuration resolved for the application and the dc, zone and host query parameters.",
	},
		route.serve)

	return mux
}

// configRoute serves GET /v1/config/{application} for one credential.
type configRoute struct {
	reader ucs.Reader
	// scopes is nil to permit every selector.
	scopes map[ucs.Selector]struct{}
	// expected is the digest of the Authorization header that presents the
	// credential.
	expected [sha256.Size]byte
	// open reports that no credential is configured.
	open bool
	// etags remembers the ETags of the representations served so far.
	etags etagMemo
}

func (h *configRoute) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")

	selector, ok := h.admit(w, r)
	if !ok {
		return
	}

	call, ok := h.readCall(w, r)
	if !ok {
		return
	}
	defer call.cancel()

	snapshot, err := call.resolve(call.ctx, selector)
	if err != nil {
		h.writeReadError(w, err)
		return
	}

	w.Header().Set("ETag", h.etags.of(snapshot))
	w.Header().Set("X-UCS-Revision", strconv.FormatUint(snapshot.Revision, 10))
	w.Header().Set("Content-Type", "application/yaml")
	http.ServeContent(w, r, "config.yaml", time.Time{}, bytes.NewReader(snapshot.YAML))
}

// admit authenticates the request and parses its selector. It answers the
// request itself with 401, 403 or 400; ok is false once it has.
func (h *configRoute) admit(w http.ResponseWriter, r *http.Request) (ucs.Selector, bool) {
	if h.open {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "loopback host required", http.StatusForbidden)
			return ucs.Selector{}, false
		}
	} else {
		supplied := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(supplied[:], h.expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "authentication required", http.StatusUnauthorized)

			return ucs.Selector{}, false
		}
	}

	return h.selector(w, r)
}

// selector parses the application path value and the dc, zone and host query
// parameters. A repeated, unknown or incomplete selector is refused. It
// answers the request itself with 400 or 403; ok is false once it has.
//
// Both 400 bodies start with "invalid selector": that prefix is how a remote
// client tells a rejected selector from any other bad request.
func (h *configRoute) selector(w http.ResponseWriter, r *http.Request) (ucs.Selector, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	selector := ucs.Selector{Application: r.PathValue("application"), DC: query.Get("dc"), Zone: query.Get("zone"), Host: query.Get("host")}
	// Validate rejects an application name with a slash, which the path value
	// can still carry when it arrives percent-encoded.
	if err != nil || len(query["dc"]) > 1 || len(query["zone"]) > 1 || len(query["host"]) > 1 || selector.Validate() != nil {
		http.Error(w, "invalid selector", http.StatusBadRequest)
		return ucs.Selector{}, false
	}

	for name := range query {
		if name != "dc" && name != "zone" && name != "host" {
			http.Error(w, "invalid selector parameter", http.StatusBadRequest)
			return ucs.Selector{}, false
		}
	}

	if _, allowed := h.scopes[selector]; !h.open && h.scopes != nil && !allowed {
		http.Error(w, "selector outside credential scope", http.StatusForbidden)
		return ucs.Selector{}, false
	}

	return selector, true
}

// readCall is one configuration read: the function to call, the context to
// call it under and the function that ends that context.
type readCall struct {
	resolve func(context.Context, ucs.Selector) (ucs.Snapshot, error)
	ctx     context.Context
	cancel  context.CancelFunc
}

// readCall prepares the read. X-UCS-Timeout-Ms forwards the remaining budget
// of a client that owns its retries: a reader that supports single attempts
// then makes exactly one under that deadline, instead of retrying on behalf of
// a client that has already given up. The header must be a positive number of
// milliseconds; readCall answers the request with 400 when it is not, and ok
// is false.
func (h *configRoute) readCall(w http.ResponseWriter, r *http.Request) (readCall, bool) {
	call := readCall{resolve: h.reader.Resolve, ctx: r.Context(), cancel: func() {}}
	single, bounded := h.reader.(ucs.SingleAttemptReader)

	raw := r.Header.Get("X-UCS-Timeout-Ms")
	if !bounded || raw == "" {
		return call, true
	}

	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 || ms > int64((1<<63-1)/time.Millisecond) {
		http.Error(w, "invalid read deadline", http.StatusBadRequest)
		return readCall{}, false
	}

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(ms)*time.Millisecond)

	return readCall{resolve: single.ResolveOnce, ctx: ctx, cancel: cancel}, true
}

// writeReadError maps a failed read to its HTTP status. A missing configuration
// is the client's to know; everything else is unavailable. When the reader is
// a remote client, as in the loopback agent, an upstream that rejected the
// agent's credential is named, because no retry from the caller can fix it.
func (h *configRoute) writeReadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ucs.ErrMissing):
		http.Error(w, "configuration missing", http.StatusNotFound)
	case errors.Is(err, remote.ErrUnauthorized):
		http.Error(w, "upstream rejected the agent credential", http.StatusServiceUnavailable)
	default:
		http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
	}
}

// isLoopbackHost reports whether a Host header names a numeric loopback address.
func isLoopbackHost(host string) bool {
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		name = host
	}

	return net.ParseIP(strings.Trim(name, "[]")).IsLoopback()
}
