package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/remote"
)

// RunFile reconciles the output with upstream until the context is canceled.
func RunFile(ctx context.Context, reader *remote.Reader, selector ucs.Selector, output string, logger *slog.Logger) error {
	output, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return err
	}
	output = filepath.Join(dir, filepath.Base(output))
	lock, err := os.OpenFile(output+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := acquireLock(lock); err != nil {
		return err
	}
	var etag string
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		snapshot, next, unchanged, err := reader.Fetch(ctx, selector, etag)
		switch {
		case errors.Is(err, remote.ErrMissing):
			etag = ""
			err = os.Remove(output)
			if err == nil {
				err = syncDir(dir)
			} else if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
			if err == nil {
				logger.Info("configuration missing")
			}
		case err == nil && !unchanged:
			err = publish(output, snapshot.YAML)
			if err == nil {
				etag = next
				logger.Info("configuration synced", "revision", snapshot.Revision)
			}
		case err == nil:
			if _, statErr := os.Stat(output); statErr != nil {
				etag = ""
			}
		}
		if err != nil && ctx.Err() == nil {
			logger.Warn("configuration sync failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func publish(output string, data []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("upstream must return a YAML mapping")
	}
	if err := decoder.Decode(&doc); !errors.Is(err, io.EOF) {
		return errors.New("upstream must return one YAML document")
	}
	dir := filepath.Dir(output)
	temp, err := os.CreateTemp(dir, ".ucs-*.yaml")
	if err != nil {
		return err
	}
	// The success path closes the file explicitly, with the error checked,
	// before the rename. These are only leak guards for the error paths, where
	// the temporary file is discarded anyway.
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), output); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	return handle.Sync()
}
