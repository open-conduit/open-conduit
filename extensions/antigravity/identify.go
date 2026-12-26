package antigravity

import (
	"errors"
	"os"
	"strings"
	"time"
)

// errUnidentified means a live process shows no command line of its own, so
// whether it is the one looked for can't be told. It is neither gone nor
// somebody else's: nothing may be deleted, or left unstopped, on either guess.
var errUnidentified = errors.New("a live process shows no command line to identify it by")

// ownArgs is this process's command line, as a look at it shows one.
var ownArgs = strings.TrimSpace(strings.Join(os.Args, " "))

// longestLook is the last of inspect's waits, which double from a
// millisecond: about four seconds in all, for what takes a few milliseconds
// on a machine that isn't starved.
const longestLook = 2048 * time.Millisecond

// procInfo is one live process.
type procInfo struct {
	PID, PPID, PGID int
	Args            string
	// Bare is a process the system shows no command line for: it is exiting,
	// or has just started (exec.Cmd's Start can return before one shows).
	// An empty argument is still a command line.
	Bare bool
}

// unidentified reports whether p could be a process this executor started,
// and doesn't show it yet. They all lead their group before they run their
// command, so one that doesn't is somebody else's whatever it shows. Until a
// new process has its own command line it shows none, or still that of the
// process that started it: Linux has shown the second after exec.Cmd's Start
// returned (#1648).
func (p procInfo) unidentified() bool {
	return p.PGID == p.PID && (p.Bare || p.PPID == os.Getpid() && p.Args == ownArgs)
}

// processTable is how the executor looks at the host's processes. A look that
// fails is an error, never a process that is gone. A test puts its own in, to
// hold a process at a moment too short to catch.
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
// It is an error when none matched and there could still be one: the scan
// failed or left some out, or a process couldn't be told (errUnidentified).
func (t processTable) find(match func(procInfo) bool) (int, error) {
	list, unsure := t.scan()
	for _, p := range list {
		if p.unidentified() {
			var ok bool
			var err error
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
