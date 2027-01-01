// Package appconfig resolves command settings and logs their provenance.
package appconfig

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs/internal/buildinfo"
)

// Option records a setting and the source of its effective value.
type Option struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// Options holds the redacted startup diagnostics.
type Options map[string]Option

// Flags snapshots a parsed FlagSet. The caller can update derived defaults
// before logging by taking the snapshot after validation.
func Flags(flags *flag.FlagSet) Options {
	options := make(Options)

	flags.VisitAll(func(f *flag.Flag) {
		options[f.Name] = Option{Value: f.Value.String(), Source: "default"}
	})
	flags.Visit(func(f *flag.Flag) {
		options[f.Name] = Option{Value: f.Value.String(), Source: "linearg"}
	})

	return options
}

// Log writes the startup banner to the command logger.
func (o Options) Log(logger *slog.Logger, mode string) {
	logger.Info("UCS startup", "version", buildinfo.Version, "commit", buildinfo.Commit,
		"build_date", buildinfo.Date, "mode", mode, "options", o)
}

// Redact masks a nonempty setting.
func (o Options) Redact(name string) {
	option := o[name]
	if option.Value != "" {
		option.Value = "[redacted]"
		o[name] = option
	}
}

// ConfigFlag registers the YAML file selector.
func ConfigFlag(flags *flag.FlagSet) {
	flags.String("config", "", "YAML startup options file")
}

// Resolve applies file settings to flags omitted from the command line.
// A shared flag set validates settings belonging to a sibling command.
func Resolve(flags, shared *flag.FlagSet, name string) (Options, error) {
	path := flags.Lookup("config").Value.String()
	commandLine := map[string]bool{}

	flags.Visit(func(f *flag.Flag) { commandLine[f.Name] = true })

	if path == "" && commandLine["config"] {
		return nil, errors.New("--config requires a path")
	}

	selected, err := discover(path, name)
	if err != nil {
		return nil, err
	}

	sources := map[string]string{}

	if selected != "" {
		if path == "" {
			if err := flags.Set("config", selected); err != nil {
				return nil, err
			}

			sources["config"] = "conf file"
		}

		values, err := readConfig(selected)
		if err != nil {
			return nil, err
		}

		for name, value := range values {
			if flags.Lookup(name) == nil && shared != nil && name != "config" && shared.Lookup(name) != nil {
				if err := shared.Set(name, value); err != nil {
					return nil, fmt.Errorf("invalid config file value for %s", name)
				}

				continue
			}

			if flags.Lookup(name) == nil || name == "config" {
				return nil, errors.New("unknown startup option in config file")
			}

			if commandLine[name] {
				continue
			}

			if err := flags.Set(name, value); err != nil {
				return nil, fmt.Errorf("invalid config file value for %s", name)
			}

			sources[name] = "conf file"
		}
	}

	options := Flags(flags)
	if options["config"].Value == "" {
		options["config"] = Option{Value: "absent, using defaults", Source: "default"}
	}

	for name, source := range sources {
		options[name] = Option{Value: options[name].Value, Source: source}
	}

	options.Redact("admin-url")
	options.Redact("upstream")

	return options, nil
}

// Credentials records the presence of environment values without storing secrets.
func (o Options) Credentials(getenv func(string) string, names ...string) {
	for _, name := range names {
		o[name] = Option{Source: "default"}
		if getenv(name) != "" {
			o[name] = Option{Value: "[redacted]", Source: "env"}
		}
	}
}

func discover(path, name string) (string, error) {
	if path != "" {
		return path, nil
	}

	local := "./." + name
	if _, err := os.Stat(local); err == nil {
		return local, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}

	user := filepath.Join(home, ".config", name)
	if _, err := os.Stat(user); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}

	return user, nil
}

func readConfig(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open startup config: %w", err)
	}
	defer func() { _ = file.Close() }()

	const maxBytes = 1 << 20

	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, errors.New("cannot read startup config within 1 MiB")
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))

	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("startup config must be a YAML mapping")
	}

	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("startup config must contain one YAML document")
	}

	values := make(map[string]string)

	fields := doc.Content[0].Content
	for i := 0; i < len(fields); i += 2 {
		key, value := fields[i], fields[i+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" ||
			value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" {
			return nil, errors.New("startup config options require string keys and scalar values")
		}

		if _, exists := values[key.Value]; exists {
			return nil, errors.New("duplicate startup option in config file")
		}

		values[key.Value] = value.Value
	}

	return values, nil
}
