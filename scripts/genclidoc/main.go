// Command genclidoc renders the CLI reference pages of the documentation,
// docs/reference/cli/ucsd.md and docs/reference/cli/ucsctl.md, from the help
// text of the real commands.
//
// Usage:
//
//	go run ./scripts/genclidoc [-only ucsd|ucsctl] [-out DIR]
//
// The generator runs every command with --help through the Run functions the
// binaries call (internal/server.Run and internal/cli.Run), keeps what they
// write to the stdout they are given, and renders one Markdown section per
// command with that text verbatim in a code block. It reads nothing else: no
// os.Stdout capture, no environment, no clock, so the output is deterministic
// and `make docs-generate`, or `go generate ./internal/cli ./internal/server`,
// reproduces the committed pages byte for byte. The Makefile target
// docs-cli-check regenerates into a temporary directory and fails while
// the committed pages differ.
//
// The pages are excluded from the Markdown linters (.markdownlint-cli2.yaml,
// .prettierignore, .vale.ini), but the generator keeps them prettier-clean
// anyway; docs-cli-check proves it.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/brambrist/ucs/internal/cli"
	"github.com/brambrist/ucs/internal/server"
)

// page is one generated reference page.
type page struct {
	// binary is the name of the command the page documents.
	binary string
	// summary says, in one sentence, what the binary does.
	summary string
	// guides links the how-to guides that show the commands in use.
	guides string
	// version says what the --version flag prints.
	version string
	// sections are the commands, in the order the page shows them.
	sections []section
}

// section is one command of a page: its heading, the help text of the
// command, and an optional note under it.
type section struct {
	heading string
	text    string
	note    string
}

// storageOperands are the operands of `ucsd storage`: a section each, with the
// synopsis line the storage help prints for it.
var storageOperands = []string{"migrate", "delete-scope"}

func main() {
	out := flag.String("out", "docs/reference/cli", "directory of the generated pages")
	only := flag.String("only", "", "render only this binary, ucsd or ucsctl")

	flag.Parse()

	if *only != "" && *only != "ucsd" && *only != "ucsctl" {
		fail(fmt.Errorf("-only must be ucsd or ucsctl, got %q", *only))
	}

	if err := run(context.Background(), *out, *only); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "genclidoc:", err)
	os.Exit(1)
}

// run renders the selected pages into dir.
func run(ctx context.Context, dir, only string) error {
	pages, err := pages(ctx)
	if err != nil {
		return err
	}

	for _, p := range pages {
		if only != "" && p.binary != only {
			continue
		}

		if err := p.write(dir); err != nil {
			return err
		}
	}

	return nil
}

// emptyEnv is a process environment with nothing set: a help request reads
// none, and a command that did would not be documenting itself.
func emptyEnv(string) string { return "" }

// pages collects both reference pages, running every command with --help.
func pages(ctx context.Context) ([]page, error) {
	ucsd, err := ucsdPage(ctx)
	if err != nil {
		return nil, err
	}

	ucsctl, err := ucsctlPage(ctx)
	if err != nil {
		return nil, err
	}

	return []page{ucsd, ucsctl}, nil
}

// ucsdPage runs the ucsd commands. The storage command takes one operand,
// migrate or delete-scope, after its flags; neither has a flag set of its own,
// so each gets a section with the synopsis line the storage help prints.
func ucsdPage(ctx context.Context) (page, error) {
	const root = "ucsd"

	commands := []struct{ name, args string }{
		{name: root, args: "--help"},
		{name: "ucsd server", args: "server --help"},
		{name: "ucsd agent", args: "agent --help"},
		{name: "ucsd storage", args: "storage --help"},
	}
	p := page{
		binary: root, summary: "`ucsd` serves UCS configurations as a stand-alone read server or as a loopback or file agent, and maintains their MongoDB storage.",
		guides:  "[Run the server](../../how-to/run-server.md), [Run the agent](../../how-to/run-agent.md) and [Migrate storage](../../how-to/migrate-storage.md) show the commands in use.",
		version: "`ucsd --version` prints one line with the version, the commit and the build date.",
	}

	for _, command := range commands {
		var stdout, stderr bytes.Buffer

		err := server.Run(ctx, strings.Fields(command.args), emptyEnv, &stdout, &stderr, slog.New(slog.DiscardHandler))

		text, err := captured(command.name, err, &stdout, &stderr)
		if err != nil {
			return p, err
		}

		p.sections = append(p.sections, section{heading: command.name, text: text})
		if command.name == "ucsd storage" {
			for _, operand := range storageOperands {
				synopsis := synopsisLine(text, "ucsd storage [flags] "+operand)
				if synopsis == "" {
					return p, fmt.Errorf("the storage help does not list the %s operand", operand)
				}

				p.sections = append(p.sections, section{
					heading: "ucsd storage " + operand, text: synopsis,
					note: "An operand of `ucsd storage`, placed after its flags, which it shares; it has no help of its own.",
				})
			}
		}
	}

	return p, nil
}

// ucsctlPage runs the ucsctl commands. A subcommand prints the usage of the
// whole command line before its own flags, and the page keeps that text.
func ucsctlPage(ctx context.Context) (page, error) {
	const root = "ucsctl"

	p := page{
		binary: root, summary: "`ucsctl` administers application sources and archives through the administration API. Its schema commands connect directly to MongoDB.",
		guides:  "[Administer with ucsctl](../../how-to/administer-with-ucsctl.md) and [Back up and restore](../../how-to/backup-restore.md) show the commands in use.",
		version: "`ucsctl --version` prints one line with the version, the commit and the build date.",
	}
	for _, command := range []string{root, "schema", "upload", "download", "backup", "restore"} {
		heading := "ucsctl"

		args := []string{"--help"}
		if command != root {
			heading, args = "ucsctl "+command, []string{command, "--help"}
		}

		var stdout, stderr bytes.Buffer

		err := cli.Run(ctx, args, emptyEnv, cli.Streams{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr})

		text, err := captured(heading, err, &stdout, &stderr)
		if err != nil {
			return p, err
		}

		p.sections = append(p.sections, section{heading: heading, text: text})
	}

	return p, nil
}

// captured returns what a help request wrote to stdout. Help is a success
// that writes stdout alone; anything else means the command line changed and
// the generator must follow.
func captured(command string, err error, stdout, stderr *bytes.Buffer) (string, error) {
	if err != nil {
		return "", fmt.Errorf("%s --help failed: %w", command, err)
	}

	if stderr.Len() > 0 {
		return "", fmt.Errorf("%s --help wrote to stderr: %q", command, stderr.String())
	}

	if stdout.Len() == 0 {
		return "", fmt.Errorf("%s --help printed nothing", command)
	}

	// Expand the flag package's indentation to the same eight-column tab stop.
	return strings.ReplaceAll(strings.TrimSuffix(stdout.String(), "\n"), "    \t", "        "), nil
}

// synopsisLine returns the line of help that starts with prefix, trimmed.
func synopsisLine(help, prefix string) string {
	for line := range strings.Lines(help) {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, prefix) {
			return trimmed
		}
	}

	return ""
}

// write renders the page into dir/<binary>.md.
func (p page) write(dir string) error {
	var b strings.Builder
	b.WriteString("<!-- Generated by scripts/genclidoc from the help text of the commands; do not\n")
	b.WriteString("     edit by hand. Run `make docs-generate` to regenerate. -->\n\n")
	fmt.Fprintf(&b, "# %s\n\n%s\n\n", p.binary, p.summary)
	fmt.Fprintf(&b, "Each section shows the help of one command, as `%s COMMAND --help` prints it. %s %s\n", p.binary, p.guides, p.version)

	for _, s := range p.sections {
		fmt.Fprintf(&b, "\n## %s\n\n```text\n%s\n```\n", s.heading, s.text)

		if s.note != "" {
			fmt.Fprintf(&b, "\n%s\n", s.note)
		}
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}

	path := filepath.Join(dir, p.binary+".md")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil { //nolint:gosec // G306: a documentation page is readable by design
		return err
	}

	return nil
}
