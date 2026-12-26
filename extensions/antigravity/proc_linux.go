//go:build linux

package antigravity

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// readProcess reads /proc. A zombie or vanished process is reported absent.
// The kernel gives an empty cmdline until exec has laid out the arguments, and
// again once an exiting process has let go of its memory.
func readProcess(pid int) (procInfo, bool, error) {
	if pid <= 1 {
		return procInfo{}, false, nil
	}
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if procGone(err) {
		return procInfo{}, false, nil
	} else if err != nil {
		return procInfo{}, false, err
	}
	// pid (comm) state ppid pgrp ...; comm may contain spaces or parentheses.
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return procInfo{}, false, errors.New("malformed process status")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 3 {
		return procInfo{}, false, errors.New("malformed process status")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return procInfo{}, false, nil
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procInfo{}, false, err
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return procInfo{}, false, err
	}
	cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if procGone(err) {
		return procInfo{}, false, nil
	} else if err != nil {
		return procInfo{}, false, err
	}
	return procInfo{PID: pid, PPID: ppid, PGID: pgid, Args: strings.TrimSpace(string(bytes.ReplaceAll(cmdline, []byte{0}, []byte{' '}))), Bare: len(cmdline) == 0}, true, nil
}

// procGone reports whether a /proc read failed because the process is gone:
// ENOENT when it was reaped before the open, ESRCH when it was reaped between
// the open and the read (an adopted segment exiting while it is observed).
func procGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// scanProcesses lists every process. With an error, the list may leave some
// out.
func scanProcesses() ([]procInfo, error) { return scanWith(readProcess) }

func scanWith(read func(pid int) (procInfo, bool, error)) ([]procInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []procInfo
	var unread error
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, ok, err := read(pid)
		switch {
		case errors.Is(err, os.ErrPermission):
			// Another user's (hidepid), so not one this executor started.
		case err != nil:
			unread = err
		case ok:
			out = append(out, p)
		}
	}
	return out, unread
}
