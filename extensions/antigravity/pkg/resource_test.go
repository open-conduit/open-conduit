package antigravityext

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// The package passes on what the host says of the binding's resource.
func TestValidateIsToldOfTheResource(t *testing.T) {
	check := func(resource bool) error {
		return Build().Validate(context.Background(), protocol.ValidateParams{Kind: protocol.ValidateExecutor, Config: json.RawMessage(`{"dir":"/srv/app"}`), Resource: resource})
	}
	if check(true) == nil {
		t.Error("dir beside a resource: accepted")
	}
	if err := check(false); err != nil {
		t.Errorf("dir alone: %v", err)
	}
}
