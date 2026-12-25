//go:build !unix

package extension

import "errors"

var errNoGroups = errors.New("process groups are not supported on this platform")

func processGroup(int) (int, error) { return 0, errNoGroups }

func signalGroup(int, bool) error { return errNoGroups }

func groupAlive(int) bool { return false }
