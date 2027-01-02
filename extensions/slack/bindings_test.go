package slack_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/protocol"
)

// The entry type tells config check every binding an entry names, so that one
// its scope doesn't have is refused.
func TestAnEntryNamesItsBindings(t *testing.T) {
	types := slack.New().Types()
	i := slices.IndexFunc(types, func(c inproc.ConfigType) bool { return c.Kind == protocol.ValidateExtension })
	for extra, want := range map[string][]string{
		"": nil,
		`,"post":[{"binding":"nightly","channels":["` + chanA + `"]}],"identities":[{"binding":"support","username":"Help"},{"binding":"nightly","username":"Night"}],"feedback":{"enabled":true,"bindings":["desk"]}`: {"desk", "nightly", "support"},
		`,"post":"nonsense"`: nil,
	} {
		raw := json.RawMessage(`{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"]` + extra + `}`)
		if got := types[i].Bindings(raw); !slices.Equal(got, want) {
			t.Errorf("%s names %v, want %v", extra, got, want)
		}
	}
}
