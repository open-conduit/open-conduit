package shell_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/shell"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheckFindsALimitNeverReached(t *testing.T) {
	check := shell.NewExtension().Checks()[0]
	for _, c := range []struct {
		config string
		host   int
		want   int
	}{
		{`{"command":"true","timeout_seconds":7200}`, 3600, 1},
		{`{"command":"true","timeout_seconds":600}`, 3600, 0},
		{`{"command":"true"}`, 3600, 0},
		{`{"command":"true","timeout_seconds":7200}`, 0, 0},
	} {
		res := check.Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{{Name: "job", Executor: shell.Name, Config: json.RawMessage(c.config), TimeoutSeconds: c.host}}}}})
		if !check.Config || len(res.Items) != c.want {
			t.Errorf("%s against %d: %+v", c.config, c.host, res)
		}
	}
}
