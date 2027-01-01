package server

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/brambrist/ucs"
)

// parseAgentConfig takes the selector from the flags in file mode and from
// each request in loopback mode, so only file mode validates it. Loopback
// mode once validated the empty selector and could not start.
func TestParseAgentConfig(t *testing.T) {
	t.Parallel()

	const upstream = "http://127.0.0.1:8080"

	policy := ucs.DefaultReadPolicy()

	tests := []struct {
		name string
		args []string
		// want is compared when wantErr is empty; the token is empty in every
		// case. selectorErr marks the expected errors that must wrap
		// ucs.ErrInvalidSelector.
		want        agentConfig
		wantErr     string
		selectorErr bool
	}{
		{
			name: "loopback mode is the default",
			args: []string{"--upstream", upstream},
			want: agentConfig{upstream: upstream, listen: defaultListen, policy: policy},
		},
		{
			name: "loopback mode with an explicit address",
			args: []string{"--upstream", upstream, "--listen", "127.0.0.1:9000"},
			want: agentConfig{upstream: upstream, listen: "127.0.0.1:9000", policy: policy},
		},
		{
			name: "loopback mode with a read policy",
			args: []string{"--upstream", upstream, "--read-timeout", "3s", "--read-max-attempts", "5"},
			want: agentConfig{upstream: upstream, listen: defaultListen, policy: ucs.ReadPolicy{
				Timeout: 3 * time.Second, AttemptTimeout: policy.AttemptTimeout, MaxAttempts: 5,
			}},
		},
		{
			name: "file mode with a selector",
			args: []string{"--upstream", upstream, "--output", "config.yaml", "--application", "checkout", "--zone", "dc1", "--host", "worker-01"},
			want: agentConfig{
				upstream: upstream, output: "config.yaml", policy: policy,
				selector: ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"},
			},
		},
		{
			name:    "selector flags require file output",
			args:    []string{"--upstream", upstream, "--application", "checkout"},
			wantErr: "selector flags require file output",
		},
		{
			name:    "listener must be loopback",
			args:    []string{"--upstream", upstream, "--listen", "0.0.0.0:9000"},
			wantErr: "numeric loopback",
		},
		{
			name:        "file mode requires an application",
			args:        []string{"--upstream", upstream, "--output", "config.yaml"},
			wantErr:     "application is required",
			selectorErr: true,
		},
		{
			name:        "file mode validates the selector",
			args:        []string{"--upstream", upstream, "--output", "config.yaml", "--application", "checkout", "--host", "worker-01"},
			wantErr:     "host requires zone",
			selectorErr: true,
		},
		{
			name:    "one mode only",
			args:    []string{"--upstream", upstream, "--output", "config.yaml", "--listen", "127.0.0.1:9000"},
			wantErr: "choose loopback or file mode",
		},
		{
			name:    "read policy is validated",
			args:    []string{"--upstream", upstream, "--read-max-attempts", "0"},
			wantErr: "--read-* flags",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			config, err := parseAgentConfig(test.args, fixedEnv(nil), io.Discard, io.Discard)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("parseAgentConfig() error = %v, want none", err)
				}

				config.options = nil
				if !reflect.DeepEqual(*config, test.want) {
					t.Errorf("parseAgentConfig() = %+v, want %+v", *config, test.want)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("parseAgentConfig() error = %v, want a message containing %q", err, test.wantErr)
			}

			if got := errors.Is(err, ucs.ErrInvalidSelector); got != test.selectorErr {
				t.Errorf("errors.Is(err, ErrInvalidSelector) = %v, want %v", got, test.selectorErr)
			}
		})
	}
}
