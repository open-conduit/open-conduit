package management

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/config"
)

// TestBindingAccess: what a binding's access gives an extension is that
// binding's alone, never another's in its scope, one of the same name in
// another scope, or another extension's; and where the binding can't be told,
// the answer is a refusal, since none means no limit.
func TestBindingAccess(t *testing.T) {
	binding := func(name string, access map[string]json.RawMessage) config.Binding {
		return config.Binding{Name: name, Access: access}
	}
	listed := map[string]json.RawMessage{"code": json.RawMessage(`{"repos":["a"]}`)}
	c := &ConfigService{current: &config.Snapshot{Scopes: map[domain.ID]*config.EffectiveScope{
		"web":   {ID: "web", Enabled: true, Bindings: []config.Binding{binding("front", listed), binding("back", nil)}},
		"other": {ID: "other", Enabled: true, Bindings: []config.Binding{binding("front", nil)}},
		"off":   {ID: "off", Bindings: []config.Binding{binding("front", listed)}},
	}}}
	for _, x := range []struct {
		scope                domain.ID
		binding, owner, want string
		denied               bool
	}{
		{scope: "web", binding: "front", owner: "code", want: `{"repos":["a"]}`},
		{scope: "web", binding: "front", owner: "chat"},
		{scope: "web", binding: "back", owner: "code"},
		{scope: "other", binding: "front", owner: "code"},
		{scope: "off", binding: "front", owner: "code", denied: true},
		{scope: "web", binding: "gone", owner: "code", denied: true},
		{scope: "gone", binding: "front", owner: "code", denied: true},
	} {
		got, err := c.Access(x.scope, x.binding, x.owner)
		if string(got) != x.want || errors.Is(err, config.ErrDenied) != x.denied || !x.denied && err != nil {
			t.Errorf("%s/%s for %s: %s, %v", x.scope, x.binding, x.owner, got, err)
		}
	}
}
