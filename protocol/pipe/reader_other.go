//go:build !unix

package pipe

import "os"

func polled(*os.File) *os.File { return nil }
