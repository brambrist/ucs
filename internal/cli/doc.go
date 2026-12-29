// The ucsctl reference page of the documentation, docs/reference/cli/ucsctl.md,
// is generated from the help text of these commands: the usage, the flag sets
// and their descriptions. Regenerate the page after any of them changes, with
// `make docs-generate` or `go generate ./internal/cli`; the Makefile target
// docs-cli-check fails while the committed page differs. The generator
// is scripts/genclidoc.

package cli

//go:generate go run ../../scripts/genclidoc -only ucsctl -out ../../docs/reference/cli
