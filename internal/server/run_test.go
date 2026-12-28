package server

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// fixedEnv builds a getenv function over a table; unlisted names are unset.
func fixedEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// Every case stops before touching MongoDB or the network, so the dispatch,
// flag and credential checks run without a replica set.
func TestRunRejectsInvalidInvocations(t *testing.T) {
	const usage = "usage: ucsd server|agent|storage [flags]"
	for _, test := range []struct {
		name   string
		args   []string
		env    map[string]string
		want   string // substring of the returned error
		stderr string // substring of the flag output
	}{
		{name: "no command", want: usage},
		{name: "unknown command", args: []string{"worker"}, want: usage},
		{name: "server help", args: []string{"server", "-h"}, stderr: "-listen string"},
		{name: "agent help", args: []string{"agent", "--help"}, stderr: "-upstream string"},
		{name: "unknown flag", args: []string{"server", "--port", "8080"}, want: "flag provided but not defined: -port", stderr: "Usage of server:"},
		{name: "unexpected argument", args: []string{"server", "extra"}, want: "unexpected server arguments"},
		{name: "storage usage", args: []string{"storage", "migrate", "extra"}, want: "usage: ucsd storage --database NAME migrate|delete-scope [scope-id]"},
		{name: "missing read token", args: []string{"server"}, want: "set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN for scoped access"},
		{
			name: "missing database URI",
			args: []string{"server"},
			env:  map[string]string{"UCS_READ_ALL_TOKEN": "all-selectors"},
			want: "set UCS_MONGO_URI and specify a database",
		},
		{
			name: "all-selector token with selector flag",
			args: []string{"server", "--application", "checkout"},
			env:  map[string]string{"UCS_READ_ALL_TOKEN": "all-selectors", "UCS_MONGO_URI": "mongodb://localhost/?replicaSet=ucs-test"},
			want: "UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stderr bytes.Buffer
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			err := Run(t.Context(), test.args, fixedEnv(test.env), &stderr, logger)
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("Run() = %v, want nil", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}
			if test.stderr != "" && !strings.Contains(stderr.String(), test.stderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), test.stderr)
			}
			if test.stderr == "" && stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want no output", stderr.String())
			}
		})
	}
}
