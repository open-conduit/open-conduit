//go:build darwin

package localfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func writeBack(string) {}

// handOver gives a file's data to the drive, which may still hold it in its
// cache: File.Sync also empties that cache (F_FULLFSYNC), which SyncTree does
// once for the whole tree.
func handOver(f *os.File) error {
	for {
		if err := unix.Fsync(int(f.Fd())); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
