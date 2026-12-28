// Package remote reads resolved configurations from the UCS HTTP service.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/brambrist/ucs"
)

// ErrMissing indicates the upstream reported that the application is absent.
var ErrMissing = ucs.ErrMissing

const maxYAMLBytes = 8 << 20

// Reader fetches configurations from a UCS HTTP service. It implements
// ucs.Reader and retries transient failures under the ReadPolicy it was created
// with.
//
// The zero value is not usable: call New.
type Reader struct {
	upstream url.URL
	token    string
	policy   ucs.ReadPolicy
	client   *http.Client
}

// New uses TLS for remote services and permits plain HTTP on numeric loopback.
func New(upstream, token string, policy ucs.ReadPolicy) (*Reader, error) {
	address, err := url.Parse(upstream)
	if err != nil || address.Hostname() == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" ||
		(address.Scheme != "https" && (address.Scheme != "http" || !net.ParseIP(address.Hostname()).IsLoopback())) {
		return nil, errors.New("upstream must be an HTTPS URL or numeric loopback HTTP URL")
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("a valid upstream bearer token is required")
	}
	if policy == (ucs.ReadPolicy{}) {
		policy = ucs.DefaultReadPolicy()
	}
	if policy.Timeout <= 0 || policy.AttemptTimeout <= 0 || policy.MaxAttempts < 1 {
		return nil, errors.New("invalid read policy")
	}
	return &Reader{upstream: *address, token: token, policy: policy, client: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Resolve returns the snapshot for s, retrying transient upstream failures
// under the Reader's policy. The call is bounded by the policy timeout as well
// as by ctx.
//
// Resolve returns ErrMissing when the service reports the application absent,
// ErrInvalidSelector for a selector that is invalid here or rejected by the
// service, an error wrapping ErrUnavailable when the service stays unavailable
// or unreachable for the policy's attempts, and the context error when a
// context ends first. Any other upstream failure is returned as a plain error.
func (r *Reader) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	snapshot, _, _, err := r.Fetch(ctx, s, "")
	return snapshot, err
}

type attemptFunc func(context.Context, ucs.Selector) (ucs.Snapshot, error)

func (f attemptFunc) Resolve(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
	return f(ctx, s)
}

// Fetch returns a representation and its ETag, or unchanged=true for 304.
func (r *Reader) Fetch(ctx context.Context, s ucs.Selector, etag string) (ucs.Snapshot, string, bool, error) {
	if err := s.Validate(); err != nil {
		return ucs.Snapshot{}, "", false, err
	}
	if s.Application == "." || s.Application == ".." || strings.Contains(s.Application, "/") {
		return ucs.Snapshot{}, "", false, ucs.ErrInvalidSelector
	}
	var next string
	var unchanged bool
	reader, err := ucs.WithReadPolicy(attemptFunc(func(ctx context.Context, s ucs.Selector) (ucs.Snapshot, error) {
		var snapshot ucs.Snapshot
		var err error
		snapshot, next, unchanged, err = r.fetch(ctx, s, etag)
		return snapshot, err
	}), r.policy)
	if err != nil {
		return ucs.Snapshot{}, "", false, err
	}
	snapshot, err := reader.Resolve(ctx, s)
	if err != nil {
		return ucs.Snapshot{}, "", false, err
	}
	return snapshot, next, unchanged, nil
}

func (r *Reader) fetch(ctx context.Context, s ucs.Selector, etag string) (ucs.Snapshot, string, bool, error) {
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
	deadline, _ := ctx.Deadline()
	req.Header.Set("X-UCS-Timeout-Ms", strconv.FormatInt(max(1, time.Until(deadline).Milliseconds()), 10))
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return ucs.Snapshot{}, "", false, errors.Join(ucs.ErrUnavailable, err)
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		if etag != "" {
			return ucs.Snapshot{}, etag, true, nil
		}
		return ucs.Snapshot{}, "", false, errors.New("unexpected upstream 304")
	case http.StatusBadRequest:
		return ucs.Snapshot{}, "", false, ucs.ErrInvalidSelector
	case http.StatusNotFound:
		return ucs.Snapshot{}, "", false, ErrMissing
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests:
		return ucs.Snapshot{}, "", false, fmt.Errorf("%w: HTTP %d", ucs.ErrUnavailable, res.StatusCode)
	default:
		return ucs.Snapshot{}, "", false, fmt.Errorf("upstream returned HTTP %d", res.StatusCode)
	}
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
