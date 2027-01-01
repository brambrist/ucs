// Package buildinfo reports metadata supplied by the build.
package buildinfo

import (
	"fmt"
	"io"
)

var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

func Print(w io.Writer, command string) error {
	_, err := fmt.Fprintf(w, "%s %s (commit %s, built %s)\n", command, Version, Commit, Date)
	return err
}
