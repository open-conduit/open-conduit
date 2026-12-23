//go:build !darwin && !linux

package bootstrap

import "errors"

func readHostMemory() (hostMemory, error) { return hostMemory{}, errors.ErrUnsupported }
