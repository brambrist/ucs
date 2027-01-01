package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
)

// archive runs ucsctl backup or ucsctl restore, whichever is the command.
func (c *command) archive(ctx context.Context, args []string) error {
	backup := c.name == "backup"
	flags := c.flags()

	var path *string
	if backup {
		path = flags.String("out", "-", "backup file, or - for stdout")
	} else {
		path = flags.String("from", "", "archive file to restore, or - for stdin")
	}

	if err := c.parse(flags, args); err != nil {
		return err
	}

	if flags.NArg() != 0 {
		return errors.New("the archive commands take no arguments; see ucsctl --help")
	}

	tokenEnv := "UCS_RESTORE_TOKEN" //nolint:gosec // an environment variable name, not a credential
	if backup {
		tokenEnv = "UCS_BACKUP_TOKEN" //nolint:gosec // an environment variable name, not a credential
	}

	if err := c.resolve(flags, tokenEnv); err != nil {
		return err
	}

	if *path == "" {
		return errors.New("an archive path is required")
	}

	client, err := c.newAdminClient(flags, tokenEnv, archiveRequestTimeout)
	if err != nil {
		return err
	}

	if backup {
		return c.backup(ctx, client, *path)
	}

	return c.restore(ctx, client, *path)
}

// backup saves the namespace archive the server exports to path, or to stdout
// for "-". The archive is decoded before it is written, so that a truncated or
// corrupt transfer never replaces a good backup.
func (c *command) backup(ctx context.Context, client *adminClient, path string) error {
	resp, err := client.do(ctx, adminRequest{method: http.MethodGet, target: client.resource(c.name)})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return client.responseError(resp)
	}

	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-tar" {
		return errors.New("server did not return a UCS archive")
	}

	data, err := readArchive(resp.Body)
	if err != nil {
		return err
	}

	if _, err := archive.Decode(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("server returned an invalid UCS archive: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := writeDownload(path, c.streams.Stdout, data); err != nil {
		return fmt.Errorf("write backup: %w", err)
	}

	c.report("namespace backup saved")

	return nil
}

// restore uploads the archive at path, or stdin for "-", to the server, which
// validates it again before it replaces the namespace.
func (c *command) restore(ctx context.Context, client *adminClient, path string) error {
	data, err := readArchiveFrom(path, c.streams.Stdin)
	if err != nil {
		return err
	}

	resp, err := client.do(ctx, adminRequest{
		method: http.MethodPost, target: client.resource(c.name), contentType: "application/x-tar", body: data,
	})
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent {
		return client.responseError(resp)
	}

	c.report("namespace restored")

	return nil
}

// readArchiveFrom reads an archive from path, or from stdin for "-".
func readArchiveFrom(path string, stdin io.Reader) ([]byte, error) {
	if path == "-" {
		return readArchive(stdin)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open restore archive: %w", err)
	}

	defer func() { _ = file.Close() }()

	return readArchive(file)
}

// readArchive reads an archive, refusing one over the archive size limit.
func readArchive(input io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(input, store.MaxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read archive: %w", err)
	}

	if len(data) > store.MaxArchiveBytes {
		return nil, store.ErrArchiveTooLarge
	}

	return data, nil
}
