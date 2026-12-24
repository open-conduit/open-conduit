package claudecode

import (
	"errors"
	"time"
)

// errUnidentified means a live process shows no command line, so whether it
// is the one looked for can't be told. It is neither gone nor somebody
// else's: nothing may be deleted, or left unstopped, on either guess.
var errUnidentified = errors.New("a live process shows no command line to identify it by")

// longestLook is the last of inspect's waits, which double from a
// millisecond: about four seconds in all, for what takes a few milliseconds
// on a machine that isn't starved.
const longestLook = 2048 * time.Millisecond

// procInfo is one live process.
type procInfo struct {
	PID, PGID int
	Args      string
	// Bare is a process the system shows no command line for: it is exiting,
	// or has just started (exec.Cmd's Start can return before one shows).
	// An empty argument is still a command line.
	Bare bool
}

// unidentified reports whether p could be a process this executor started,
// and doesn't show it yet. They all lead their group before they run their
// command, so one that doesn't is somebody else's whatever it shows.
func (p procInfo) unidentified() bool { return p.Bare && p.PGID == p.PID }

// processTable is how the executor looks at the host's processes. A test
// puts its own in, to hold a process at a moment too short to catch.
type processTable struct {
	read  func(pid int) (procInfo, bool, error)
	scan  func() ([]procInfo, error)
	pause func(time.Duration)
}

var hostProcesses = processTable{read: readProcess, scan: scanProcesses, pause: time.Sleep}

// inspect reads a process whose Args say whose it is, looking again while
// they don't. It reports false only for a process that is gone, and
// errUnidentified for one that never showed its command line.
func (t processTable) inspect(pid int) (procInfo, bool, error) {
	for wait := time.Millisecond; ; wait *= 2 {
		p, ok, err := t.read(pid)
		if err != nil || !ok || !p.unidentified() {
			return p, ok, err
		}
		if wait > longestLook {
			return procInfo{}, false, errUnidentified
		}
		t.pause(wait)
	}
}

// find returns the PID of the process match knows, or 0 when there is none.
// It is errUnidentified when none matched and one couldn't be told.
func (t processTable) find(match func(procInfo) bool) (int, error) {
	list, err := t.scan()
	if err != nil {
		return 0, err
	}
	var unsure error
	for _, p := range list {
		if p.unidentified() {
			var ok bool
			if p, ok, err = t.inspect(p.PID); err != nil {
				unsure = err
				continue
			} else if !ok {
				continue
			}
		}
		if match(p) {
			return p.PID, nil
		}
	}
	return 0, unsure
}
