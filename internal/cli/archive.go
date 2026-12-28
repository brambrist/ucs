package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/brambrist/ucs/internal/archive"
	"github.com/brambrist/ucs/internal/store"
)

func runArchive(ctx context.Context, command string, args []string, getenv func(string) string, stdout io.Writer, logger *slog.Logger) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	backup := command == "backup"
	var path *string
	if backup {
		path = flags.String("out", "-", "backup file or stdout")
	} else {
		path = flags.String("from", "", "archive file to restore")
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, err := io.WriteString(stdout, usage)
		return err
	} else if err != nil || flags.NArg() != 0 {
		return errors.New("invalid archive command flags; see ucsctl --help")
	}
	if *path == "" {
		return errors.New("an archive path is required")
	}
	tokenEnv := "UCS_RESTORE_TOKEN" //nolint:gosec // an environment variable name, not a credential
	if backup {
		tokenEnv = "UCS_BACKUP_TOKEN" //nolint:gosec // an environment variable name, not a credential
	}
	client, err := newAdminClient(getenv, tokenEnv, time.Minute)
	if err != nil {
		return err
	}
	target := client.base.JoinPath("admin", "v1", url.PathEscape(command))
	if backup {
		resp, err := client.request(ctx, http.MethodGet, target, "", "", "", nil)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return responseError(resp.StatusCode)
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
			return errors.New("server returned an invalid UCS archive")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeDownload(*path, stdout, data); err != nil {
			return fmt.Errorf("write backup: %w", err)
		}
		logger.Info("namespace backup saved")
		return nil
	}

	file, err := os.Open(*path)
	if err != nil {
		return fmt.Errorf("open restore archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := readArchive(file)
	if err != nil {
		return err
	}
	resp, err := client.request(ctx, http.MethodPost, target, "", "", "application/x-tar", data)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return responseError(resp.StatusCode)
	}
	logger.Info("namespace restored")
	return nil
}

func readArchive(input io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(input, store.MaxArchiveBytes+1))
	if err != nil {
		return nil, errors.New("could not read archive")
	}
	if len(data) > store.MaxArchiveBytes {
		return nil, store.ErrArchiveTooLarge
	}
	return data, nil
}
