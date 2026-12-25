//go:build unix

package claudecode

import (
	"os"

	"golang.org/x/sys/unix"
)

// openUnfollowed opens a file for reading, refusing a symbolic link at its last
// component and never waiting, as an open of a pipe does for a writer.
func openUnfollowed(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}
