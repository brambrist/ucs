// Package remote reads resolved configurations from the UCS HTTP service.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/httpclient"
)

// ErrMissing indicates the upstream reported that the application is absent.
var ErrMissing = ucs.ErrMissing

// ErrUnauthorized indicates that the upstream rejected the credentials of the
// Reader, answering 401 or 403: the token is unknown to the service or does
// not cover the selector. A read policy does not retry it.
var ErrUnauthorized = errors.New("upstream rejected credentials")

// invalidSelector is how the service words the 400 that rejects a selector.
const invalidSelector = "invalid selector"

const (
	maxYAMLBytes = 8 << 20
	// maxDrainBytes is how much of a response that will not be used is read
	// before its body is closed, so that the connection can be reused.
	maxDrainBytes = 32 << 10
	// maxSnippetBytes bounds the body excerpt an error carries.
	maxSnippetBytes = 200
)

// Reader fetches configurations from a UCS HTTP service. It implements
// ucs.Reader and retries transient failures under the read policy it was
// created with.
//
// The zero value is not usable: call New.
type Reader struct {
	upstream url.URL
	token    string
	policy   ucs.ReadPolicy
	client   *http.Client
}

// New returns a Reader of the service at upstream, authenticating with the
// bearer token. It uses TLS for remote services and permits plain HTTP on a
// numeric loopback address; a URL with credentials, a query or a fragment is
// rejected, as is an empty token or one with whitespace in it. A zero policy
// means the default read policy; any other policy that ucs.ReadPolicy.Normalized
// rejects makes New return an error wrapping ucs.ErrInvalidReadPolicy.
func New(upstream, token string, policy ucs.ReadPolicy) (*Reader, error) {
	return NewWithOptions(upstream, token, policy, Options{})
}

// Options controls the upstream transport and its diagnostics.
type Options struct {
	// SkipTLSVerify disables certificate verification for test environments.
	SkipTLSVerify bool
	// Logger receives TLS warnings. A nil logger uses slog.Default.
	Logger *slog.Logger
}

// NewWithOptions validates the same inputs as New and applies per-client options.
func NewWithOptions(upstream, token string, policy ucs.ReadPolicy, opts Options) (*Reader, error) {
	address, err := url.Parse(upstream)
	if err != nil || address.Hostname() == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" ||
		(address.Scheme != "https" && (address.Scheme != "http" || !net.ParseIP(address.Hostname()).IsLoopback())) {
		return nil, errors.New("upstream must be an HTTPS URL or numeric loopback HTTP URL")
	}

	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("a valid upstream bearer token is required")
	}

	policy, err = policy.Normalized()
	if err != nil {
		return nil, fmt.Errorf("remote reader: %w", err)
	}

	client, err := httpclient.New(0, opts.SkipTLSVerify)
	if err != nil {
		return nil, fmt.Errorf("upstream client: %w", err)
	}

	if opts.SkipTLSVerify {
		logger := opts.Logger
		if logger == nil {
			logger = slog.Default()
		}

		logger.Warn("upstream TLS certificate verification disabled")
	}

	return &Reader{upstream: *address, token: token, policy: policy, client: client}, nil
}

// Resolve returns the snapshot for s, retrying transient upstream failures
// under the Reader's policy. The call is bounded by the policy timeout as well
// as by ctx.
//
// Resolve returns ErrMissing when the service reports the application absent,
// ErrInvalidSelector for a selector that is invalid here or rejected by the
// service, ErrUnauthorized when the service rejects the credentials, an error
// wrapping ErrUnavailable when the service fails, is overloaded or unreachable
// for the policy's attempts, and the context error when a context ends first.
// Any other upstream failure is returned as a plain error that carries an
// excerpt of the response body.
func (r *Reader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	snapshot, _, _, err := r.Fetch(ctx, s, "")
	return snapshot, err
}

// Fetch returns a representation and its ETag, or unchanged=true for 304.
//
// Fetch sends the ETag it is given as If-None-Match; when the service answers
// that the representation did not change, Fetch returns unchanged with the
// same ETag and no snapshot. It returns what Resolve returns.
func (r *Reader) Fetch(ctx context.Context, s ucs.Selector, etag string) (ucs.Snapshot, string, bool, error) {
	if err := s.Validate(); err != nil {
		return ucs.Snapshot{}, "", false, err
	}

	var (
		next      string
		unchanged bool
	)

	snapshot, err := r.policy.Retry(ctx, func(ctx context.Context) (ucs.Snapshot, error) {
		var (
			snapshot ucs.Snapshot
			err      error
		)

		snapshot, next, unchanged, err = r.exchange(ctx, s, etag)

		return snapshot, err
	})
	if err != nil {
		return ucs.Snapshot{}, "", false, err
	}

	return snapshot, next, unchanged, nil
}

// exchange performs one HTTP request. Its errors are classified for the
// policy: a transport failure and a 5xx or 429 status wrap ErrUnavailable,
// 401 and 403 are ErrUnauthorized, 404 is ErrMissing, and a 400 whose body
// rejects the selector is ErrInvalidSelector.
func (r *Reader) exchange(ctx context.Context, s ucs.Selector, etag string) (ucs.Snapshot, string, bool, error) {
	target := r.upstream.JoinPath("v1", "config", url.PathEscape(s.Application))

	query := url.Values{"zone": {s.Zone}, "host": {s.Host}}
	if s.DC != "" {
		query.Set("dc", s.DC)
	}

	target.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return ucs.Snapshot{}, "", false, err
	}

	req.Header.Set("Authorization", "Bearer "+r.token)
	// The service spends at most what is left of this attempt.
	if deadline, ok := ctx.Deadline(); ok {
		req.Header.Set("X-UCS-Timeout-Ms", strconv.FormatInt(max(1, time.Until(deadline).Milliseconds()), 10))
	}

	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	res, err := r.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return ucs.Snapshot{}, "", false, err
		}

		return ucs.Snapshot{}, "", false, errors.Join(ucs.ErrUnavailable, err)
	}

	defer func() { _ = res.Body.Close() }()

	switch {
	case res.StatusCode == http.StatusOK:
		return r.decode(res)
	case res.StatusCode == http.StatusNotModified && etag != "":
		return ucs.Snapshot{}, etag, true, nil
	}
	// The token never reaches an error, whatever the service echoes back.
	snippet := strings.ReplaceAll(discard(res.Body), r.token, "[redacted]")

	detail := status(res, snippet)
	switch {
	case res.StatusCode == http.StatusBadRequest && strings.HasPrefix(snippet, invalidSelector):
		if snippet == invalidSelector {
			return ucs.Snapshot{}, "", false, ucs.ErrInvalidSelector
		}

		return ucs.Snapshot{}, "", false, fmt.Errorf("%w: %s", ucs.ErrInvalidSelector, detail)
	case res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden:
		return ucs.Snapshot{}, "", false, fmt.Errorf("%w: %s", ErrUnauthorized, detail)
	case res.StatusCode == http.StatusNotFound:
		return ucs.Snapshot{}, "", false, ErrMissing
	case res.StatusCode >= 500, res.StatusCode == http.StatusTooManyRequests:
		return ucs.Snapshot{}, "", false, fmt.Errorf("%w: %s", ucs.ErrUnavailable, detail)
	}

	return ucs.Snapshot{}, "", false, fmt.Errorf("upstream returned %s", detail)
}

// status describes a response for an error message: its status line and,
// when the body says something, the start of it.
func status(res *http.Response, snippet string) string {
	line := fmt.Sprintf("HTTP %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	if snippet == "" {
		return line
	}

	return line + ": " + snippet
}

// decode reads a 200 response: its revision metadata and its bounded body.
func (r *Reader) decode(res *http.Response) (ucs.Snapshot, string, bool, error) {
	rev, err := strconv.ParseUint(res.Header.Get("X-UCS-Revision"), 10, 64)
	if err != nil || rev == 0 || res.Header.Get("ETag") == "" {
		return ucs.Snapshot{}, "", false, errors.New("invalid upstream revision metadata")
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxYAMLBytes+1))
	if err != nil {
		return ucs.Snapshot{}, "", false, errors.Join(ucs.ErrUnavailable, err)
	}

	if len(data) == 0 || len(data) > maxYAMLBytes {
		return ucs.Snapshot{}, "", false, errors.New("invalid upstream YAML length")
	}

	return ucs.Snapshot{Revision: rev, YAML: data}, res.Header.Get("ETag"), false, nil
}

// discard reads a bounded amount of a body that will not be used, so that
// closing it leaves the connection reusable, and returns the start of it as
// an excerpt for an error message.
func discard(body io.Reader) string {
	head := make([]byte, maxSnippetBytes+1)
	n, _ := io.ReadFull(body, head)
	_, _ = io.CopyN(io.Discard, body, maxDrainBytes)

	return excerpt(head[:n])
}

// excerpt renders the start of a body as one line of printable text of at
// most maxSnippetBytes bytes, ending in an ellipsis when it cut something, so
// that an error message stays short and sane whatever the upstream wrote.
func excerpt(body []byte) string {
	var text strings.Builder

	for _, r := range string(body) {
		switch {
		case unicode.IsSpace(r):
			if text.Len() > 0 {
				text.WriteByte(' ')
			}
		case unicode.IsPrint(r):
			text.WriteRune(r)
		}
	}

	line := strings.Join(strings.Fields(text.String()), " ")

	var cut strings.Builder

	truncated := len(body) > maxSnippetBytes
	for _, r := range line {
		if size := utf8.RuneLen(r); cut.Len()+size > maxSnippetBytes {
			truncated = true
			break
		}

		cut.WriteRune(r)
	}

	if truncated {
		cut.WriteString("...")
	}

	return cut.String()
}
