//go:build !darwin && !linux

package localfs

import "os"

func writeBack(string) {}

func handOver(f *os.File) error { return f.Sync() }
