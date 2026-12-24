// Command runner-extension serves the example external executor over
// protocol version 1 on stdin/stdout, or runs one detached job
// (runner-extension job <run dir>) (07-02).
package main

import (
	"fmt"
	"os"

	"github.com/open-conduit/open-conduit/protocol/examples/runner"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

func main() {
	if sdk.PackageCommand(os.Args[1:], runner.Manifest(), runner.Certification(), os.Stdout) {
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "job" {
		if err := runner.Job(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out := os.Stdout
	os.Stdout = os.Stderr
	// The server serves from the moment it is made, so a request can be
	// under way before this has it: what a handler asks of the server
	// waits until it is here, never answering for a server not yet known.
	var server *sdk.Server
	known := make(chan struct{})
	e := &runner.Executor{Job: []string{self, "job"}, StateDir: func() string {
		<-known
		return server.StateDir()
	}}
	server = sdk.NewServer(runner.Build(e), os.Stdin, out)
	close(known)
	<-server.Done()
}
