//go:build unix

package antigravity

import (
	"os"
	"path"

	"golang.org/x/sys/unix"

	"github.com/open-conduit/open-conduit/extension"
)

// deliver puts a file whole in the run directory dir, in place of any it has:
// a reader finds all of it or none. The run may have changed anything there, so
// nothing outside dir is written, whatever it has put in the way.
func deliver(dir, name string, data []byte) error {
	root, file := beneath(dir, name)
	parent, base := path.Split(file)
	tmp := ".tmp-" + base
	if err := extension.WriteWorkspaceFiles(root, nil, map[string]string{parent + tmp: string(data)}); err != nil {
		return err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	d, err := r.OpenFile(path.Clean(parent), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	return unix.Renameat(int(d.Fd()), tmp, int(d.Fd()), base)
}
