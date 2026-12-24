//go:build unix

package pipe

import (
	"os"
	"runtime"
	"syscall"
	"time"
)

// polled opens f's pipe again for the poller, or returns nil when f is to be
// read as it is.
func polled(f *os.File) *os.File {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil
	}
	// macOS's kqueue never reports the end of a pipe that has a name
	// (golang/go#24164), so its reader would outlive its writer.
	if st, ok := info.Sys().(*syscall.Stat_t); runtime.GOOS == "darwin" && (!ok || st.Nlink != 0) {
		return nil
	}
	// Only a file already in the poller takes a deadline. Closing it ends
	// its read, which closing it would not do for a second descriptor.
	if f.SetReadDeadline(time.Time{}) == nil {
		return nil
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return nil
	}
	var p *os.File
	_ = conn.Control(func(fd uintptr) {
		// A descriptor of its own, so that the new file's end doesn't
		// close f's. It is kept from child processes, as every other is.
		syscall.ForkLock.RLock()
		own, err := syscall.Dup(int(fd))
		if err == nil {
			syscall.CloseOnExec(own)
		}
		syscall.ForkLock.RUnlock()
		if err != nil {
			return
		}
		if err := syscall.SetNonblock(own, true); err != nil {
			_ = syscall.Close(own)
			return
		}
		p = os.NewFile(uintptr(own), f.Name())
		if p.SetReadDeadline(time.Time{}) != nil {
			// The poller refused it: a read would fail instead of waiting.
			_ = syscall.SetNonblock(own, false)
			_ = p.Close()
			p = nil
		}
	})
	return p
}
