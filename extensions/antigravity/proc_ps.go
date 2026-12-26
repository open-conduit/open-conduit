//go:build unix && !linux

package antigravity

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// errNoListing is a ps that ended well and listed nothing: macOS's does when
// it can't read the process table.
var errNoListing = errors.New("ps listed no process")

// psList runs ps with a fixed locale and parses pid, ppid, pgid, state and the
// full argument vector (unlimited width when not writing to a terminal).
func psList(args ...string) ([]procInfo, error) {
	cmd := exec.Command("ps", append(args, "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "stat=", "-o", "command=")...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	return psAnswer(cmd.Output())
}

// psAnswer is what a ps that has ended says. Only one that exits 1 and prints
// nothing, not even an error, says that no process matches. Any other that
// lists nothing couldn't look, which says nothing of what runs.
func psAnswer(out []byte, err error) ([]procInfo, error) {
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 && len(exit.Stderr) == 0:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("list processes: %w", err)
	case len(out) == 0:
		return nil, errNoListing
	}
	return parsePS(string(out)), nil
}

func parsePS(out string) []procInfo {
	var list []procInfo
	for _, line := range strings.Split(out, "\n") {
		var fields [4]string
		rest := line
		for i := range fields {
			rest = strings.TrimLeft(rest, " \t")
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				end = len(rest)
			}
			fields[i], rest = rest[:end], rest[end:]
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || strings.Contains(fields[3], "Z") {
			continue
		}
		// ps gives a process whose arguments it can't read as its name in
		// parentheses.
		args := strings.TrimSpace(rest)
		bare := args == "" || strings.HasPrefix(args, "(") && strings.HasSuffix(args, ")")
		list = append(list, procInfo{PID: pid, PPID: ppid, PGID: pgid, Args: args, Bare: bare})
	}
	return list
}

func readProcess(pid int) (procInfo, bool, error) {
	if pid <= 1 {
		return procInfo{}, false, nil
	}
	list, err := psList("-p", strconv.Itoa(pid))
	if err != nil {
		return procInfo{}, false, err
	}
	for _, p := range list {
		if p.PID == pid {
			return p, true, nil
		}
	}
	return procInfo{}, false, nil
}

// scanProcesses lists every process. ps is one itself, so a list of none is
// no answer.
func scanProcesses() ([]procInfo, error) {
	list, err := psList("-A")
	if err == nil && len(list) == 0 {
		err = errNoListing
	}
	return list, err
}
