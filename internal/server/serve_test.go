package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// logLines receives every line the logger emits.
type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	select {
	case l <- string(p):
	default:
	}

	return len(p), nil
}

// awaitListener returns the address serve reports once it listens.
func awaitListener(t *testing.T, lines logLines) string {
	t.Helper()

	for {
		select {
		case line := <-lines:
			var record struct {
				Message string `json:"msg"`
				Address string `json:"address"`
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("log line %q is not JSON: %v", line, err)
			}

			if record.Message == "UCS listener started" {
				if record.Address == "" {
					t.Fatalf("listener started without an address: %s", line)
				}

				return record.Address
			}
		case <-time.After(5 * time.Second):
			t.Fatal("serve did not report a listener within 5 s")
		}
	}
}

// fetch performs a GET with the headers and returns the status, the response
// headers and the body, with the body read and closed.
func fetch(ctx context.Context, url string, headers map[string]string) (int, http.Header, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, "", err
	}

	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, "", err
	}

	body, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	return resp.StatusCode, resp.Header, string(body), errors.Join(err, closeErr)
}

func TestServeStopsWithContext(t *testing.T) {
	lines := make(logLines, 32)
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, "127.0.0.1:0", "", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}), time.Second, slog.New(slog.NewJSONHandler(lines, nil)))
	}()

	address := awaitListener(t, lines)

	status, _, body, err := fetch(ctx, "http://"+address+"/readyz", nil)
	if err != nil || status != http.StatusTeapot {
		t.Fatalf("GET = %d, %q, %v; want the handler's 418", status, body, err)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve after the context ended = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return within 5 s of the context ending")
	}

	if _, _, _, err := fetch(t.Context(), "http://"+address+"/readyz", nil); err == nil {
		t.Fatal("the listener still accepts connections after serve returned")
	}
}

func TestServeReportsListenerFailures(t *testing.T) {
	t.Parallel()
	// A documentation address (RFC 5737) is never local, so the bind fails on
	// every platform; "in use" does not, as Go sets SO_REUSEADDR on listeners.
	for _, test := range []struct {
		name, address, cert, key string
		wantIs                   error
		wantText                 string
	}{
		{name: "address that cannot be bound", address: "203.0.113.1:80", wantText: "listen on 203.0.113.1:80: "},
		{name: "unparseable address", address: "127.0.0.1", wantText: "listen on 127.0.0.1: listen tcp: address 127.0.0.1: missing port in address"},
		{name: "missing TLS certificate", address: "127.0.0.1:0", cert: "absent.crt", key: "absent.key", wantText: "serve UCS:", wantIs: os.ErrNotExist},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err := serve(ctx, test.address, test.cert, test.key, http.NotFoundHandler(), time.Second, discardLogger())
			if err == nil || !strings.Contains(err.Error(), test.wantText) || (test.wantIs != nil && !errors.Is(err, test.wantIs)) {
				t.Fatalf("serve() = %v, want an error containing %q and wrapping %v", err, test.wantText, test.wantIs)
			}
		})
	}
}
