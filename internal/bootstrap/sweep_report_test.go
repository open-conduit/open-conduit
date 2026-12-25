package bootstrap

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// retainedWorkspaces is a resource provider that retains the workspaces in
// held, and whose sweep removes those in spare and keeps the rest.
type retainedWorkspaces struct {
	extension.ResourceProvider
	mu          sync.Mutex
	held, spare []string
	// read runs in each pass once it has read what is held, and swept in
	// each sweep once it has removed what it removes.
	read, swept func()
}

func (w *retainedWorkspaces) Reconcile(context.Context, extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	var report extension.ResourceReport
	w.mu.Lock()
	for _, ref := range w.held {
		report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: ref, Mode: "work", State: "retained", Code: "failed_work"})
	}
	w.mu.Unlock()
	if w.read != nil {
		w.read()
	}
	return report, nil
}

func (w *retainedWorkspaces) Sweep(context.Context, extension.ResourceStatusFunc) (extension.ResourceSweepReport, error) {
	var report extension.ResourceSweepReport
	w.mu.Lock()
	w.held = slices.DeleteFunc(w.held, func(ref string) bool {
		spare := extension.ResourceSpare{Ref: ref, Mode: "work", Spare: "finished_work"}
		if slices.Contains(w.spare, ref) {
			report.Removed = append(report.Removed, spare)
			return true
		}
		spare.Kept = "unpushed"
		report.Kept = append(report.Kept, spare)
		return false
	})
	w.mu.Unlock()
	if w.swept != nil {
		w.swept()
	}
	return report, nil
}

// Doctor puts the last resource pass and the last sweep in one check. A
// workspace the pass listed as retained isn't listed so once a later sweep
// has removed it (#1560); one the sweep left alone still is.
func TestDoctorDropsARetainedWorkspaceTheSweepRemoved(t *testing.T) {
	for name, c := range map[string]struct {
		spare []string
		// overlap has the sweep remove what it does during the pass, after
		// the pass has read what is held.
		overlap bool
		code    string
		want    []string
	}{
		"removed":               {[]string{"w1", "w2"}, false, "ok", []string{"swept work w1 finished_work", "swept work w2 finished_work"}},
		"removed during a pass": {[]string{"w1", "w2"}, true, "ok", []string{"swept work w1 finished_work", "swept work w2 finished_work"}},
		"one left alone":        {[]string{"w1"}, false, "retained", []string{"work w2 failed_work", "swept work w1 finished_work", "kept work w2 finished_work: unpushed"}},
		"both left alone":       {nil, false, "retained", []string{"work w1 failed_work", "work w2 failed_work", "kept work w1 finished_work: unpushed", "kept work w2 finished_work: unpushed"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := quietFixture(t)
			d := quietDaemon(f)
			d.ctx = ctx
			ws := &retainedWorkspaces{held: []string{"w1", "w2"}, spare: c.spare}
			d.resources.providers.set(map[string]extension.ResourceProvider{"p": ws})
			f.Clock.Advance(d.o.SweepInterval + time.Second)

			if c.overlap {
				read, swept := make(chan struct{}), make(chan struct{})
				var once sync.Once
				ws.read = func() {
					once.Do(func() { close(read) })
					<-swept
				}
				ws.swept = func() { close(swept) }
				d.goSafe("resources", func() { d.reconcileProviders(ctx, nil, nil) })
				<-read
			} else {
				d.reconcileProviders(ctx, nil, nil)
				if check := d.resourceCheck(ctx); check.Code != "retained" || len(check.Items) != 2 {
					t.Fatalf("before the sweep: %+v, want both retained", check)
				}
			}
			d.sweepResources(nil)
			d.wg.Wait()

			check := d.resourceCheck(ctx)
			if check.Code != c.code || check.Status == runtime.CheckWarn || !slices.Equal(check.Items, c.want) {
				t.Fatalf("after the sweep: %s %s\n%s\nwant %s\n%s", check.Status, check.Code, strings.Join(check.Items, "\n"), c.code, strings.Join(c.want, "\n"))
			}
		})
	}
}
