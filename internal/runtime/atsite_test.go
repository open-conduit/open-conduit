package runtime_test

import (
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// A pinned container says where the attempt's resource is. Without one, an
// attempt whose provider was given a site may have made something there.
func TestAttemptAtSite(t *testing.T) {
	served := []runtime.SiteProvider{{Provider: "git", Site: "pool/m1"}}
	at, host := runtime.Segment{Container: &extension.ContainerPin{Site: "pool/m1"}}, runtime.Segment{Container: &extension.ContainerPin{}}
	for name, c := range map[string]struct {
		state runtime.AttemptState
		want  bool
	}{
		"nothing given":                       {runtime.AttemptState{Segments: []runtime.Segment{{}}}, false},
		"given a site, nothing pinned":        {runtime.AttemptState{Segments: []runtime.Segment{{}}, Served: served}, true},
		"pinned at a site":                    {runtime.AttemptState{Segments: []runtime.Segment{at}}, true},
		"pinned at a site in an earlier turn": {runtime.AttemptState{Segments: []runtime.Segment{at, {}}, Served: served}, true},
		// The provider may ignore the site. What such a run wrote comes back
		// from its container before the workspace on the host is released.
		"given a site, but the workspace is on the host": {runtime.AttemptState{Segments: []runtime.Segment{host}, Served: served}, false},
	} {
		if got := c.state.AtSite(); got != c.want {
			t.Errorf("%s: at a site %v, want %v", name, got, c.want)
		}
	}
}
