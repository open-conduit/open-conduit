//go:build !unix

package antigravity

import (
	"errors"
	"os/exec"
	"syscall"
)

const processSupported = false

var errUnsupportedPlatform = errors.New("antigravity executor requires a Unix platform")

func detach(*exec.Cmd)                        {}
func signalGroup(int, syscall.Signal) error   { return errUnsupportedPlatform }
func groupAlive(int) bool                     { return false }
func lockFile(string) (func(), error)         { return nil, errUnsupportedPlatform }
func deliver(string, string, []byte) error    { return errUnsupportedPlatform }
func readProcess(int) (procInfo, bool, error) { return procInfo{}, false, errUnsupportedPlatform }
func scanProcesses() ([]procInfo, error)      { return nil, errUnsupportedPlatform }

var (
	sigTerm = syscall.Signal(15)
	sigKill = syscall.Signal(9)
)
