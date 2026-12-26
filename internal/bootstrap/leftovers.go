package bootstrap

import (
	"errors"
	"os"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/localfs"
)

// Leftovers finds the copies of the state that killed commands left in the
// temporary directory.
func Leftovers() ([]cli.Leftover, error) {
	found, err := localfs.Leftovers(os.TempDir())
	return leftovers(found), err
}

// ClearLeftovers removes the copies of the state, or parts of one, that killed
// commands left in the temporary directory and in each of beside, the
// directories a command is about to write in. A copy a running command holds
// stays.
func ClearLeftovers(beside ...string) ([]cli.Leftover, error) {
	var out []cli.Leftover
	var errs []error
	for _, dir := range append([]string{os.TempDir()}, beside...) {
		cleared, err := localfs.ClearLeftovers(dir)
		out, errs = append(out, leftovers(cleared)...), append(errs, err)
	}
	return out, errors.Join(errs...)
}

func leftovers(found []localfs.Leftover) []cli.Leftover {
	out := make([]cli.Leftover, 0, len(found))
	for _, l := range found {
		out = append(out, cli.Leftover(l))
	}
	return out
}
