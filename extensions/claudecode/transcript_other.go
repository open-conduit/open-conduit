//go:build !unix

package claudecode

import (
	"os"

	"github.com/open-conduit/open-conduit/extension"
)

// openUnfollowed opens a file for reading, refusing anything but a regular
// file, where an open can't be told not to follow a link or wait on a pipe.
func openUnfollowed(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, extension.ErrNotRegular
	}
	return os.Open(path)
}
