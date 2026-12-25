package bootstrap

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// emptySource is an ingress whose every scan finds nothing.
type emptySource struct{}

func (emptySource) Spec() extension.IngressSpec {
	return extension.IngressSpec{Families: []extension.EventFamily{{Type: "desk.changed", ReDerivable: true}}}
}
func (emptySource) Push(context.Context, extension.Source, extension.Delivery) (extension.PushResult, error) {
	return extension.PushResult{}, nil
}
func (emptySource) Reconcile(context.Context, extension.Scan) (extension.Snapshot, error) {
	return extension.Snapshot{ScanID: "scan", Complete: true}, nil
}

// scannedSource gives d an ingress with one source, desk/main, scanned every
// two hours and just now.
func scannedSource(t *testing.T, d *daemon) {
	t.Helper()
	ctx := context.Background()
	var err error
	if d.ingress, err = runtime.NewIngress(d.coord, d.now, runtime.IngressOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = d.ingress.Register(ctx, "desk/main", extension.Source{Namespace: "desk/main", ScopeID: "routing-scope"}, emptySource{}, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ingress.Reconcile(ctx, "desk/main"); err != nil {
		t.Fatal(err)
	}
}

// TestAStopRecordsTheScansItOwes: stopping the packages lets go of the
// webhooks still waiting, so a stopping daemon waits for those to be answered
// before it records the scans that make up for them, and says so when the
// database doesn't take them in time.
func TestAStopRecordsTheScansItOwes(t *testing.T) {
	due := func(t *testing.T, d *daemon) time.Duration {
		t.Helper()
		s, err := d.ingress.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return s[0].NextDue.Sub(d.now())
	}
	t.Run("once the webhooks are answered", func(t *testing.T) {
		d := quietDaemon(quietFixture(t))
		scannedSource(t, d)
		d.hooks.serving.Add(1)
		stopped := make(chan struct{})
		go func() { d.settleAtStop(time.Minute); close(stopped) }()
		select {
		case <-stopped:
			t.Fatal("the stop didn't wait for a webhook in hand")
		case <-time.After(20 * time.Millisecond):
		}
		d.ingress.Missed("desk/main")
		d.hooks.serving.Done()
		<-stopped
		if got := due(t, d); got != time.Minute || d.ingress.ScansOwed() != 0 {
			t.Fatalf("next scan in %s, want a minute after the last; %d owed", got, d.ingress.ScansOwed())
		}
	})
	t.Run("a database that never takes them", func(t *testing.T) {
		d := quietDaemon(quietFixture(t))
		var log bytes.Buffer
		d.log = slog.New(slog.NewTextHandler(&log, nil))
		scannedSource(t, d)
		d.ingress.Missed("desk/main")
		held, free, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
		holding := sync.OnceFunc(func() { close(held) }) // a store may run it again
		go func() {
			defer close(ended)
			_ = d.coord.Transact(context.Background(), storage.Guard{Now: d.now()}, func(storage.Tx) error { holding(); <-free; return nil })
		}()
		<-held
		d.settleAtStop(50 * time.Millisecond)
		close(free)
		<-ended
		if !strings.Contains(log.String(), "stopping before the database took the scans owed") {
			t.Fatalf("logged:\n%s", log.String())
		}
	})
}

// TestAStartOwesAScanToEachWebhookSource: nothing took a source's webhooks
// until its package was here to, and their sender may not send them again. So
// a start brings the scans of the sources with webhooks forward, unless
// something in front of the listener holds what comes meanwhile.
func TestAStartOwesAScanToEachWebhookSource(t *testing.T) {
	listener := config.Webhooks{Addr: "127.0.0.1:8787"}
	forwarded := listener
	forwarded.Forwarder = &config.Forwarder{Name: "edge", Secret: "env:FORWARDER"}
	const own, shared = "/desk/one", "/desk/app"
	for _, tc := range []struct {
		name   string
		o      Options
		stored config.Webhooks
		paths  []string
		owed   []string
	}{
		{name: "a source's own webhook", stored: listener, paths: []string{own}, owed: []string{"desk/one"}},
		{name: "one webhook for every source", stored: listener, paths: []string{shared}, owed: []string{"desk/one", "desk/two"}},
		{name: "no webhooks", stored: listener},
		{name: "no listener", paths: []string{own, shared}},
		{name: "serve --no-tunnel", o: Options{NoTunnel: true}, stored: listener, paths: []string{own, shared}},
		{name: "behind a forwarder", stored: forwarded, paths: []string{own, shared}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := quietFixture(t)
			var sources []ingressSource
			res := protocol.ConfigureResult{WebhookPaths: tc.paths}
			for _, name := range []string{"desk/one", "desk/two"} {
				decl := protocol.SourceDecl{Name: name, Source: protocol.Source{Namespace: name, ScopeID: "routing-scope"}}
				res.Sources = append(res.Sources, decl)
				sources = append(sources, ingressSource{Name: name, Source: decl.Source.Extension(), Ingress: emptySource{}, Interval: 2 * time.Hour})
			}
			start := func() *daemon {
				d := quietDaemon(f)
				d.o.NoTunnel, d.hooks.stored = tc.o.NoTunnel, tc.stored
				var err error
				if d.ingress, err = runtime.NewIngress(d.coord, d.now, runtime.IngressOptions{}); err != nil {
					t.Fatal(err)
				}
				x := &installed{m: protocol.Manifest{Name: "desk"}}
				x.configured(res)
				d.registerSources(x, sources)
				return d
			}
			d := start()
			for _, s := range sources {
				if _, err := d.ingress.Reconcile(ctx, s.Name); err != nil {
					t.Fatal(err)
				}
			}
			f.Clock.Advance(10 * time.Minute)
			d = start()
			d.settleMissed(ctx)
			all, err := d.ingress.Inspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var owed []string
			for _, s := range all {
				if s.NextDue.Sub(d.now()) < time.Minute {
					owed = append(owed, s.Name)
				}
			}
			if !slices.Equal(owed, tc.owed) {
				t.Fatalf("scanned soon after the start: %v, want %v", owed, tc.owed)
			}
		})
	}
}
