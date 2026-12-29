package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

// served is the representation the fake readers return.
var served = ucs.Snapshot{Revision: 7, YAML: []byte("application: checkout\nhttp: {retries: 3}\n")}

// serving returns a ready reader that always returns snapshot and err.
func serving(snapshot ucs.Snapshot, err error) *fakeReader {
	return &fakeReader{ready: true, resolve: func(context.Context, ucs.Selector) (ucs.Snapshot, error) { return snapshot, err }}
}

// get records the response of handler to a GET on target.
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

const (
	grantedQueries  = "?zone=dc1"
	refusedQueries  = "?zone=dc2"
	bearerFixture   = "Bearer workload-fixture"
	bearerHeaderKey = "Authorization"
)

func TestReadRoute(t *testing.T) {
	t.Parallel()

	authenticated := map[string]string{bearerHeaderKey: bearerFixture}
	for _, test := range []struct {
		name    string
		reader  *fakeReader
		token   string
		target  string
		headers map[string]string
		want    int
		body    string // substring of the body
	}{
		{name: "liveness", reader: serving(served, nil), token: "workload-fixture", target: "/livez", want: http.StatusNoContent},
		{name: "readiness", reader: serving(served, nil), token: "workload-fixture", target: "/readyz", want: http.StatusNoContent},
		{
			name: "reader not ready", reader: &fakeReader{resolve: func(context.Context, ucs.Selector) (ucs.Snapshot, error) {
				return ucs.Snapshot{}, ucs.ErrUnavailable
			}}, token: "workload-fixture", target: "/readyz", want: http.StatusServiceUnavailable,
		},
		{name: "no credential", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout", want: http.StatusUnauthorized},
		{
			name: "wrong credential", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout",
			headers: map[string]string{bearerHeaderKey: "Bearer other"}, want: http.StatusUnauthorized,
		},
		{
			name: "granted selector", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout" + grantedQueries,
			headers: authenticated, want: http.StatusOK, body: "http: {retries: 3}",
		},
		{
			name: "selector outside the credential scope", reader: serving(served, nil), token: "workload-fixture",
			target: "/v1/config/checkout" + refusedQueries, headers: authenticated, want: http.StatusForbidden,
		},
		{
			name: "host without a zone", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout?host=worker-01",
			headers: authenticated, want: http.StatusBadRequest,
		},
		{
			name: "repeated zone", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout?zone=dc1&zone=dc2",
			headers: authenticated, want: http.StatusBadRequest,
		},
		{
			name: "unparseable query", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout?zone=%zz",
			headers: authenticated, want: http.StatusBadRequest,
		},
		{
			name: "unknown parameter", reader: serving(served, nil), token: "workload-fixture", target: "/v1/config/checkout?region=eu",
			headers: authenticated, want: http.StatusBadRequest, body: "invalid selector",
		},
		{
			// The path value decodes to "a/b": only Validate rejects it now.
			name: "percent-encoded slash in the application", reader: serving(served, nil), token: "workload-fixture",
			target: "/v1/config/a%2Fb", headers: authenticated, want: http.StatusBadRequest, body: "invalid selector",
		},
		{
			name: "missing configuration", reader: serving(ucs.Snapshot{}, ucs.ErrMissing), token: "workload-fixture",
			target: "/v1/config/checkout" + grantedQueries, headers: authenticated, want: http.StatusNotFound, body: "configuration missing",
		},
		{
			name: "unavailable", reader: serving(ucs.Snapshot{}, ucs.ErrUnavailable), token: "workload-fixture",
			target: "/v1/config/checkout" + grantedQueries, headers: authenticated, want: http.StatusServiceUnavailable,
		},
		{
			name: "upstream rejected the agent credential", reader: serving(ucs.Snapshot{}, fmt.Errorf("%w: HTTP 401", remote.ErrUnauthorized)),
			token: "workload-fixture", target: "/v1/config/checkout" + grantedQueries, headers: authenticated,
			want: http.StatusServiceUnavailable, body: "upstream rejected the agent credential",
		},
		{
			name: "any other failure", reader: serving(ucs.Snapshot{}, errors.New("boom")), token: "workload-fixture",
			target: "/v1/config/checkout" + grantedQueries, headers: authenticated, want: http.StatusServiceUnavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			handler := readHandlerWithScopes(test.reader, map[ucs.Selector]struct{}{
				{Application: "checkout"}: {}, {Application: "checkout", Zone: "dc1"}: {},
			}, test.token)

			resp := get(t, handler, test.target, test.headers)
			if resp.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.want, resp.Body.String())
			}

			if !strings.Contains(resp.Body.String(), test.body) {
				t.Fatalf("body = %q, want it to contain %q", resp.Body.String(), test.body)
			}

			if test.want == http.StatusUnauthorized && resp.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("a rejected credential must offer the Bearer scheme")
			}
		})
	}
}

// A successful read carries the headers clients cache and poll on, and
// answers If-None-Match with 304 instead of the body.
func TestReadRouteRepresentationHeaders(t *testing.T) {
	t.Parallel()

	handler := readHandler(serving(served, nil), ucs.Selector{Application: "checkout"}, "workload-fixture")

	const target = "/v1/config/checkout"

	resp := get(t, handler, target, map[string]string{bearerHeaderKey: bearerFixture})

	etag := resp.Header().Get("ETag")
	if resp.Code != http.StatusOK || etag == "" || !strings.HasPrefix(etag, `"r7-`) {
		t.Fatalf("status = %d, ETag = %q, want 200 and the ETag of revision 7", resp.Code, etag)
	}

	for header, want := range map[string]string{
		"X-UCS-Revision": "7", "Content-Type": "application/yaml", "Cache-Control": "private, no-store",
	} {
		if got := resp.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}

	if body := resp.Body.String(); body != string(served.YAML) {
		t.Fatalf("body = %q, want the resolved YAML %q", body, served.YAML)
	}

	unchanged := get(t, handler, target, map[string]string{bearerHeaderKey: bearerFixture, "If-None-Match": etag})
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("conditional read = %d with %d body bytes, want 304 without a body", unchanged.Code, unchanged.Body.Len())
	}

	changed := get(t, handler, target, map[string]string{bearerHeaderKey: bearerFixture, "If-None-Match": `"r6-stale"`})
	if changed.Code != http.StatusOK {
		t.Fatalf("conditional read for another representation = %d, want the body again", changed.Code)
	}
}

// Without a credential the route serves numeric loopback hosts only, and
// then every selector.
func TestReadRouteWithoutCredential(t *testing.T) {
	t.Parallel()

	handler := readHandlerWithScopes(serving(served, nil), nil, "")

	for _, test := range []struct {
		host string
		want int
	}{
		{host: "127.0.0.1:8080", want: http.StatusOK},
		{host: "127.12.34.56:1", want: http.StatusOK},
		{host: "[::1]:8080", want: http.StatusOK},
		{host: "localhost:8080", want: http.StatusForbidden},
		{host: "example.com:8080", want: http.StatusForbidden},
		{host: "192.168.1.2:8080", want: http.StatusForbidden},
	} {
		t.Run(test.host, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/config/checkout?zone=unlisted", nil)
			req.Host = test.host
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			if resp.Code != test.want {
				t.Fatalf("Host %q: status = %d, want %d", test.host, resp.Code, test.want)
			}
		})
	}
}

// singleAttempt is a reader that also implements ucs.SingleAttemptReader and
// records which method served a read, and the context it ran under.
type singleAttempt struct {
	fakeReader
	policyReads, singleReads int
	deadline                 time.Time
	bounded                  bool
	ctx                      context.Context
}

func (r *singleAttempt) Resolve(ctx context.Context, _ ucs.Selector) (ucs.Snapshot, error) {
	r.policyReads++
	r.ctx, r.bounded = ctx, false

	return served, nil
}

func (r *singleAttempt) ResolveOnce(ctx context.Context, _ ucs.Selector) (ucs.Snapshot, error) {
	r.singleReads++
	r.ctx = ctx
	r.deadline, r.bounded = ctx.Deadline()

	return served, nil
}

// X-UCS-Timeout-Ms forwards a client's remaining budget: a reader that can
// make a single attempt then makes exactly one under that deadline, instead of
// retrying under its own policy. An unusable value is refused before any read.
//
// The deadline is checked against timestamps taken around the request rather
// than for time still remaining: a 1 ms budget is legitimately over by the
// time the response is written, and a clock check after the fact would flake.
func TestReadRouteForwardedDeadline(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		header      string
		forwarded   time.Duration
		want        int
		policyReads int
		singleReads int
	}{
		{name: "no header: the reader's policy applies", want: http.StatusOK, policyReads: 1},
		{name: "deadline forwarded", header: "250", forwarded: 250 * time.Millisecond, want: http.StatusOK, singleReads: 1},
		{name: "one millisecond", header: "1", forwarded: time.Millisecond, want: http.StatusOK, singleReads: 1},
		{name: "zero", header: "0", want: http.StatusBadRequest},
		{name: "negative", header: "-5", want: http.StatusBadRequest},
		{name: "not a number", header: "soon", want: http.StatusBadRequest},
		{name: "beyond the duration range", header: "9223372036855", want: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			reader := &singleAttempt{fakeReader: *serving(served, nil)}

			headers := map[string]string{bearerHeaderKey: bearerFixture}
			if test.header != "" {
				headers["X-UCS-Timeout-Ms"] = test.header
			}

			handler := readHandler(reader, ucs.Selector{Application: "checkout"}, "workload-fixture")
			started := time.Now()
			resp := get(t, handler, "/v1/config/checkout", headers)
			finished := time.Now()

			if resp.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %q", resp.Code, test.want, resp.Body.String())
			}

			if reader.policyReads != test.policyReads || reader.singleReads != test.singleReads {
				t.Fatalf("reads = %d under the policy, %d single attempts; want %d and %d",
					reader.policyReads, reader.singleReads, test.policyReads, test.singleReads)
			}

			if reader.bounded != (test.forwarded != 0) {
				t.Fatalf("read bounded by a deadline = %v, want %v", reader.bounded, test.forwarded != 0)
			}

			if !reader.bounded {
				return
			}
			// The deadline was set to "now + forwarded" for some instant between
			// the two timestamps, whatever time the request itself took.
			if deadline := reader.deadline; deadline.Before(started.Add(test.forwarded)) || deadline.After(finished.Add(test.forwarded)) {
				t.Fatalf("deadline = %s, want %s after an instant between %s and %s",
					deadline, test.forwarded, started, finished)
			}

			if err := reader.ctx.Err(); !errors.Is(err, context.Canceled) {
				t.Fatalf("the read's context ends with %v once the request is served, want canceled", err)
			}
		})
	}
}

// A reader that cannot make a single attempt keeps its own policy, and the
// header is ignored as before the interface replaced the concrete type.
func TestReadRouteForwardedDeadlineNeedsSingleAttempt(t *testing.T) {
	t.Parallel()

	reader := serving(served, nil)

	resp := get(t, readHandler(reader, ucs.Selector{Application: "checkout"}, "workload-fixture"), "/v1/config/checkout",
		map[string]string{bearerHeaderKey: bearerFixture, "X-UCS-Timeout-Ms": "garbage"})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want the policy-driven read to ignore the header", resp.Code)
	}
}
