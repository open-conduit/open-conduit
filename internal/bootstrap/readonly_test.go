package bootstrap

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
)

// TestReadOnlyRun: the host tells a resource provider that a run only reads
// when that is all its grant signs it in for, as the operations registered now
// say. A binding with no such operation is the negative control.
func TestReadOnlyRun(t *testing.T) {
	ctx := context.Background()
	d := launchNeedsDaemon(t)
	f := runtimetest.RoutingFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	router, err := runtime.NewRouter(f.Store, f.Clock.Now, runtime.RouterOptions{Generation: "1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{true, false} {
		belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, router, runtime.ToolbeltOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "signs", Operations: []extension.Operation{{Name: "signs.git", Serves: extension.CapabilityGitCredential, ReadOnly: readOnly,
			Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
				return domain.Payload{}, nil
			}}}}); err != nil {
			t.Fatal(err)
		}
		d.current.Store(&components{toolbelt: belt})
		for binding, want := range map[domain.ID]bool{"signed": readOnly, "work": false} {
			name := map[domain.ID]string{"signed": "reader", "work": "operations"}[binding]
			if got, err := d.readOnlyRun(ctx, attemptOn(binding, name)); err != nil || got != want {
				t.Errorf("operation read-only %v, binding %s: %v %v, want %v", readOnly, name, got, err, want)
			}
		}
	}
}
