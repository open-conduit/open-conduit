package bootstrap

import (
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// A page is a place to change configuration when its package proposes some
// and may read the configuration to do it, whatever the page is called.
func TestPagesSayWhichProposeConfig(t *testing.T) {
	pkg := func(name string, candidate bool, permissions ...string) *installed {
		return &installed{m: protocol.Manifest{Name: name, Permissions: permissions, Provides: protocol.Provides{
			ConfigCandidate: candidate,
			Pages:           []protocol.PageDecl{{ID: name, Title: name, Entry: name, WorkKind: name + ".session", Start: "start"}},
		}}}
	}
	d := &daemon{external: externalState{catalogue: []*installed{
		pkg("setup", false, protocol.PermissionConfigRead),
		pkg("clerk", true, protocol.PermissionConfigRead),
		pkg("denied", true),
	}}}
	got := map[string]bool{}
	for _, p := range d.pages() {
		got[p.ID] = p.ProposesConfig
	}
	want := map[string]bool{"setup": false, "clerk": true, "denied": false}
	if len(got) != len(want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s proposes config %v, want %v", id, got[id], w)
		}
	}
}
