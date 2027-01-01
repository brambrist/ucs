package cli

import (
	"bytes"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// output is a command's streams with everything captured.
type output struct {
	stdout, stderr strings.Builder
}

func (o *output) streams(stdin io.Reader) Streams {
	return Streams{Stdin: stdin, Stdout: &o.stdout, Stderr: &o.stderr}
}

func discardStreams() Streams {
	return Streams{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}
}

// Help goes to stdout, the command's own flags included, and exits
// successfully; an unknown flag reports its real message on stderr.
func TestRunHelp(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		args   []string
		stdout []string // substrings of stdout
	}{
		{name: "--help", args: []string{"--help"}, stdout: []string{"ucsctl upload FILE", "ucsctl backup [--out FILE]"}},
		{name: "-h", args: []string{"-h"}, stdout: []string{"ucsctl restore --from FILE"}},
		{name: "upload --help", args: []string{"upload", "--help"}, stdout: []string{"-create\n", "create a missing application", "-if-match string"}},
		{name: "upload --help after the operand", args: []string{"upload", "checkout.yaml", "--help"}, stdout: []string{"Usage of upload:"}},
		{name: "download -h", args: []string{"download", "-h"}, stdout: []string{"-revision int", "retained revision number", "-out string"}},
		{name: "backup --help", args: []string{"backup", "--help"}, stdout: []string{"Usage of backup:", "-out string", "backup file"}},
		{name: "restore --help", args: []string{"restore", "--help"}, stdout: []string{"Usage of restore:", "-from string", "archive file"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var out output
			if err := Run(t.Context(), test.args, fixedEnv(nil), out.streams(nil)); err != nil {
				t.Fatalf("Run() = %v, want nil", err)
			}

			for _, want := range test.stdout {
				if !strings.Contains(out.stdout.String(), want) {
					t.Errorf("stdout = %q, want it to contain %q", out.stdout.String(), want)
				}
			}

			if out.stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want nothing for help", out.stderr.String())
			}
		})
	}
}

// A flag error carries the flag package's message, wrapped, together with the
// command's usage on stderr; stdout stays clean for data.
func TestRunFlagErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, want string
		args       []string
	}{
		{name: "unknown flag", want: "upload: flag provided but not defined: -nope", args: []string{"upload", "--create", "--nope", "checkout.yaml"}},
		{name: "malformed value", want: `download: invalid value "x" for flag -revision: parse error`, args: []string{"download", "--revision", "x", "checkout"}},
		{name: "archive argument", want: "the archive commands take no arguments", args: []string{"backup", "extra"}},
		{name: "restore without a path", want: "an archive path is required", args: []string{"restore"}},
		{name: "no command", want: "expected a command; see ucsctl --help", args: nil},
		{name: "unknown command", want: `unknown command "worker"; see ucsctl --help`, args: []string{"worker"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var out output

			err := Run(t.Context(), test.args, fixedEnv(nil), out.streams(nil))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}

			if out.stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing for a failed command", out.stdout.String())
			}

			if strings.HasPrefix(test.name, "unknown flag") || strings.HasPrefix(test.name, "malformed") {
				if !strings.Contains(out.stderr.String(), "Usage of ") || !strings.Contains(out.stderr.String(), test.want[strings.Index(test.want, ":")+2:]) {
					t.Fatalf("stderr = %q, want the flag message and the command's usage", out.stderr.String())
				}
			}
		})
	}
}

// The single operand may sit before the flags, after them, or between them.
func TestParseOperand(t *testing.T) {
	t.Parallel()

	newFlags := func() *flag.FlagSet { return flag.NewFlagSet("upload", flag.ContinueOnError) }

	for _, test := range []struct {
		name    string
		args    []string
		operand string
		want    string
	}{
		{name: "operand only", args: []string{"checkout.yaml"}, operand: "checkout.yaml"},
		{name: "flags first", args: []string{"--create", "checkout.yaml"}, operand: "checkout.yaml"},
		{name: "operand first", args: []string{"checkout.yaml", "--create"}, operand: "checkout.yaml"},
		{name: "operand between flags", args: []string{"--create", "checkout.yaml", "--if-match", `"r1"`}, operand: "checkout.yaml"},
		{name: "no operand", args: []string{"--create"}, want: "expected one argument"},
		{name: "no operand, no flags", args: nil, want: "expected one argument"},
		{name: "two operands", args: []string{"a.yaml", "b.yaml", "--create"}, want: "expected one argument"},
		{name: "operand after flags, then another", args: []string{"--create", "a.yaml", "b.yaml"}, want: "expected one argument"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			command := &command{name: "upload", streams: discardStreams()}
			flags := newFlags()
			flags.Bool("create", false, "create a missing application")
			flags.String("if-match", "", "expected source revision ETag")

			operand, err := command.parseOperand(flags, test.args)
			switch {
			case test.want != "":
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("parseOperand() = %v, want an error containing %q", err, test.want)
				}
			case err != nil || operand != test.operand:
				t.Fatalf("parseOperand() = %q, %v, want %q", operand, err, test.operand)
			}
		})
	}
}

// The upload preconditions and the source itself are checked before any
// request is made, so no server is needed.
func TestUploadPreconditions(t *testing.T) {
	t.Parallel()

	sourcePath := filepath.Join(t.TempDir(), "checkout.yaml")
	if err := os.WriteFile(sourcePath, checkoutFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "neither flag", args: []string{"upload", sourcePath}, want: "supply exactly one of --create or --if-match"},
		{name: "both flags", args: []string{"upload", "--create", "--if-match", `"r1"`, sourcePath}, want: "supply exactly one of --create or --if-match"},
		{name: "unquoted ETag", args: []string{"upload", "--if-match", "r1", sourcePath}, want: "--if-match requires a quoted revision ETag"},
		{name: "missing file", args: []string{"upload", "--create", filepath.Join(t.TempDir(), "absent.yaml")}, want: "open upload:"},
		{
			name: "invalid source", want: "upload requires valid UCS source YAML:",
			args: func() []string {
				path := filepath.Join(t.TempDir(), "invalid.yaml")
				if err := os.WriteFile(path, []byte("application: [unclosed"), 0o600); err != nil {
					t.Fatal(err)
				}

				return []string{"upload", "--create", path}
			}(),
		},
		{
			name: "slash in the application", want: `upload requires valid UCS source YAML: invalid source document: line 2: application: invalid application name`,
			args: func() []string {
				path := filepath.Join(t.TempDir(), "slash.yaml")
				if err := os.WriteFile(path, bytes.Replace(checkoutFixture(t), []byte("application: checkout"), []byte("application: a/b"), 1), 0o600); err != nil {
					t.Fatal(err)
				}

				return []string{"upload", "--create", path}
			}(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := Run(t.Context(), test.args, fixedEnv(nil), discardStreams())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

// --revision selects one retained revision, and only a positive one.
func TestDownloadRevisionValidation(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "zero", args: []string{"download", "--revision", "0", "checkout"}, want: "--revision must be positive"},
		{name: "negative", args: []string{"download", "--revision", "-3", "checkout"}, want: "--revision must be positive"},
		{name: "empty output", args: []string{"download", "--out", "", "checkout"}, want: "download requires a valid application and output"},
		{name: "no application", args: []string{"download"}, want: "expected one argument"},
		{name: "path as application", args: []string{"download", "a/b"}, want: "download requires a valid application and output"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := Run(t.Context(), test.args, fixedEnv(nil), discardStreams())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() = %v, want an error containing %q", err, test.want)
			}
		})
	}
}

func TestAdminTLS(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := filepath.Join(t.TempDir(), "ucsctl.yaml")
	if err := os.WriteFile(config, []byte("admin-url: "+server.URL+"\nadmin-tls-skip-verify: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, skip := range []bool{false, true, false} {
		var out output

		args := []string{"download", "checkout", "--config", config}
		if !skip {
			args = append(args, "--admin-tls-skip-verify=false")
		}

		err := Run(t.Context(), args, fixedEnv(map[string]string{"UCS_ADMIN_TOKEN": credential}), out.streams(nil))

		logs := out.stderr.String()
		if err == nil || strings.Contains(err.Error(), "HTTP 503") != skip || strings.Contains(logs, "verification disabled") != skip || strings.Contains(logs, credential) {
			t.Fatalf("skip=%v, error: %v", skip, err)
		}
	}
}
