// Package emailext serves the email extension (extensions/email) as a package
// over protocol version 1, through protocol/sdk/inprocsdk: its connection and
// entry types, the IMAP and platform sources, the conversation route and its
// samples, its tools, its tasks, rendering, its doctor checks and its playbook.
// open-conduit serves it as `open-conduit extension-run email`, and the release
// bundles it.
package emailext

import (
	"github.com/open-conduit/open-conduit/extensions/email"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/inprocsdk"
)

// Name is the package's registration name: the extension's.
const Name = email.Type

// Version is this package build's own version.
const Version = "0.1.0"

// PlaybooksDir is where the package's playbooks are, relative to its manifest.
const PlaybooksDir = "playbooks"

// base is what the bridge cannot read from the extension's surfaces.
func base() protocol.Manifest {
	p := protocol.Provides{
		Schemas:   []protocol.SchemaDecl{{Name: "email.message", Versions: []int{1}}, {Name: "email.tool", Versions: []int{1}}},
		WorkKinds: []protocol.WorkKindDecl{{Kind: email.WorkKind}},
		Checks:    []protocol.CheckDecl{{Name: Name}, {Name: Name + "-auth"}, {Name: Name + "-config"}},
		Playbooks: PlaybooksDir,
		// A platform hands a whole message over in one request.
		WebhookMaxBytes: email.MaxHandover,
	}
	for _, f := range email.Families() {
		p.Families = append(p.Families, protocol.Family{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	for _, op := range email.Operations() {
		p.Operations = append(p.Operations, protocol.OperationDecl{Name: op, Kind: protocol.OperationHandler})
	}
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: Name, Version: Version, Title: "Email",
		Summary: "Works the mail sent to an address, each thread its own Work, answered in the thread, over IMAP and SMTP or a hosted platform's mail service.",
		Command: protocol.HostRunCommand(Name), Provides: p}
}

// New returns the bridge serving a new email extension.
func New() (*inprocsdk.Bridge, error) { return inprocsdk.New(email.New(), base()) }

// Manifest is the package manifest.
func Manifest() protocol.Manifest {
	b, err := New()
	if err != nil {
		panic(err)
	}
	return b.Extension().Manifest
}

// Playbooks are the package's playbooks, written beside its manifest.
func Playbooks() map[string]string { return email.New().Playbooks() }
