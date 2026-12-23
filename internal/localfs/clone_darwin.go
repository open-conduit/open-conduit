//go:build darwin

package localfs

import "golang.org/x/sys/unix"

func clone(source, destination string) error {
	return unix.Clonefile(source, destination, unix.CLONE_NOFOLLOW)
}
