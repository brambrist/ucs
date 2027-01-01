package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/agent"
	"github.com/brambrist/ucs/internal/appconfig"
	"github.com/brambrist/ucs/remote"
)

// defaultListen is the address the server and the loopback agent bind when
// none is given.
const defaultListen = "127.0.0.1:8080"

// agentConfig is the validated configuration of one agent run.
type agentConfig struct {
	options  appconfig.Options
	skipTLS  bool
	upstream string
	token    string
	policy   ucs.ReadPolicy
	// selector is the configuration file mode manages.
	selector ucs.Selector
	// Exactly one is set: listen for loopback mode, output for file mode.
	listen, output string
}

func runAgent(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, logger *slog.Logger) error {
	config, err := parseAgentConfig(args, getenv, stdout, stderr)
	if err != nil {
		return err
	}

	config.options.Log(logger, "agent")

	reader, err := remote.NewWithOptions(config.upstream, config.token, config.policy, remote.Options{SkipTLSVerify: config.skipTLS, Logger: logger})
	if err != nil {
		return err
	}

	if config.output != "" {
		return agent.RunFile(ctx, reader, config.selector, config.output, logger)
	}

	return serve(ctx, config.listen, "", "", readHandler(reader, ucs.Selector{}, ""), config.policy.Timeout, logger)
}

// parseAgentConfig parses and validates the agent command line: the read
// policy, the mode and, for it, the selector or the loopback address. The
// upstream is left to remote.New, which owns its rules and contacts nothing.
func parseAgentConfig(args []string, getenv func(string) string, stdout, stderr io.Writer) (*agentConfig, error) {
	var config agentConfig

	defaults := ucs.DefaultReadPolicy()
	flags := newFlags("agent", "  ucsd agent [flags] --listen ADDRESS\n"+
		"  ucsd agent [flags] --output FILE --application NAME [--dc DC] [--zone ZONE] [--host HOST]")
	appconfig.ConfigFlag(flags)
	flags.BoolVar(&config.skipTLS, "upstream-tls-skip-verify", false, "skip upstream certificate verification for tests")
	flags.StringVar(&config.upstream, "upstream", "", "UCS read service URL")
	flags.StringVar(&config.listen, "listen", "", "numeric loopback listen address (default "+defaultListen+")")
	flags.StringVar(&config.output, "output", "", "managed YAML output path for file mode")
	flags.StringVar(&config.selector.Application, "application", "", "application for file mode")
	flags.StringVar(&config.selector.DC, "dc", "", "data center for file mode")
	flags.StringVar(&config.selector.Zone, "zone", "", "zone for file mode")
	flags.StringVar(&config.selector.Host, "host", "", "host for file mode")
	flags.DurationVar(&config.policy.Timeout, "read-timeout", defaults.Timeout, "total read deadline")
	flags.DurationVar(&config.policy.AttemptTimeout, "read-attempt-timeout", defaults.AttemptTimeout, "deadline per read attempt")
	flags.IntVar(&config.policy.MaxAttempts, "read-max-attempts", defaults.MaxAttempts, "maximum attempts per read")

	if err := parseFlags(flags, args, stdout, stderr); err != nil {
		return nil, err
	}

	opts, err := appconfig.Resolve(flags, nil, "ucs-agent.yaml")
	if err != nil {
		return nil, err
	}

	opts.Credentials(getenv, "UCS_READ_TOKEN")

	config.options = opts
	if flags.NArg() != 0 || (config.listen != "" && config.output != "") {
		return nil, errors.New("choose loopback or file mode")
	}

	policy, err := config.policy.Normalized()
	if err != nil {
		return nil, fmt.Errorf("--read-* flags: %w", err)
	}

	config.policy, config.token = policy, getenv("UCS_READ_TOKEN")
	if config.output == "" {
		if config.selector != (ucs.Selector{}) {
			return nil, errors.New("selector flags require file output")
		}

		if config.listen == "" {
			config.listen = defaultListen
		}

		if err := loopbackAddress(config.listen); err != nil {
			return nil, err
		}

		return &config, nil
	}
	// File mode manages exactly the configuration the selector names. Loopback
	// mode has no selector of its own: each request brings one.
	if err := config.selector.Validate(); err != nil {
		return nil, err
	}

	return &config, nil
}

// loopbackAddress requires a numeric loopback host, which keeps the agent's
// unauthenticated listener off every network but the host's own.
func loopbackAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("agent listener requires a numeric loopback address")
	}

	return nil
}
