package aws

import (
	"context"
	"fmt"
	"os"

	"github.com/open-conduit/open-conduit/protocol/artifactstore"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run aws` does. Its subcommands package-manifest
// and package-certification print the package files, certify-fixture
// serves the conformance runner's fixture, artifact-provider serves the
// S3-compatible artifact store (ArtifactBackend) over the artifact provider
// protocol, and rds-token prints an RDS IAM authentication token signed
// with the daemon's own AWS identity, for storage.json's password. It
// returns the process's exit status.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), Certification(), os.Stdout) {
		return 0
	}
	if len(args) == 1 && args[0] == "certify-fixture" {
		if err := ServeFixture(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == ArtifactProvider {
		if err := artifactstore.Serve(context.Background(), os.Stdin, os.Stdout, ArtifactBackend(Options{})); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(args) > 0 && args[0] == RDSToken {
		return rdsTokenCommand(context.Background(), args[1:], &Ambient{}, os.Stdout, os.Stderr)
	}
	_ = sdk.Serve(Build(Options{}))
	return 0
}
