// Package httpclient builds UCS HTTP clients with redirects disabled.
package httpclient

import (
	"crypto/tls"
	"errors"
	"net/http"
	"time"
)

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
		transport.TLSClientConfig.InsecureSkipVerify = true
		client.Transport = transport
	}
	return client, nil
}
