package sdk_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// failingResources is a provider whose pass fails for one lease, having
// found what another lost when lost is set.
type failingResources struct {
	extension.ResourceProvider
	lost      []extension.ResourceLoss
	unsettled []extension.ResourceUnsettled
}

func (r failingResources) Reconcile(context.Context, extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	return extension.ResourceReport{Active: 1, Lost: r.lost, Unsettled: r.unsettled}, errors.New("one lease failed")
}

// A loss is said once, so it reaches the host from a pass that failed too,
// marked as failed. A failed pass with nothing lost is an error, as ever.
func TestLossCrossesWithAFailedPass(t *testing.T) {
	loss := extension.ResourceLoss{Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"}, Ref: "r", Site: "pool/m1", Reason: extension.LossUnpushed}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "scratch", Version: "1.0.0", Command: []string{"scratch"}, Provides: protocol.Provides{
		Resources: []protocol.ResourceDecl{{Type: "scratch", Modes: []string{"work"}}}}}
	pass := func(r failingResources) (protocol.ResourceReport, error) {
		h := sdktest.New(t, &sdk.Extension{Manifest: m, Providers: map[string]extension.ResourceProvider{"scratch": r}})
		var out protocol.ResourceReport
		err := h.Call(context.Background(), "provider.reconcile", protocol.ProviderReconcileParams{Type: "scratch", Reconcile: "p1"}, &out)
		return out, err
	}
	out, err := pass(failingResources{lost: []extension.ResourceLoss{loss}})
	if err != nil || !out.Failed || out.Active != 1 || len(out.Lost) != 1 || out.Extension().Lost[0] != loss {
		t.Fatalf("a failed pass with a loss: %+v %v", out, err)
	}
	// So does what it couldn't look at, or the machine wouldn't wait for it.
	unsettled := extension.ResourceUnsettled{Owner: loss.Owner, Ref: "r", Site: "pool/m1", Cause: "no answer"}
	out, err = pass(failingResources{unsettled: []extension.ResourceUnsettled{unsettled}})
	if err != nil || !out.Failed || len(out.Unsettled) != 1 || out.Extension().Unsettled[0] != unsettled {
		t.Fatalf("a failed pass with a resource unsettled: %+v %v", out, err)
	}
	if _, err := pass(failingResources{}); err == nil {
		t.Fatal("a failed pass with nothing lost answered no error")
	}
}
