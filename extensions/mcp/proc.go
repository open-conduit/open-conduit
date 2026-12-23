package mcp

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// guard leads a server's process group. It waits for its stdin to close and
// then kills the group, itself included.
const guard = `read -r _; kill -KILL 0`

// startServer starts cmd in a process group of its own, which a guard
// process leads, and returns what kills the group and waits until it is
// done. Only this process holds the write end of the guard's stdin, so the
// group is also killed when this one dies, however it dies: the host's kill
// of an unresponsive package takes its servers with it, and theirs. While
// the guard lives the group's ID can't be anyone else's.
func startServer(cmd *exec.Cmd) (kill func(), err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	g := exec.Command("/bin/sh", "-c", guard)
	g.Dir, g.Env, g.Stdin = "/", []string{}, r
	g.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = g.Start()
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	kill = sync.OnceFunc(func() {
		_ = w.Close()
		_ = g.Wait()
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.Process.Pid}
	if err := cmd.Start(); err != nil {
		kill()
		return nil, err
	}
	return kill, nil
}
