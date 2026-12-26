package extension_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// delivering is a forwarding provider whose runs share no filesystem with
// the host: it records each delivery of the forward's material.
type delivering struct {
	*reattaching
	off  bool
	fail error
	got  []delivery
}

type delivery struct {
	id string
	m  extension.ForwardMaterial
	// reattached says the provider had been asked to reattach already.
	reattached bool
}

func (d *delivering) Forward(context.Context, domain.Payload) (string, error) { return "10.0.0.5", nil }

func (d *delivering) ForwardDelivering() bool { return !d.off }

func (d *delivering) DeliverForward(_ context.Context, ref extension.ContainerRef, m extension.ForwardMaterial) error {
	if d.fail != nil {
		return d.fail
	}
	d.got = append(d.got, delivery{id: ref.ID, m: m, reattached: len(d.asked) > 0})
	return nil
}

// served is the forward as one daemon serves it.
func served(host, port string) func() (extension.ForwardMaterial, bool, error) {
	return func() (extension.ForwardMaterial, bool, error) {
		return extension.ForwardMaterial{Host: host, Port: port, CA: "ca-" + port, Client: "client-" + port, Token: "token-" + port}, true, nil
	}
}

func deliveringBinding(h *containerHost, p extension.ContainerProvider, segment int, instance string, pinned *extension.ContainerPin, forward func() (extension.ForwardMaterial, bool, error)) extension.ContainerBinding {
	return extension.ContainerBinding{Provider: p, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: containerConfig(testImage, ""), Host: "host-a", Segment: segment, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot,
		Toolbelt: h.toolbelt, TokenFile: filepath.Join(filepath.Dir(h.toolbelt), "token", "token"), Records: h.records, Home: h.home, WorkHome: h.home, Instance: instance,
		Pinned: pinned, Now: func() time.Time { return h.now }, Forward: forward,
		Pin: func(p extension.ContainerPin) error { h.pins = append(h.pins, p); return nil }}
}

// launchDelivering launches on h with the forward one daemon serves.
func launchDelivering(t *testing.T, h *containerHost, p *delivering, forward func() (extension.ForwardMaterial, bool, error)) error {
	t.Helper()
	ws := filepath.Join(h.run, "work")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	l := h.launch()
	l.Dir = ws
	needs := h.needs()
	needs.Write = []string{ws}
	_, err := extension.BindContainer(deliveringBinding(h, p, 1, "host-a-instance", nil, forward)).Launch(context.Background(), needs, l)
	return err
}

// #1014: a provider whose runs share no filesystem with the host is handed
// the forward's material whenever the host serves it anew for a running
// container, and one whose runs read the host's files is handed nothing.
func TestContainerForwardDelivery(t *testing.T) {
	ctx := context.Background()
	newProvider := func() *delivering {
		return &delivering{reattaching: &reattaching{fakeContainers: newFakeContainers()}}
	}
	t.Run("at_the_launch", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		if err := launchDelivering(t, h, p, served("10.0.0.5", "4711")); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 1 || p.got[0].id != "c1" || p.got[0].m.Port != "4711" || p.got[0].m.Token != "token-4711" {
			t.Fatalf("delivered %+v, want the launch's forward to c1", p.got)
		}
		if len(h.pins) != 1 {
			t.Fatalf("pins %+v", h.pins)
		}
	})
	t.Run("not_to_a_provider_whose_runs_read_the_hosts_files", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		p.off = true
		if err := launchDelivering(t, h, p, served("10.0.0.5", "4711")); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 0 {
			t.Fatalf("delivered %+v to a provider not declared to deliver", p.got)
		}
	})
	t.Run("not_without_a_forward", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		none := func() (extension.ForwardMaterial, bool, error) { return extension.ForwardMaterial{}, false, nil }
		if err := launchDelivering(t, h, p, none); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 0 {
			t.Fatalf("delivered %+v with no forward served", p.got)
		}
	})
	t.Run("a_failed_delivery_fails_the_launch_and_removes_the_container", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		p.fail = errors.New("the machine is unreachable")
		err := launchDelivering(t, h, p, served("10.0.0.5", "4711"))
		if !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Fatalf("launch: %v, want sandbox_unavailable", err)
		}
		if len(p.removed) != 1 || len(h.pins) != 0 {
			t.Fatalf("removed %v pins %v: want the container removed and never pinned", p.removed, h.pins)
		}
	})
	t.Run("incomplete_material_fails_the_launch", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		bad := func() (extension.ForwardMaterial, bool, error) {
			return extension.ForwardMaterial{Host: "10.0.0.5", Port: "4711", CA: "ca", Client: "client"}, true, nil
		}
		if err := launchDelivering(t, h, p, bad); !errors.Is(err, extension.ErrSandboxUnavailable) || len(p.got) != 0 {
			t.Fatalf("launch: %v, delivered %+v", err, p.got)
		}
	})
	t.Run("a_restart_delivers_the_new_forward_to_a_run_its_wrapper_kept", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		if err := launchDelivering(t, h, p, served("10.0.0.5", "4711")); err != nil {
			t.Fatal(err)
		}
		p.start("c1", h.now.Add(time.Second))
		pin := h.pins[0]
		b := extension.BindContainer(deliveringBinding(h, p, 1, "host-a-instance", &pin, served("10.0.0.5", "5822")))
		if _, err := b.Adopt(ctx, true); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 2 || p.got[1].m.Port != "5822" {
			t.Fatalf("delivered %+v, want the restarted daemon's forward second", p.got)
		}
		// An exited container is collected, not delivered to.
		p.containers["c1"].Running = false
		if _, err := b.Adopt(ctx, false); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 2 {
			t.Fatalf("delivered %+v to an exited container", p.got)
		}
	})
	t.Run("a_failed_delivery_on_recovery_leaves_the_run_to_be_adopted_later", func(t *testing.T) {
		h, p := newContainerHost(t), newProvider()
		if err := launchDelivering(t, h, p, served("10.0.0.5", "4711")); err != nil {
			t.Fatal(err)
		}
		p.start("c1", h.now.Add(time.Second))
		pin := h.pins[0]
		p.fail = errors.New("the machine is unreachable")
		b := extension.BindContainer(deliveringBinding(h, p, 1, "host-a-instance", &pin, served("10.0.0.5", "5822")))
		if _, err := b.Adopt(ctx, true); !extension.AdoptionUnavailable(err) {
			t.Fatalf("adopt: %v, want ErrAdoptionUnavailable", err)
		}
		if _, err := b.Reattach(ctx, h.run); !extension.AdoptionUnavailable(err) {
			t.Fatalf("reattach: %v, want ErrAdoptionUnavailable", err)
		}
		p.fail = nil
		if _, err := b.Adopt(ctx, true); err != nil {
			t.Fatalf("adopt once the machine is back: %v", err)
		}
	})
	t.Run("a_successor_delivers_its_forward_before_it_reattaches", func(t *testing.T) {
		a, p := newContainerHost(t), newProvider()
		if err := launchDelivering(t, a, p, served("10.0.0.5", "4711")); err != nil {
			t.Fatal(err)
		}
		p.start("c1", a.now.Add(time.Second))
		pin := a.pins[0]
		bh := newContainerHost(t)
		b := extension.BindContainer(deliveringBinding(bh, p, 2, "host-b-instance", &pin, served("10.0.0.6", "6933")))
		if _, err := b.Reattach(ctx, filepath.Join(bh.runRoot, "k", "n")); err != nil {
			t.Fatal(err)
		}
		if len(p.got) != 2 || p.got[1].m.Host != "10.0.0.6" || p.got[1].m.Port != "6933" || p.got[1].reattached || len(p.asked) != 1 {
			t.Fatalf("delivered %+v, asked %d: want the successor's forward, before the reattach", p.got, len(p.asked))
		}
	})
}
