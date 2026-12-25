// Command branches-extension serves the example provider of resources made while
// a run keeps going, over protocol version 1 on stdin/stdout.
package main

import (
	"os"

	"github.com/open-conduit/open-conduit/protocol/examples/branches"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

func main() {
	if sdk.PackageCommand(os.Args[1:], branches.Manifest(), nil, os.Stdout) {
		return
	}
	if sdk.Serve(branches.Build()) != nil {
		os.Exit(1)
	}
}
