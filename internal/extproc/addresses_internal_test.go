package extproc

import (
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// What a package lists is held to what its configure result declared: only
// its own registered sources and the paths it serves are shown, each once,
// and a secret address never comes with its path.
func TestOwnAddresses(t *testing.T) {
	configured := protocol.ConfigureResult{Sources: []protocol.SourceDecl{{Name: "desk/a/main"}, {Name: "desk/b/main"}}, WebhookPaths: []string{"/desk/a/main", "/desk/shared"}}
	list := func(as ...protocol.DeliveryAddress) protocol.AddressListResult {
		return protocol.AddressListResult{Addresses: as}
	}
	kept := ownAddresses(list(
		protocol.DeliveryAddress{Source: "desk/a/main", Path: "/desk/a/main"},
		protocol.DeliveryAddress{Source: "desk/a/main", Name: "beneath", Path: "/desk/a/main/x?token=1"},
		protocol.DeliveryAddress{Source: "desk/b/main", Path: "/desk/shared"},
		protocol.DeliveryAddress{Source: "desk/b/main", Name: "hook", Path: "/desk/a/main/tok", Secret: true, Senders: &[]protocol.AddressSender{}},
	), configured)
	if len(kept) != 4 {
		t.Fatalf("kept %+v", kept)
	}
	if kept[3].Path != "" || !kept[3].Secret || kept[3].Senders == nil || kept[0].Senders != nil {
		t.Errorf("a secret address, and who is connected: %+v", kept)
	}
	for what, a := range map[string]protocol.DeliveryAddress{
		"another package's source":        {Source: "other/a/main", Path: "/desk/a/main"},
		"a source no longer configured":   {Source: "desk/c/main", Path: "/desk/a/main"},
		"a path it doesn't serve":         {Source: "desk/a/main", Path: "/desk/b/main"},
		"a path only like one it serves":  {Source: "desk/a/main", Path: "/desk/a/mainly"},
		"another package's path":          {Source: "desk/a/main", Path: "/other/a/main"},
		"a path that climbs out":          {Source: "desk/a/main", Path: "/desk/a/main/../../../other"},
		"a path that climbs out, encoded": {Source: "desk/a/main", Path: "/desk/a/main/%2e%2e/x"},
		"a whole URL":                     {Source: "desk/a/main", Path: "https://elsewhere.example.test/desk/a/main"},
		"no path":                         {Source: "desk/a/main"},
	} {
		if got := ownAddresses(list(a), configured); len(got) != 0 {
			t.Errorf("%s is shown: %+v", what, got)
		}
	}
	twice := protocol.DeliveryAddress{Source: "desk/a/main", Path: "/desk/a/main"}
	if got := ownAddresses(list(twice, twice), configured); len(got) != 1 {
		t.Errorf("listed twice: %+v", got)
	}
}
