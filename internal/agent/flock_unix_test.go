//go:build unix && !solaris && !aix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestAcquireLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml.lock")

	owner, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = owner.Close() }()

	if err := acquireLock(owner); err != nil {
		t.Fatalf("first acquireLock: %v", err)
	}

	rival, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rival.Close() }()

	if err := acquireLock(rival); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second acquireLock = %v, want EWOULDBLOCK", err)
	}
}
