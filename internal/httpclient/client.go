// Package httpclient builds UCS HTTP clients with redirects disabled.
package httpclient

import (
	"crypto/tls"
	"errors"
	"net/http"
	"time"
)

// New creates a redirect-free HTTP client with an optional test-only TLS override.
func New(timeout time.Duration, skipVerify bool) (*http.Client, error) {
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	if skipVerify {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("TLS override requires the standard HTTP transport")
		}

		transport := base.Clone()
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}

		transport.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // explicit test-only option on this client
		client.Transport = transport
	}

	return client, nil
}
