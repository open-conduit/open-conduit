package pipe

import (
	"io"
	"os"
)

// Reader returns what to read r through. For a pipe opened in blocking
// mode, as a process's stdin is, that is a descriptor of its own on the same
// pipe that waits in Go's poller; anything else is r itself.
//
// A goroutine that waits in a blocking read can stop its whole process. If
// it enters the read just as another goroutine starts a garbage collection,
// Go 1.26 and 1.27 miss it and wait for the read to return
// (golang/go#81759). When the peer is itself waiting for an answer, nothing
// more arrives to end that read, and the process answers nothing until the
// runtime looks again, a minute later. A goroutine waiting in the poller is
// in no system call, so there is nothing to miss. Go 1.28 has the fix, so
// Reader can go once no supported Go is without it.
//
// Reading through the poller puts the pipe in non-blocking mode for
// everything that has it open, so r is not to be read, or given to a child
// process, afterwards. A terminal, which other processes share, is left
// alone.
func Reader(r io.Reader) io.Reader {
	if f, ok := r.(*os.File); ok {
		if p := polled(f); p != nil {
			return p
		}
	}
	return r
}
