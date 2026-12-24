package codexext

import (
	"fmt"
	"github.com/open-conduit/open-conduit/extensions/codex"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"os"
)

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run codex` does (#428). Its subcommands:
// package-manifest and package-certification print the package files, segment drives one detached segment (the executor starts it through sdk.Self), certify-fixture serves the conformance runner's fixture and fake-codex is the fake CLI it names.
// It returns the process's exit status.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), Certification(), os.Stdout) {
		return 0
	}
	if len(args) > 0 {
		switch args[0] {
		case codex.SegmentCommand:
			return codex.RunSegment(args[1:])
		case "fake-codex":
			return FakeCodex(args[1:], os.Stdin, os.Stdout)
		case "certify-fixture":
			if err := ServeFixture(os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
	}
	if err := sdk.Serve(Build()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
