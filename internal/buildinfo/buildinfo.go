// Package buildinfo carries the version metadata that the Makefile stamps
// into the release binaries at link time through -X linker flags.
package buildinfo

import "fmt"

// Link-time metadata. The Makefile overrides every value through
// BUILDINFO_LDFLAGS; the literals below are what an unstamped "go run" or
// "go build" reports.
var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// Describe returns the one-line version report that the --version flag of
// program prints.
func Describe(program string) string {
	return fmt.Sprintf("%s %s (commit %s, built %s)", program, Version, Commit, Date)
}
