//go:build unix

package extension

import (
	"errors"
	"syscall"
)

// processGroup is the process group pid is in, 0 when there is no such process.
func processGroup(pid int) (int, error) {
	group, err := syscall.Getpgid(pid)
	if errors.Is(err, syscall.ESRCH) {
		return 0, nil
	}
	if err == nil && group <= 1 {
		err = errors.New("the sandbox is in no process group of its own")
	}
	return group, err
}

// signalGroup sends a group TERM, or KILL. One that is gone needs neither.
func signalGroup(group int, kill bool) error {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	// macOS refuses a group whose members have all exited and only wait to be
	// reaped (EPERM); groupAlive then tells whether any is left.
	if err := syscall.Kill(-group, sig); err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
		return err
	}
	return nil
}

func groupAlive(group int) bool {
	err := syscall.Kill(-group, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
