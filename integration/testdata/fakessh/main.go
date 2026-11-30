// Command fakessh stands in for ssh to a remote that is a directory of
// this machine (#953). Installed as <machine>/bin/ssh, it runs the command
// with HOME <machine>/home and PATH <machine>/bin then the system's, as a
// login over ssh would, and serves each -R <remote socket>:<local socket>
// forward as ssh does: it listens at the remote path and relays every
// connection to the local one, until the command ends. Like sshd with its
// default StreamLocalBindUnlink=no, which a client can't change for a
// remote forward, it refuses to bind over a socket already at the path.
// TCP forwards are not served. The command's output comes back over pipes,
// as a session's channel does, so it breaks when the client goes. It
// records its PID in <machine>/pids while it runs, so a drill can kill the
// connections a dead host's helpers held.
package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(255)
	}
	machine := filepath.Dir(filepath.Dir(self))
	args := os.Args[1:]
	var forwards [][2]string
	for len(args) > 0 {
		switch args[0] {
		case "-o", "-p", "-i", "-l", "-F":
			args = args[2:]
		case "-R":
			if parts := strings.Split(args[1], ":"); len(parts) == 2 && strings.HasPrefix(parts[0], "/") && strings.HasPrefix(parts[1], "/") {
				forwards = append(forwards, [2]string{parts[0], parts[1]})
			}
			args = args[2:]
		case "-t", "-T":
			args = args[1:]
		default:
			goto host
		}
	}
host:
	if len(args) < 2 {
		os.Exit(255)
	}
	pids := filepath.Join(machine, "pids")
	_ = os.MkdirAll(pids, 0o700)
	mine := filepath.Join(pids, strconv.Itoa(os.Getpid()))
	_ = os.WriteFile(mine, nil, 0o600)
	defer os.Remove(mine)
	for _, f := range forwards {
		_ = os.MkdirAll(filepath.Dir(f[0]), 0o700)
		l, err := net.Listen("unix", f[0])
		if err != nil {
			os.Stderr.WriteString("fakessh: remote port forwarding failed for listen path " + f[0] + "\n")
			os.Exit(255)
		}
		defer l.Close()
		go relay(l, f[1])
	}
	home := filepath.Join(machine, "home")
	cmd := exec.Command("/bin/sh", "-c", strings.Join(args[1:], " "))
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PATH=" + filepath.Join(machine, "bin") + ":/usr/bin:/bin:/usr/sbin:/sbin"}
	// The command's output reaches this client over pipes, as a session's
	// channel does, so it breaks when the client goes: a remote command
	// that wrote to its stdout file directly would write on after its
	// connection was gone.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, struct{ io.Writer }{os.Stdout}, struct{ io.Writer }{os.Stderr}
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			os.Remove(mine)
			os.Exit(128 + int(ws.Signal()))
		}
		os.Remove(mine)
		os.Exit(exit.ExitCode())
	case err != nil:
		os.Remove(mine)
		os.Exit(255)
	}
}

func relay(l net.Listener, local string) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			d, err := net.Dial("unix", local)
			if err != nil {
				return
			}
			defer d.Close()
			go func() { _, _ = io.Copy(d, c); _ = d.(*net.UnixConn).CloseWrite() }()
			_, _ = io.Copy(c, d)
		}()
	}
}
