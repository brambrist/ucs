// The ucsd reference page of the documentation, docs/reference/cli/ucsd.md, is
// generated from the help text of these commands: the usage, the synopsis of
// each command and its flag set. Regenerate the page after any of them
// changes, with `make docs-generate` or `go generate ./internal/server`; the
// Makefile target docs-cli-check fails while the committed page differs.
// The generator is scripts/genclidoc.

package server

//go:generate go run ../../scripts/genclidoc -only ucsd -out ../../docs/reference/cli
