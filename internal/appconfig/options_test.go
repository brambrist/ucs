package appconfig

import (
	"bytes"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsPrecedenceAndRedaction(t *testing.T) {
	t.Setenv("UCS_READ_TOKEN", "env-secret")
	t.Setenv("UCS_MONGO_URI", "mongodb://user:password@localhost")
	path := filepath.Join(t.TempDir(), "startup.yaml")

	data := `database: file-db
listen: "127.0.0.1:8081"
storage-setup: true
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	flags.String("database", "ucs", "")
	flags.String("listen", "127.0.0.1:8080", "")
	flags.Int("retention", 20, "")
	flags.Bool("storage-setup", false, "")
	ConfigFlag(flags)

	if err := flags.Parse([]string{"--config", path, "--database", "arg-db", "--storage-setup=false"}); err != nil {
		t.Fatal(err)
	}

	options, err := Resolve(flags, nil, "ucsd.yaml")
	if err != nil {
		t.Fatal(err)
	}

	options.Credentials(os.Getenv, "UCS_READ_TOKEN", "UCS_MONGO_URI")

	want := Options{
		"database":       {Value: "arg-db", Source: "linearg"},
		"listen":         {Value: "127.0.0.1:8081", Source: "conf file"},
		"retention":      {Value: "20", Source: "default"},
		"UCS_READ_TOKEN": {Value: "[redacted]", Source: "env"},
		"UCS_MONGO_URI":  {Value: "[redacted]", Source: "env"},
		"storage-setup":  {Value: "false", Source: "linearg"},
	}
	for name, expected := range want {
		if got := options[name]; got != expected {
			t.Errorf("%s = %+v, want %+v", name, got, expected)
		}
	}

	var output bytes.Buffer
	options.Log(slog.New(slog.NewJSONHandler(&output, nil)), "server")

	for _, secret := range []string{"env-secret", "file-secret", "password"} {
		if strings.Contains(output.String(), secret) {
			t.Error("startup log contains a credential")
		}
	}
}

func TestDiscovery(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)

	if err := os.Mkdir(".config", 0o700); err != nil {
		t.Fatal(err)
	}

	parse := func(args ...string) Option {
		flags := flag.NewFlagSet("server", flag.ContinueOnError)
		flags.String("database", "ucs", "")
		ConfigFlag(flags)

		if err := flags.Parse(args); err != nil {
			t.Fatal(err)
		}

		settings, err := Resolve(flags, nil, "ucsd.yaml")
		if err != nil {
			t.Fatal(err)
		}

		return settings["database"]
	}
	if got := parse(); got.Source != "default" {
		t.Fatal(got)
	}

	for _, path := range []string{".config/ucsd.yaml", ".ucsd.yaml", "explicit.yaml"} {
		if err := os.WriteFile(path, []byte("database: "+path), 0o600); err != nil {
			t.Fatal(err)
		}

		var args []string
		if path == "explicit.yaml" {
			args = []string{"--config", path}
		}

		if got := parse(args...); got.Value != path || got.Source != "conf file" {
			t.Fatal(got)
		}
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.yaml")
	for _, data := range []string{"UCS_READ_TOKEN: secret", "UCS_MONGO_URI: secret", "password: secret", "unknown: value", "database: a\ndatabase: b", "database: a\n---\ndatabase: b", "database: " + strings.Repeat("x", 1<<20)} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}

		flags := flag.NewFlagSet("server", flag.ContinueOnError)
		flags.String("database", "ucs", "")
		ConfigFlag(flags)

		if err := flags.Parse([]string{"--config", path}); err != nil {
			t.Fatal(err)
		}

		_, err := Resolve(flags, nil, "ucsd.yaml")
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid configuration accepted or disclosed")
		}
	}

	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	ConfigFlag(flags)

	if err := flags.Parse([]string{"--config", path + ".missing"}); err != nil {
		t.Fatal(err)
	}

	if _, err := Resolve(flags, nil, "ucsd.yaml"); err == nil {
		t.Fatal("ignored missing explicit config")
	}
}
