//go:build !darwin && !linux

package localfs

import "errors"

func clone(string, string) error { return errors.ErrUnsupported }
