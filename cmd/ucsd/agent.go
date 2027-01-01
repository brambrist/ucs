package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"

	"feanor/ucs"
	"feanor/ucs/internal/agent"
	"feanor/ucs/internal/appconfig"
	"feanor/ucs/remote"
)

func runAgent(ctx context.Context, args []string, logger *slog.Logger) error {
	flags := flag.NewFlagSet("agent", flag.ContinueOnError)
	options := registerAgentFlags(flags)
	settings, err := appconfig.Parse(flags, args, "ucs-agent.yaml", "UCS_READ_TOKEN")
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || (options.listen != "" && options.output != "") {
		return errors.New("choose loopback or file mode")
	}
	reader, err := remote.NewWithOptions(options.upstream, settings.Env("UCS_READ_TOKEN"), options.policy, remote.Options{SkipTLSVerify: options.skipTLS, Logger: logger})
	if err != nil {
		return err
	}
	mode := "agent-file"
	if options.output == "" {
		mode = "agent-loopback"
		if options.selector != (ucs.Selector{}) {
			return errors.New("selector flags require file output")
		}
		if options.listen == "" {
			options.listen = "127.0.0.1:8080"
		}
		host, _, err := net.SplitHostPort(options.listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("agent listener requires a numeric loopback address")
		}
	} else if err := options.selector.Validate(); err != nil {
		return err
	}
	settings.Options().Log(logger, mode)
	if options.output != "" {
		return agent.RunFile(ctx, reader, options.selector, options.output, logger)
	}
	return serve(ctx, options.listen, "", "", readHandler(reader, ucs.Selector{}, ""), options.policy.Timeout, logger)
}

type agentFlags struct {
	skipTLS                  bool
	upstream, listen, output string
	selector                 ucs.Selector
	policy                   ucs.ReadPolicy
}

func registerAgentFlags(flags *flag.FlagSet) *agentFlags {
	options := &agentFlags{}
	flags.BoolVar(&options.skipTLS, "upstream-tls-skip-verify", false, "skip upstream certificate verification for tests")
	flags.StringVar(&options.upstream, "upstream", "", "UCS read service URL")
	flags.StringVar(&options.listen, "listen", "", "numeric loopback listen address (default 127.0.0.1:8080)")
	flags.StringVar(&options.output, "output", "", "managed YAML output path for file mode")
	registerReadFlags(flags, &options.selector, &options.policy)
	return options
}
