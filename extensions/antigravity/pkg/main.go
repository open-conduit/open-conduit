package antigravityext

import (
	"fmt"
	"os"

	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run antigravity` does (#428). Its subcommands:
// package-manifest and package-certification print the package files,
// certify-fixture serves the conformance runner's fixture and fake-agy is the
// fake CLI it names. It returns the process's exit status.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), Certification(), os.Stdout) {
		return 0
	}
	if len(args) > 0 {
		switch args[0] {
		case "fake-agy":
			return FakeAgy(args[1:], os.Stdin, os.Stdout)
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
