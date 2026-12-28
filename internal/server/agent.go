package server

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/agent"
	"github.com/brambrist/ucs/remote"
)

func runAgent(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, logger *slog.Logger) error {
	flags := flag.NewFlagSet("agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	upstream := flags.String("upstream", "", "UCS read service URL")
	listen := flags.String("listen", "", "numeric loopback listen address (default 127.0.0.1:8080)")
	output := flags.String("output", "", "managed YAML output path for file mode")
	var selector ucs.Selector
	flags.StringVar(&selector.Application, "application", "", "application for file mode")
	flags.StringVar(&selector.DC, "dc", "", "data center for file mode")
	flags.StringVar(&selector.Zone, "zone", "", "zone for file mode")
	flags.StringVar(&selector.Host, "host", "", "host for file mode")
	policy := ucs.DefaultReadPolicy()
	flags.DurationVar(&policy.Timeout, "read-timeout", policy.Timeout, "total read deadline")
	flags.DurationVar(&policy.AttemptTimeout, "read-attempt-timeout", policy.AttemptTimeout, "deadline per read attempt")
	flags.IntVar(&policy.MaxAttempts, "read-max-attempts", policy.MaxAttempts, "maximum attempts per read")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || (*listen != "" && *output != "") {
		return errors.New("choose loopback or file mode")
	}
	reader, err := remote.New(*upstream, getenv("UCS_READ_TOKEN"), policy)
	if err != nil {
		return err
	}
	if *output != "" {
		if err := selector.Validate(); err != nil {
			return err
		}
		return agent.RunFile(ctx, reader, selector, *output, logger)
	}
	if selector != (ucs.Selector{}) {
		return errors.New("selector flags require file output")
	}
	if *listen == "" {
		*listen = "127.0.0.1:8080"
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("agent listener requires a numeric loopback address")
	}
	return serve(ctx, *listen, "", "", readHandler(reader, ucs.Selector{}, ""), policy.Timeout, logger)
}
