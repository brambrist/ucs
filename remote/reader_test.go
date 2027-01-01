package remote_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

const token = "test-token"

func testPolicy() ucs.ReadPolicy {
	return ucs.ReadPolicy{Timeout: 2 * time.Second, AttemptTimeout: 500 * time.Millisecond, MaxAttempts: 3}
}

func newReader(t *testing.T, upstream string, policy ucs.ReadPolicy) *remote.Reader {
	t.Helper()

	reader, err := remote.New(upstream, token, policy)
	if err != nil {
		t.Fatal(err)
	}

	return reader
}

func goodHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"rev2"`)
		w.Header().Set("X-UCS-Revision", "2")
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = fmt.Fprintln(w, "enabled: true")
	})
}

func TestFetchRetryAndConditionalRead(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/config/checkout" || r.URL.Query().Get("zone") != "dc1" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("unexpected selector or authorization")
		}

		policy := ucs.DefaultReadPolicy()

		ms, err := strconv.ParseInt(r.Header.Get("X-UCS-Timeout-Ms"), 10, 64)
		if err != nil || ms <= 0 || ms > policy.AttemptTimeout.Milliseconds() {
			t.Error("wrong attempt deadline")
		}

		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			goodHandler().ServeHTTP(w, r)
		case 3:
			if r.Header.Get("If-None-Match") != `"rev2"` {
				t.Error("expected conditional read")
			}

			w.WriteHeader(http.StatusNotModified)
		default:
			goodHandler().ServeHTTP(w, r)
		}
	}))
	defer server.Close()

	reader := newReader(t, server.URL, ucs.DefaultReadPolicy())
	selector := ucs.Selector{Application: "checkout", Zone: "dc1"}

	snapshot, etag, unchanged, err := reader.Fetch(t.Context(), selector, "")
	if err != nil || unchanged || snapshot.Revision != 2 || string(snapshot.YAML) != "enabled: true\n" || etag != `"rev2"` {
		t.Fatalf("unexpected fetch: %+v %q %v %v", snapshot, etag, unchanged, err)
	}

	_, next, unchanged, err := reader.Fetch(t.Context(), selector, etag)
	if err != nil || !unchanged || next != etag || calls.Load() != 3 {
		t.Fatalf("unexpected conditional result: %q %v %v", next, unchanged, err)
	}

	if got, err := reader.Resolve(t.Context(), selector); err != nil || got.Revision != 2 {
		t.Fatalf("Resolve: %+v %v", got, err)
	}
	// A path the selector rule rejects never reaches the service.
	for _, selector := range []ucs.Selector{{}, {Application: "team/checkout"}, {Application: ".."}, {Application: "checkout", Host: "h"}} {
		if _, _, _, err := reader.Fetch(t.Context(), selector, ""); !errors.Is(err, ucs.ErrInvalidSelector) {
			t.Errorf("Fetch(%+v): %v, want ErrInvalidSelector", selector, err)
		}
	}

	if calls.Load() != 4 {
		t.Fatalf("an invalid selector reached the service: %d calls", calls.Load())
	}
}

// Every upstream answer maps to one error identity, and only transient ones
// are retried.
func TestUpstreamStatusMatrix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		status     int
		body       string
		want       error
		plain      bool
		wantCalls  int32
		wantText   string
		forbidText string
	}{
		{"missing", http.StatusNotFound, "configuration missing", ucs.ErrMissing, false, 1, "", ""},
		{"invalid selector", http.StatusBadRequest, "invalid selector\n", ucs.ErrInvalidSelector, false, 1, "", "invalid selector:"},
		{"invalid selector parameter", http.StatusBadRequest, "invalid selector parameter\n", ucs.ErrInvalidSelector, false, 1, "invalid selector parameter", ""},
		{"other bad request", http.StatusBadRequest, "read deadline out of range\n", nil, true, 1, "HTTP 400 Bad Request: read deadline out of range", ""},
		{"unauthorized", http.StatusUnauthorized, "authentication required", remote.ErrUnauthorized, false, 1, "HTTP 401", ""},
		{"forbidden", http.StatusForbidden, "selector outside credential scope", remote.ErrUnauthorized, false, 1, "selector outside credential scope", ""},
		{"internal error", http.StatusInternalServerError, "boom\n", ucs.ErrUnavailable, false, 3, "HTTP 500 Internal Server Error: boom", ""},
		{"bad gateway", http.StatusBadGateway, "", ucs.ErrUnavailable, false, 3, "HTTP 502 Bad Gateway", ""},
		{"overloaded", http.StatusTooManyRequests, "slow down", ucs.ErrUnavailable, false, 3, "slow down", ""},
		{"gateway timeout", http.StatusGatewayTimeout, "", ucs.ErrUnavailable, false, 3, "", ""},
		{"method not allowed", http.StatusMethodNotAllowed, "", nil, true, 1, "HTTP 405 Method Not Allowed", ""},
		{"conflict", http.StatusConflict, "state\n", nil, true, 1, "HTTP 409 Conflict: state", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			_, err := newReader(t, server.URL, testPolicy()).Resolve(t.Context(), ucs.Selector{Application: "checkout"})
			if calls.Load() != tc.wantCalls {
				t.Fatalf("%d calls, want %d", calls.Load(), tc.wantCalls)
			}

			if err == nil {
				t.Fatal("no error")
			}

			if tc.plain {
				if errors.Is(err, ucs.ErrUnavailable) || errors.Is(err, ucs.ErrMissing) || errors.Is(err, ucs.ErrInvalidSelector) || errors.Is(err, remote.ErrUnauthorized) {
					t.Fatalf("a permanent failure is classified: %v", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}

			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q does not carry %q", err, tc.wantText)
			}

			if tc.forbidText != "" && strings.Contains(err.Error(), tc.forbidText) {
				t.Fatalf("error %q repeats %q", err, tc.forbidText)
			}

			if strings.Contains(err.Error(), token) {
				t.Fatalf("error %q carries the token", err)
			}
		})
	}
}

// A malformed success is a permanent error: it is not retried.
func TestMalformedSuccess(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		revision    string
		etag        string
		body        string
		notModified bool
		want        string
	}{
		{"no revision metadata", "", `"r"`, "a: b\n", false, "invalid upstream revision metadata"},
		{"revision zero", "0", `"r"`, "a: b\n", false, "invalid upstream revision metadata"},
		{"revision not a number", "seven", `"r"`, "a: b\n", false, "invalid upstream revision metadata"},
		{"no etag", "7", "", "a: b\n", false, "invalid upstream revision metadata"},
		{"empty body", "7", `"r"`, "", false, "invalid upstream YAML length"},
		{"oversize body", "7", `"r"`, strings.Repeat("x", 8<<20+1), false, "invalid upstream YAML length"},
		{"304 without a tag", "", "", "", true, "HTTP 304"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)

				if tc.notModified {
					w.WriteHeader(http.StatusNotModified)
					return
				}

				w.Header().Set("ETag", tc.etag)
				w.Header().Set("X-UCS-Revision", tc.revision)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			_, err := newReader(t, server.URL, testPolicy()).Resolve(t.Context(), ucs.Selector{Application: "checkout"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ucs.ErrUnavailable) || calls.Load() != 1 {
				t.Fatalf("%d calls, %v; want one call and %q without ErrUnavailable", calls.Load(), err, tc.want)
			}
		})
	}
}

// A transport failure is transient and retried under the policy; a caller's
// cancellation is not.
func TestTransportFailures(t *testing.T) {
	t.Parallel()
	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()

		var (
			accepted atomic.Int32
			listen   net.ListenConfig
		)

		listener, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = listener.Close() }()

		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}

				accepted.Add(1)

				_, _ = conn.Read(make([]byte, 4096)) // the request, before the connection is dropped
				_ = conn.Close()
			}
		}()

		_, err = newReader(t, "http://"+listener.Addr().String(), testPolicy()).Resolve(t.Context(), ucs.Selector{Application: "checkout"})
		if !errors.Is(err, ucs.ErrUnavailable) || accepted.Load() != 3 {
			t.Fatalf("got %v after %d connections, want ErrUnavailable after 3 attempts", err, accepted.Load())
		}
	})
	t.Run("canceled by the caller", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		started := make(chan struct{}, 1)

		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			calls.Add(1)

			started <- struct{}{}

			<-r.Context().Done()
		}))
		defer server.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		result := make(chan error, 1)

		go func() {
			_, err := newReader(t, server.URL, testPolicy()).Resolve(ctx, ucs.Selector{Application: "checkout"})
			result <- err
		}()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never started")
		}

		cancel()

		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) || errors.Is(err, ucs.ErrUnavailable) || calls.Load() != 1 {
				t.Fatalf("got %v after %d calls, want context.Canceled after one call", err, calls.Load())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Resolve did not return after cancellation")
		}
	})
	t.Run("deadline of the caller", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			<-r.Context().Done()
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		_, err := newReader(t, server.URL, testPolicy()).Resolve(ctx, ucs.Selector{Application: "checkout"})
		if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
			t.Fatalf("got %v after %d calls, want the caller's deadline after one call", err, calls.Load())
		}
	})
}

// Redirects are refused: the reader reports the redirect itself and never
// follows it to a third party.
func TestRedirectRefused(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", target.URL)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "moved")
		}))
		_, err := newReader(t, server.URL, testPolicy()).Resolve(t.Context(), ucs.Selector{Application: "checkout"})
		server.Close()

		if err == nil || !strings.Contains(err.Error(), strconv.Itoa(status)) || errors.Is(err, ucs.ErrUnavailable) {
			t.Fatalf("status %d: got %v, want the redirect reported as a plain error", status, err)
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("the redirect target was followed %d times", hits.Load())
	}
}

// The body of an answer that will not be used is drained before it is
// closed, so that the connection stays in the pool and serves a later
// request. The transport returns a connection to its pool from another
// goroutine, so reuse is observed rather than assumed.
func TestUnusableBodyIsDrained(t *testing.T) {
	var reused atomic.Bool

	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(reused.Load() || info.Reused) },
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/config/missing" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "configuration missing\n")

			return
		}

		if r.URL.Path == "/v1/config/overloaded" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, strings.Repeat("upstream is down ", 10_000)) // more than the drain bound

			return
		}

		goodHandler().ServeHTTP(w, r)
	}))
	defer server.Close()

	reader := newReader(t, server.URL, testPolicy())

	ctx := httptrace.WithClientTrace(t.Context(), trace)
	if _, err := reader.Resolve(ctx, ucs.Selector{Application: "missing"}); !errors.Is(err, ucs.ErrMissing) {
		t.Fatalf("got %v, want ErrMissing", err)
	}

	for range 20 {
		time.Sleep(20 * time.Millisecond)

		if _, err := reader.Resolve(ctx, ucs.Selector{Application: "checkout"}); err != nil {
			t.Fatal(err)
		}

		if reused.Load() {
			break
		}
	}

	if !reused.Load() {
		t.Fatal("the connection of the drained 404 was never reused")
	}
	// A body longer than the drain bound costs its connection, and the error
	// still carries only an excerpt of it.
	_, err := reader.Resolve(ctx, ucs.Selector{Application: "overloaded"})
	if !errors.Is(err, ucs.ErrUnavailable) || len(err.Error()) > 300 {
		t.Fatalf("oversized error body: %d bytes, %v", len(err.Error()), err)
	}
}

// An error excerpt is short, single-line, printable, and never carries the
// token even when the service echoes it back.
func TestErrorExcerpt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		want       []string
		forbid     []string
	}{
		{"multiline", "first\nsecond\t\r\nthird", []string{"first second third"}, []string{"\n"}},
		{"control characters", "bad\x00\x1b[31m value", []string{"bad[31m value"}, []string{"\x00", "\x1b"}},
		{"long", strings.Repeat("ab", 400), []string{"..."}, []string{strings.Repeat("ab", 101)}},
		{"multibyte cut", strings.Repeat("ж", 150), []string{"..."}, []string{strings.Repeat("ж", 101)}},
		{"echoes the token", "rejected " + token + " for checkout", []string{"[redacted]"}, []string{token}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			_, err := newReader(t, server.URL, testPolicy()).Resolve(t.Context(), ucs.Selector{Application: "checkout"})
			if !errors.Is(err, ucs.ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}

			text := err.Error()
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("error %q does not contain %q", text, want)
				}
			}

			for _, forbid := range tc.forbid {
				if strings.Contains(text, forbid) {
					t.Errorf("error %q contains %q", text, forbid)
				}
			}

			if len(text) > 300 {
				t.Errorf("error is %d bytes long: %q", len(text), text)
			}
		})
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		upstream string
		token    string
		policy   ucs.ReadPolicy
		invalid  bool
	}{
		{"https", "https://ucs.example.com", token, ucs.ReadPolicy{}, false},
		{"https with port and path", "https://ucs.example.com:8443/prefix", token, ucs.ReadPolicy{}, false},
		{"http on numeric IPv4 loopback", "http://127.0.0.1:8080", token, ucs.ReadPolicy{}, false},
		{"http on numeric IPv6 loopback", "http://[::1]:8080", token, ucs.ReadPolicy{}, false},
		{"http on a named host", "http://localhost:8080", token, ucs.ReadPolicy{}, true},
		{"http on a private address", "http://10.0.0.1:8080", token, ucs.ReadPolicy{}, true},
		{"http on a public name", "http://ucs.example.com", token, ucs.ReadPolicy{}, true},
		{"other scheme", "ftp://ucs.example.com", token, ucs.ReadPolicy{}, true},
		{"no scheme", "ucs.example.com", token, ucs.ReadPolicy{}, true},
		{"no host", "https://", token, ucs.ReadPolicy{}, true},
		{"opaque", "https:ucs.example.com", token, ucs.ReadPolicy{}, true},
		{"credentials", "https://user:pass@ucs.example.com", token, ucs.ReadPolicy{}, true},
		{"query", "https://ucs.example.com?x=1", token, ucs.ReadPolicy{}, true},
		{"fragment", "https://ucs.example.com#x", token, ucs.ReadPolicy{}, true},
		{"empty token", "https://ucs.example.com", "", ucs.ReadPolicy{}, true},
		{"token with a space", "https://ucs.example.com", "a b", ucs.ReadPolicy{}, true},
		{"token with a newline", "https://ucs.example.com", "a\nb", ucs.ReadPolicy{}, true},
		{"token with a tab", "https://ucs.example.com", "a\tb", ucs.ReadPolicy{}, true},
		{"invalid policy", "https://ucs.example.com", token, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: 2 * time.Second, MaxAttempts: 1}, true},
		{"no attempts", "https://ucs.example.com", token, ucs.ReadPolicy{Timeout: time.Second, AttemptTimeout: time.Second}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reader, err := remote.New(tc.upstream, tc.token, tc.policy)
			if tc.invalid {
				if err == nil || reader != nil {
					t.Fatalf("accepted: %v", err)
				}

				if errors.Is(err, ucs.ErrInvalidReadPolicy) == (tc.name != "invalid policy" && tc.name != "no attempts") {
					t.Fatalf("got %v, want the policy verdict only for an invalid policy", err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}
			// The zero policy means the default: three attempts on a persistent 5xx.
			var calls atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()

			loopback, err := remote.New(server.URL, token, tc.policy)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := loopback.Resolve(t.Context(), ucs.Selector{Application: "checkout"}); !errors.Is(err, ucs.ErrUnavailable) || int(calls.Load()) != ucs.DefaultReadPolicy().MaxAttempts {
				t.Fatalf("zero policy: %v after %d calls", err, calls.Load())
			}
		})
	}
}

func TestUpstreamTLS(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"r1"`)
		w.Header().Set("X-UCS-Revision", "1")
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = fmt.Fprintln(w, "enabled: true")
	}))
	defer server.Close()

	var logs bytes.Buffer
	for _, skip := range []bool{false, true, false} {
		reader, err := remote.NewWithOptions(server.URL, token, testPolicy(), remote.Options{SkipTLSVerify: skip, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err != nil {
			t.Fatal(err)
		}

		_, err = reader.Resolve(t.Context(), ucs.Selector{Application: "checkout"})
		if (err == nil) != skip {
			t.Fatalf("skip=%v, error: %v", skip, err)
		}
	}

	if strings.Count(logs.String(), "verification disabled") != 1 {
		t.Fatal("missing or repeated TLS warning")
	}
}
