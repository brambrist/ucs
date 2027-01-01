//go:build !unix || solaris || aix

package agent

import (
	"errors"
	"fmt"
	"os"
)

// acquireLock reports that agent file mode cannot run here. These platforms
// have no flock(2) binding in the syscall package; the agent refuses up
// front instead of letting two instances write the same output file.
func acquireLock(*os.File) error {
	return fmt.Errorf("agent file mode is not supported on this platform: %w", errors.ErrUnsupported)
}
