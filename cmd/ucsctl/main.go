// Command ucsctl administers UCS through the administration API: it uploads
// and downloads application source, and backs up or restores the MongoDB
// namespace.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/brambrist/ucs/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := cli.Run(ctx, os.Args[1:], os.Getenv, cli.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
	if err != nil {
		// Nothing can be done about a failed write to stderr: the exit code
		// still reports the failure.
		_, _ = fmt.Fprintln(os.Stderr, "ucsctl:", err)

		os.Exit(1)
	}
}
