//go:build linux

package localfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// writeBack writes back all of the filesystem's dirty data in one go. Its
// error is left to each file's own sync.
func writeBack(root string) {
	if f, err := os.Open(root); err == nil {
		_ = unix.Syncfs(int(f.Fd()))
		_ = f.Close()
	}
}

func handOver(f *os.File) error { return f.Sync() }
